package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/appcontext"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/banner"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/chizap"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/database"
	"github.com/tgdrive/teldrive/internal/events"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/middleware"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/internal/version"
	"github.com/tgdrive/teldrive/ui"

	"github.com/tgdrive/teldrive/pkg/cron"
	"github.com/tgdrive/teldrive/pkg/services"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gorm.io/gorm"
)

func NewRun() *cobra.Command {
	var cfg config.ServerCmdConfig
	loader := config.NewConfigLoader()
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start BDrive Server",
		Run: func(cmd *cobra.Command, args []string) {
			runApplication(cmd.Context(), &cfg)

		},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if err := loader.Load(cmd, &cfg); err != nil {
				return err
			}
			if err := loader.Validate(&cfg); err != nil {
				return err
			}
			if cfg.Shortlinks.Enabled && strings.TrimSpace(cfg.Server.BaseURL) == "" {
				return fmt.Errorf("server.base-url is required when shortlinks.enabled is true")
			}
			return nil
		},
	}
	loader.RegisterFlags(cmd.Flags(), reflect.TypeFor[config.ServerCmdConfig]())
	return cmd
}

func findAvailablePort(startPort int) (int, error) {
	for port := startPort; port < startPort+100; port++ {
		addr := fmt.Sprintf(":%d", port)
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		listener.Close()
		return port, nil
	}
	return 0, fmt.Errorf("no available ports found between %d and %d", startPort, startPort+100)
}

func runApplication(ctx context.Context, conf *config.ServerCmdConfig) {
	lvl, err := zapcore.ParseLevel(conf.Log.Level)
	if err != nil {
		lvl = zapcore.InfoLevel
	}
	logging.SetConfig(&logging.Config{
		Level:    lvl,
		FilePath: conf.Log.File,
	})

	lg := logging.Component("APP")
	defer lg.Sync()

	banner.PrintBanner(banner.StartupInfo{
		Version:  version.Version,
		Addr:     fmt.Sprintf(":%d", conf.Server.Port),
		LogLevel: conf.Log.Level,
	})

	port, err := findAvailablePort(conf.Server.Port)
	if err != nil {
		lg.Error("failed to find available port", zap.Error(err))
		os.Exit(1)
	}
	if port != conf.Server.Port {
		lg.Info("server.port_occupied", zap.Int("occupied_port", conf.Server.Port), zap.Int("new_port", port))
		conf.Server.Port = port
	}

	// Channel for background service initialization errors
	initErrCh := make(chan error, 3)

	// Create cancellable context for background services
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()

	// Start Redis and cache initialization in background
	var redisClient *redis.Client
	var cacher cache.Cacher
	var botSelector tgc.BotSelector
	var redisOnce sync.Once
	var redisReady = make(chan struct{})

	go func() {
		client, err := cache.NewRedisClient(bgCtx, &conf.Redis)
		if err != nil {
			lg.Error("redis.client_failed", zap.Error(err))
			initErrCh <- fmt.Errorf("redis connection failed: %w", err)
			return
		}
		redisClient = client
		cacher = cache.NewCache(bgCtx, conf.Cache.MaxSize, redisClient, lg)
		botSelector = tgc.NewBotSelector(redisClient)
		redisOnce.Do(func() { close(redisReady) })
	}()

	// Initialize database (blocking - server needs this)
	db, err := database.NewDatabase(ctx, &conf.DB, &conf.Log.DB, lg)
	if err != nil {
		lg.Error("failed to create database", zap.Error(err))
		os.Exit(1)
	}

	if err := database.MigrateDB(db); err != nil {
		lg.Error("failed to migrate database", zap.Error(err))
		os.Exit(1)
	}

	// Wait for cache to be ready before setting up server
	select {
	case <-redisReady:
		// Cache ready, continue
	case <-ctx.Done():
		lg.Error("server.startup_cancelled")
		os.Exit(1)
	}

	// Create broadcaster config from settings
	broadcasterConfig := events.BroadcasterConfig{
		DBWorkers:        conf.Events.DBWorkers,
		DBBufferSize:     conf.Events.DBBufferSize,
		DeduplicationTTL: conf.Events.DeduplicationTTL,
	}

	// Start event broadcaster in background
	var eventBroadcaster events.EventBroadcaster
	var eventsOnce sync.Once
	var eventsReady = make(chan struct{})

	go func() {
		eventBroadcaster = events.NewBroadcaster(bgCtx, db, redisClient, conf.Events.PollInterval, broadcasterConfig, logging.Component("EVENT"))
		eventsOnce.Do(func() { close(eventsReady) })
	}()

	// Wait for events to be ready
	select {
	case <-eventsReady:
		// Events ready, continue
	case <-ctx.Done():
		lg.Error("server.startup_cancelled")
		os.Exit(1)
	}

	// Local whole-file cache: repeat requests for the same file are served from
	// memory or disk instead of being fetched from Telegram again.
	fileCache := buildFileCache(conf, lg)
	if fileCache != nil && fileCache.Enabled() {
		fileCache.Start(bgCtx)
	}
	uploadStagingCache, err := buildUploadStagingCache(conf, lg)
	if err != nil {
		lg.Error("upload_staging.init_failed", zap.Error(err))
		os.Exit(1)
	}
	uploadStagingCache.Start(bgCtx)

	// Setup and start HTTP server immediately
	srv, shortlinkResolver := setupServer(conf, db, cacher, lg, botSelector, eventBroadcaster, fileCache, uploadStagingCache)

	var shortlinkSrv *http.Server
	if conf.Shortlinks.Enabled {
		shortlinkSrv = setupShortlinkServer(conf, shortlinkResolver, lg)
		go func() {
			lg.Info("shortlink_server.started", zap.String("address", conf.Shortlinks.ListenAddr))
			if err := shortlinkSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				// The alt-domain listener is optional infrastructure fronted by the
				// operator's own reverse proxy — its failure shouldn't take down
				// the main app, so it's logged rather than fed into serverErrCh.
				lg.Error("shortlink_server.crashed", zap.Error(err))
			}
		}()
	}

	serverErrCh := make(chan error, 1)
	go func() {
		lg.Info("server.started", zap.String("address", fmt.Sprintf("http://localhost:%d", conf.Server.Port)))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrCh <- err
		}
	}()

	// Start cron jobs in background if enabled
	if conf.CronJobs.Enable {
		go func() {
			finSvc := services.NewFinalizationService(db, cacher, conf, uploadStagingCache,
				tgc.NewChannelManager(db, cacher, &conf.TG), botSelector)
			if err := cron.StartCronJobs(bgCtx, db, conf, finSvc); err != nil {
				lg.Error("cron.init.failed", zap.Error(err))
				initErrCh <- fmt.Errorf("cron scheduler failed: %w", err)
				return
			}
			lg.Debug("cron.init.completed")
		}()
	}

	// Main thread: wait for shutdown signal or fatal error
	select {
	case <-ctx.Done():
		lg.Info("server.shutdown_signal_received")
	case err := <-initErrCh:
		lg.Error("background_service.failed", zap.Error(err))
		os.Exit(1)
	case err := <-serverErrCh:
		lg.Error("server.crashed", zap.Error(err))
		os.Exit(1)
	}

	// Graceful shutdown sequence
	lg.Info("server.shutdown.starting")

	// Cancel background context to stop all background services
	bgCancel()

	// Shutdown event broadcaster
	if eventBroadcaster != nil {
		eventBroadcaster.Shutdown()
	}

	// Shutdown HTTP server with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), conf.Server.GracefulShutdown)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		lg.Error("server.shutdown.failed", zap.Error(err))
	}
	if shortlinkSrv != nil {
		if err := shortlinkSrv.Shutdown(shutdownCtx); err != nil {
			lg.Error("shortlink_server.shutdown.failed", zap.Error(err))
		}
	}

	// Close Redis client if it was created
	if redisClient != nil {
		redisClient.Close()
	}

	lg.Info("server.stopped")
}

// buildFileCache turns the config block into a tiered cache. A failure here is
// not fatal: the file cache is an optimisation, so the server runs without it.
func buildFileCache(cnf *config.ServerCmdConfig, lg *zap.Logger) *filecache.Cache {
	cfg := cnf.Files.Cache
	fc := filecache.Config{
		MemoryEnabled:     cfg.Enabled,
		MemoryMaxBytes:    cfg.MemoryMaxMB * 1024 * 1024,
		MemoryMaxFileByte: cfg.MemoryMaxFileMB * 1024 * 1024,
		MemoryTTL:         time.Duration(cfg.MemoryTTLMinutes) * time.Minute,
		DiskEnabled:       cfg.Enabled && cfg.DiskEnabled,
		DiskPath:          cfg.DiskPath,
		DiskMaxBytes:      cfg.DiskMaxMB * 1024 * 1024,
		DiskTTL:           time.Duration(cfg.DiskTTLMinutes) * time.Minute,
	}
	c, err := filecache.New(fc, lg)
	if err != nil {
		lg.Error("filecache.init_failed", zap.Error(err))
		return nil
	}
	stats := c.Stats()
	lg.Info("filecache.started",
		zap.Bool("enabled", c.Enabled()),
		zap.Bool("memory", fc.MemoryEnabled),
		zap.Int64("memory_budget_mb", cfg.MemoryMaxMB),
		zap.Bool("disk", fc.DiskEnabled),
		zap.Int64("disk_budget_mb", cfg.DiskMaxMB),
		zap.String("disk_path", cfg.DiskPath),
		zap.Int("disk_entries_restored", stats.Disk.Entries),
	)
	return c
}

// buildUploadStagingCache creates the always-on cache used to resume accepted
// uploads and decide deduplication before any Telegram parts are written.
func buildUploadStagingCache(cnf *config.ServerCmdConfig, lg *zap.Logger) (*filecache.Cache, error) {
	cfg := cnf.Files.Cache
	memoryMB := cfg.MemoryMaxMB
	if memoryMB <= 0 {
		memoryMB = 256
	}
	memoryFileMB := cfg.MemoryMaxFileMB
	if memoryFileMB <= 0 {
		memoryFileMB = 64
	}
	diskMB := cfg.DiskMaxMB
	if diskMB <= 0 {
		diskMB = 20480
	}
	diskPath := cfg.DiskPath
	if diskPath == "" {
		diskPath = "/var/cache/teldrive"
	}
	ttl := cnf.TG.Uploads.Retention
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	fc := filecache.Config{
		MemoryEnabled: true, MemoryMaxBytes: memoryMB * 1024 * 1024,
		MemoryMaxFileByte: memoryFileMB * 1024 * 1024, MemoryTTL: ttl,
		DiskEnabled: true, DiskPath: filepath.Join(diskPath, "upload-staging"),
		DiskMaxBytes: diskMB * 1024 * 1024, DiskTTL: ttl,
	}
	c, err := filecache.New(fc, lg)
	if err != nil {
		return nil, err
	}
	stats := c.Stats()
	lg.Info("upload_staging.started",
		zap.Int64("memory_budget_mb", memoryMB),
		zap.Int64("disk_budget_mb", diskMB),
		zap.String("disk_path", fc.DiskPath),
		zap.Int("disk_entries_restored", stats.Disk.Entries),
		zap.Duration("retention", ttl),
	)
	return c, nil
}

func setupServer(cfg *config.ServerCmdConfig, db *gorm.DB, cache cache.Cacher, lg *zap.Logger, botSelector tgc.BotSelector, eventBroadcaster events.EventBroadcaster, fileCache *filecache.Cache, uploadStagingCache *filecache.Cache) (*http.Server, services.ShortlinkResolver) {

	apiSrv := services.NewApiService(db, cfg, cache, botSelector, eventBroadcaster, fileCache, uploadStagingCache)

	srv, err := api.NewServer(apiSrv, auth.NewSecurityHandler(db, cache, &cfg.JWT), api.WithErrorHandler(auth.HTTPErrorHandler))

	if err != nil {
		lg.Error("failed to create server", zap.Error(err))
		os.Exit(1)
		return nil, nil // unreachable but required for compilation
	}

	extendedSrv := services.NewExtendedMiddleware(srv, services.NewExtendedService(apiSrv))

	mux := chi.NewRouter()

	mux.Use(chimiddleware.Recoverer)
	mux.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH", "HEAD"},
		AllowedHeaders: []string{"Accept", "Authorization", "Content-Type"},
		MaxAge:         86400,
	}))
	mux.Use(chimiddleware.RealIP)
	mux.Use(auth.RequestMetadataMiddleware)
	mux.Use(middleware.InjectLogger(lg))
	mux.Use(chizap.ChizapWithConfig(logging.Component("HTTP"), &chizap.Config{
		SkipPathRegexps: []*regexp.Regexp{
			regexp.MustCompile(`^/(assets|images|docs)/.*`),
		},
		HTTPConfig: &cfg.Log.HTTP,
	}))
	mux.Use(appcontext.Middleware)
	// API responses are user-specific unless a handler explicitly opts into edge
	// caching (only URL-tokenised file responses do). Setting it here makes every
	// endpoint private by default instead of accidentally cacheable.
	apiNoStore := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("CDN-Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
	mux.Mount("/api/settings", apiNoStore(apiSrv.SettingsRouter()))
	mux.Post("/api/bots/cleanup", func(w http.ResponseWriter, r *http.Request) {
		apiSrv.BotTokenCleanupHandler(w, r)
	})
	mux.Post("/api/cache/preload", func(w http.ResponseWriter, r *http.Request) {
		apiSrv.HandlePreloadToCache(w, r)
	})
	mux.Post("/api/cache/preload/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		apiSrv.HandleCancelPreload(w, r, chi.URLParam(r, "id"))
	})
	mux.Mount("/api/uploads/recovery", apiNoStore(apiSrv.UploadRecoveryRouter()))
	mux.Mount("/api/resolve", apiNoStore(apiSrv.ResolveRouter()))
	mux.Mount("/api/", http.StripPrefix("/api", apiNoStore(extendedSrv)))

	spaHandler := middleware.SPAHandler(ui.StaticFS)

	// Shortlink interceptor: a plain chi route registered outside /api/,
	// sitting in front of the SPA catch-all. It only ever changes behavior
	// for an actual short_code match (ResolveShortlink never falls back to
	// matching a bare uuid) — anything else, including today's legacy uuid
	// share links and plain garbage, falls straight through to the SPA
	// exactly as before this feature existed.
	// Resolve-token handler for "show in folder" from share views.
	// If authenticated, resolves the ephemeral token to a file path.
	// If not, the SPA catch-all shows the login screen.
	mux.Get("/resolve/{token}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("CDN-Cache-Control", "no-store")
		w.Header().Set("Cloudflare-CDN-Cache-Control", "no-store")
		userId := auth.GetUser(r.Context())
		if userId == 0 {
			spaHandler(w, r)
			return
		}
		apiSrv.ResolveHandler()(w, r)
	})

	mux.Get("/share/{token}", func(w http.ResponseWriter, r *http.Request) {
		token := chi.URLParam(r, "token")
		res, err := apiSrv.ResolveShortlink(r.Context(), token, r.UserAgent())
		if err != nil || res.Action == services.ShortlinkNotFound || res.Action == services.ShortlinkViewer {
			spaHandler(w, r)
			return
		}
		http.Redirect(w, r, services.ShortlinkRedirectPath(token, res), http.StatusFound)
	})
	mux.Handle("/*", spaHandler)

	return &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           mux,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}, apiSrv
}
