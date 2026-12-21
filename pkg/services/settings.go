package services

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/pkg/models"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// ThumbnailSettingsResponse is the JSON shape for thumbnail/resizer settings.
type ThumbnailSettingsResponse struct {
	ResizerHost    string `json:"resizerHost"`
	ResizerWidth   int    `json:"resizerWidth"`
	ResizerQuality int    `json:"resizerQuality"`
}

// SettingsRouter returns a chi.Router with the instance settings endpoints.
// Mount it under /api/settings in the main router.
func (a *apiService) SettingsRouter() chi.Router {
	r := chi.NewRouter()

	r.Get("/thumbnail", a.handleGetThumbnailSettings)
	r.Put("/thumbnail", a.handlePutThumbnailSettings)
	r.Get("/telegram", a.handleGetTelegramAccountSettings)
	r.Put("/telegram", a.handlePutTelegramAccountSettings)
	r.Post("/cache/read-memory/clear", a.handleClearReadMemoryCache)
	r.Post("/cache/read-disk/clear", a.handleClearReadDiskCache)
	r.Post("/cache/staging-memory/clear", a.handleClearStagingMemoryCache)
	r.Post("/cache/staging-disk/clear", a.handleClearStagingDiskCache)

	return r
}

func (a *apiService) handleGetThumbnailSettings(w http.ResponseWriter, r *http.Request) {
	var setting models.InstanceSettings
	result := a.db.Where("key = ?", "thumbnail").First(&setting)

	resp := ThumbnailSettingsResponse{
		ResizerWidth:   360,
		ResizerQuality: 80,
	}

	if result.Error == nil {
		json.Unmarshal(setting.Value, &resp)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (a *apiService) handlePutThumbnailSettings(w http.ResponseWriter, r *http.Request) {
	userId := auth.GetUser(r.Context())
	if userId == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req ThumbnailSettingsResponse
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	valueBytes, _ := json.Marshal(req)

	setting := models.InstanceSettings{
		Key:   "thumbnail",
		Value: datatypes.JSON(valueBytes),
	}

	result := a.db.Where("key = ?", "thumbnail").Assign(setting).FirstOrCreate(&setting)
	if result.Error != nil {
		http.Error(w, `{"error":"failed to save settings"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(req)
}

func (a *apiService) handleGetTelegramAccountSettings(w http.ResponseWriter, r *http.Request) {
	var setting models.InstanceSettings
	resp := models.TelegramAccountConfig{ReadMode: models.TelegramAccountBotsOnly, WriteMode: models.TelegramAccountBotsOnly}
	result := a.db.WithContext(r.Context()).Where("key = ?", "telegram-account").First(&setting)
	if result.Error == nil {
		_ = json.Unmarshal(setting.Value, &resp)
	} else if result.Error != gorm.ErrRecordNotFound {
		http.Error(w, `{"error":"failed to load settings"}`, http.StatusInternalServerError)
		return
	}
	resp.Normalize()
	if !resp.Valid() {
		resp = models.TelegramAccountConfig{ReadMode: models.TelegramAccountBotsOnly, WriteMode: models.TelegramAccountBotsOnly}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *apiService) handlePutTelegramAccountSettings(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var req models.TelegramAccountConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	req.Normalize()
	if !req.Valid() {
		http.Error(w, `{"error":"invalid account routing mode"}`, http.StatusBadRequest)
		return
	}
	valueBytes, err := json.Marshal(req)
	if err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	setting := models.InstanceSettings{Key: "telegram-account", Value: datatypes.JSON(valueBytes)}
	result := a.db.WithContext(r.Context()).Where("key = ?", setting.Key).Assign(setting).FirstOrCreate(&setting)
	if result.Error != nil {
		http.Error(w, `{"error":"failed to save settings"}`, http.StatusInternalServerError)
		return
	}
	a.InvalidateAccountMode()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(req)
}

type cacheClearResponse struct {
	Cleared string `json:"cleared"`
}

func (a *apiService) handleClearReadMemoryCache(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if a.fileCache != nil {
		a.fileCache.FlushMemory()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cacheClearResponse{Cleared: "read-memory"})
}

func (a *apiService) handleClearReadDiskCache(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if a.fileCache != nil {
		a.fileCache.FlushDisk()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cacheClearResponse{Cleared: "read-disk"})
}

func (a *apiService) handleClearStagingMemoryCache(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if a.uploadStagingCache != nil {
		a.uploadStagingCache.FlushMemory()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cacheClearResponse{Cleared: "staging-memory"})
}

func (a *apiService) handleClearStagingDiskCache(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if a.uploadStagingCache != nil {
		a.uploadStagingCache.FlushDisk()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cacheClearResponse{Cleared: "staging-disk"})
}
