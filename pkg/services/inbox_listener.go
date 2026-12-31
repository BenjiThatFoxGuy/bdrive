package services

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/internal/tgstorage"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

const (
	inboxSetting      = "bot-inbox"
	inboxBatchWait    = 1500 * time.Millisecond
	inboxHashChunk    = 1024 * 1024
	inboxHashParallel = 4
	inboxNameTimeout  = 15 * time.Second
	inboxNameRetry    = 10 * time.Minute
)

type inboxConfig struct {
	BotID int64 `json:"botId"` // 0 is off
}

// inboxRunner owns the one listening connection and restarts it when the
// setting changes.
type inboxRunner struct {
	reload chan struct{}

	mu     sync.Mutex
	status string
	err    string
}

func newInboxRunner() *inboxRunner {
	return &inboxRunner{reload: make(chan struct{}, 1), status: "off"}
}

func (r *inboxRunner) set(status string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.err = status, ""
	if err != nil {
		r.err = err.Error()
	}
}

func (a *apiService) inboxConfig(ctx context.Context) (inboxConfig, error) {
	var cfg inboxConfig
	var rows []models.InstanceSettings
	if err := a.db.WithContext(ctx).Where("key = ?", inboxSetting).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return cfg, err
	}
	err := json.Unmarshal(rows[0].Value, &cfg)
	return cfg, err
}

// RunBotInbox listens on the configured bot until ctx ends.
func (a *apiService) RunBotInbox(ctx context.Context) {
	logger := logging.Component("INBOX")
	ctx = logging.WithContext(ctx, logger)
	for ctx.Err() == nil {
		cfg, err := a.inboxConfig(ctx)
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		running := false
		switch {
		case err != nil:
			done <- err
		case cfg.BotID == 0:
			a.inbox.set("off", nil)
		default:
			a.inbox.set("connecting", nil)
			running = true
			go func() { done <- a.listenBotInbox(runCtx, cfg.BotID) }()
		}

		var retry <-chan time.Time
	wait:
		for {
			select {
			case <-ctx.Done():
				break wait
			case <-a.inbox.reload:
				break wait
			case <-retry:
				break wait
			case err := <-done:
				running = false
				if err == nil {
					err = errors.New("telegram connection closed")
				}
				logger.Warn("inbox.listener_stopped", zap.Error(err))
				a.inbox.set("error", err)
				retry = time.After(30 * time.Second)
			}
		}
		cancel()
		// Two listeners at once would save the same batch twice.
		if running {
			<-done
		}
	}
}

func (a *apiService) listenBotInbox(ctx context.Context, botID int64) error {
	var bot models.Bot
	// Older rows were saved without bot_id; the token starts with it.
	if err := a.db.WithContext(ctx).Where("token LIKE ?", strconv.FormatInt(botID, 10)+":%").First(&bot).Error; err != nil {
		return fmt.Errorf("the chosen bot is no longer configured: %w", err)
	}

	transport := &tgInbox{a: a, owner: bot.UserId, token: bot.Token}
	in := newInbox(a, botID, transport)
	batcher := &inboxBatcher{in: in, pending: map[int64]*inboxBatch{}}

	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewMessage(func(_ context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		batcher.receive(ctx, e, u.Message)
		return nil
	})
	dispatcher.OnBotCallbackQuery(func(_ context.Context, e tg.Entities, u *tg.UpdateBotCallbackQuery) error {
		if !in.allowed(ctx, u.UserID) {
			return nil
		}
		toast := in.tap(ctx, u.UserID, string(u.Data))
		if _, err := transport.api.MessagesSetBotCallbackAnswer(ctx, &tg.MessagesSetBotCallbackAnswerRequest{
			QueryID: u.QueryID, Message: toast,
		}); err != nil {
			in.log(ctx).Debug("inbox.answer_failed", zap.Error(err))
		}
		return nil
	})

	// ctx ends with the connection, so no save keeps working against a dead one.
	ctx, disconnected := context.WithCancel(ctx)
	defer disconnected()

	manager := updates.New(updates.Config{
		Handler: dispatcher,
		Storage: tgstorage.NewUpdateState(a.db, fmt.Sprintf("inbox:state:%d", botID)),
	})
	middlewares := tgc.NewMiddleware(&a.cnf.TG,
		tgc.WithFloodWait(),
		tgc.WithRecovery(ctx),
		tgc.WithRetry(5),
	)
	client, err := tgc.BotListenerClient(ctx, a.db, a.cache, &a.cnf.TG, bot.Token, manager, middlewares...)
	if err != nil {
		return err
	}
	// Set before Run: an update can arrive as soon as the bot is connected.
	transport.api = client.API()
	defer batcher.stop()
	return client.Run(ctx, func(connCtx context.Context) error {
		context.AfterFunc(connCtx, disconnected)
		defer in.wg.Wait()
		defer disconnected()
		if err := tgc.Auth(connCtx, client, bot.Token); err != nil {
			return err
		}
		self, err := client.Self(connCtx)
		if err != nil {
			return err
		}
		return manager.Run(ctx, client.API(), self.ID, updates.AuthOptions{
			IsBot: true,
			OnStart: func(context.Context) {
				a.inbox.set("listening", nil)
				in.resume(ctx)
			},
		})
	})
}

type inboxBatch struct {
	peer   inboxPeer
	files  []inboxFile
	photos bool
	timer  *time.Timer
}

// inboxBatcher gathers an album or a bulk forward into one question.
type inboxBatcher struct {
	in *inbox

	mu      sync.Mutex
	pending map[int64]*inboxBatch
	stopped bool
}

func inboxFileFrom(message *tg.Message, doc *tg.Document) inboxFile {
	name := ""
	kind := "file"
	for _, attribute := range doc.Attributes {
		switch attr := attribute.(type) {
		case *tg.DocumentAttributeFilename:
			name = cleanName(attr.FileName)
		case *tg.DocumentAttributeVideo:
			kind = "video"
		case *tg.DocumentAttributeAudio:
			kind = "audio"
		case *tg.DocumentAttributeSticker:
			kind = "sticker"
		case *tg.DocumentAttributeAnimated:
			kind = "animation"
		}
	}
	if name == "" {
		extension := map[string]string{
			"video/mp4": ".mp4", "audio/ogg": ".ogg", "audio/mpeg": ".mp3",
			"image/webp": ".webp", "video/webm": ".webm", "application/x-tgsticker": ".tgs",
			"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
		}[doc.MimeType]
		name = fmt.Sprintf("%s_%s%s", kind, time.Unix(int64(message.Date), 0).UTC().Format("20060102_150405"), extension)
	}
	return inboxFile{MsgID: message.ID, Name: name, Size: doc.Size, Mime: doc.MimeType}
}

func (b *inboxBatcher) receive(ctx context.Context, e tg.Entities, class tg.MessageClass) {
	message, ok := class.(*tg.Message)
	if !ok || message.Out {
		return
	}
	from, ok := message.PeerID.(*tg.PeerUser)
	if !ok {
		return // private chats only
	}
	if !b.in.allowed(ctx, from.UserID) {
		b.in.log(ctx).Info("inbox.ignored_stranger", zap.Int64("user_id", from.UserID))
		return
	}
	peer := inboxPeer{UserID: from.UserID}
	if user, ok := e.Users[from.UserID]; ok {
		peer.AccessHash = user.AccessHash
	}

	var file *inboxFile
	photo := false
	switch media := message.Media.(type) {
	case *tg.MessageMediaDocument:
		if doc, ok := media.Document.(*tg.Document); ok && doc.Size > 0 {
			f := inboxFileFrom(message, doc)
			file = &f
		}
	case *tg.MessageMediaPhoto:
		photo = true
	}
	if file == nil && !photo {
		b.in.text(ctx, peer, message.Message)
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	batch := b.pending[from.UserID]
	if batch == nil {
		batch = &inboxBatch{peer: peer}
		b.pending[from.UserID] = batch
		batch.timer = time.AfterFunc(inboxBatchWait, func() { b.flush(ctx, from.UserID) })
	} else {
		batch.timer.Reset(inboxBatchWait)
	}
	if file != nil {
		batch.files = append(batch.files, *file)
	}
	batch.photos = batch.photos || photo
}

func (b *inboxBatcher) flush(ctx context.Context, userID int64) {
	b.mu.Lock()
	batch := b.pending[userID]
	delete(b.pending, userID)
	stopped := b.stopped
	b.mu.Unlock()
	if batch == nil || stopped || ctx.Err() != nil {
		return
	}
	if batch.photos {
		_, _ = b.in.tr.Send(ctx, batch.peer, "telegram compresses photos. send it as a file and i'll take it.", nil)
	}
	b.in.offer(ctx, batch.peer, batch.files)
}

func (b *inboxBatcher) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	for _, batch := range b.pending {
		batch.timer.Stop()
	}
}

// tgInbox is the Telegram side of the flow.
type tgInbox struct {
	a     *apiService
	api   *tg.Client // the listening connection
	owner int64      // the drive the bot was added to
	token string
}

func inboxMarkup(keyboard [][]inboxButton) tg.ReplyMarkupClass {
	if len(keyboard) == 0 {
		return nil
	}
	markup := &tg.ReplyInlineMarkup{}
	for _, row := range keyboard {
		buttons := make([]tg.KeyboardButtonClass, 0, len(row))
		for _, button := range row {
			buttons = append(buttons, &tg.KeyboardButtonCallback{Text: button.Text, Data: []byte(button.Data)})
		}
		markup.Rows = append(markup.Rows, tg.KeyboardButtonRow{Buttons: buttons})
	}
	return markup
}

func (p inboxPeer) input() tg.InputPeerClass {
	return &tg.InputPeerUser{UserID: p.UserID, AccessHash: p.AccessHash}
}

func (t *tgInbox) Send(ctx context.Context, peer inboxPeer, text string, keyboard [][]inboxButton) (int, error) {
	id, err := randomID()
	if err != nil {
		return 0, err
	}
	res, err := t.api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Peer: peer.input(), Message: text, RandomID: id, ReplyMarkup: inboxMarkup(keyboard),
	})
	if err != nil {
		return 0, err
	}
	switch sent := res.(type) {
	case *tg.UpdateShortSentMessage:
		return sent.ID, nil
	case *tg.Updates:
		for _, update := range sent.Updates {
			if u, ok := update.(*tg.UpdateMessageID); ok {
				return u.ID, nil
			}
		}
	}
	return 0, errors.New("telegram did not return the message id")
}

func (t *tgInbox) Edit(ctx context.Context, peer inboxPeer, msgID int, text string, keyboard [][]inboxButton) error {
	_, err := t.api.MessagesEditMessage(ctx, &tg.MessagesEditMessageRequest{
		Peer: peer.input(), ID: msgID, Message: text, ReplyMarkup: inboxMarkup(keyboard),
	})
	if tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
		return nil
	}
	return err
}

func (t *tgInbox) Documents(ctx context.Context, msgIDs []int) (map[int]*tg.Document, error) {
	ids := make([]tg.InputMessageClass, 0, len(msgIDs))
	for _, id := range msgIDs {
		ids = append(ids, &tg.InputMessageID{ID: id})
	}
	res, err := t.api.MessagesGetMessages(ctx, ids)
	if err != nil {
		return nil, err
	}
	modified, ok := res.AsModified()
	if !ok {
		return nil, errors.New("unexpected reply from telegram")
	}
	docs := map[int]*tg.Document{}
	for _, class := range modified.GetMessages() {
		message, ok := class.(*tg.Message)
		if !ok {
			continue
		}
		if media, ok := message.Media.(*tg.MessageMediaDocument); ok {
			if doc, ok := media.Document.(*tg.Document); ok {
				docs[message.ID] = doc
			}
		}
	}
	return docs, nil
}

// randomID is the client-chosen id Telegram uses to tell sends apart.
func randomID() (int64, error) {
	var b [8]byte
	_, err := rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:])), err
}

// Post copies the document into the channel by reference.
func (t *tgInbox) Post(ctx context.Context, channelID int64, doc *tg.Document) (int, error) {
	channel, err := tgc.GetChannelById(ctx, t.api, channelID)
	if err != nil {
		return 0, fmt.Errorf("can't reach your channel, is the bot an admin there? %w", err)
	}
	id, err := randomID()
	if err != nil {
		return 0, err
	}
	res, err := t.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
		Silent:   true,
		Peer:     &tg.InputPeerChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash},
		Media:    &tg.InputMediaDocument{ID: doc.AsInput()},
		RandomID: id,
	})
	if err != nil {
		return 0, err
	}
	if all, ok := res.(*tg.Updates); ok {
		for _, update := range all.Updates {
			if u, ok := update.(*tg.UpdateNewChannelMessage); ok {
				if message, ok := u.Message.(*tg.Message); ok {
					return message.ID, nil
				}
			}
		}
	}
	return 0, errors.New("telegram did not return the message id")
}

// Hash reads the document back and returns its tree hash. It uses a pooled
// connection so a long download never holds up the listening one.
func (t *tgInbox) Hash(ctx context.Context, msgID int, doc *tg.Document, progress func(int64)) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, err := t.a.clientPool.GetClient(ctx, t.owner, t.token)
	if err != nil {
		return "", err
	}
	location := doc.AsInputDocumentFileLocation()
	refreshes := 0
	hasher := hash.NewBlockHasher()
	for offset := int64(0); offset < doc.Size; {
		var chunks [inboxHashParallel][]byte
		group, groupCtx := errgroup.WithContext(ctx)
		for i := range inboxHashParallel {
			at := offset + int64(i)*inboxHashChunk
			if at >= doc.Size {
				break
			}
			group.Go(func() error {
				return backoff.Retry(func() error {
					chunk, err := tgc.GetChunk(groupCtx, client.API(), location, at, inboxHashChunk)
					if tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") {
						return backoff.Permanent(err)
					}
					chunks[i] = chunk
					return err
				}, backoff.WithContext(backoff.WithMaxRetries(backoff.NewExponentialBackOff(), 4), groupCtx))
			})
		}
		if err := group.Wait(); err != nil {
			if !tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") || refreshes > 100 {
				return "", err
			}
			refreshes++
			// The pooled connection is the same bot, so the DM's fresh
			// reference works for it.
			docs, err := t.Documents(ctx, []int{msgID})
			if err != nil || docs[msgID] == nil {
				return "", fmt.Errorf("refresh file reference: %v", err)
			}
			location = docs[msgID].AsInputDocumentFileLocation()
			continue
		}
		for _, chunk := range chunks {
			want := min(int64(inboxHashChunk), doc.Size-offset)
			if want == 0 {
				break
			}
			if int64(len(chunk)) != want {
				return "", fmt.Errorf("short read at %d: %d of %d bytes", offset, len(chunk), want)
			}
			if _, err := hasher.Write(chunk); err != nil {
				return "", err
			}
			offset += want
		}
		progress(offset)
	}
	return hash.SumToHex(hash.ComputeTreeHash(hasher.Sum())), nil
}

type inboxBot struct {
	BotID    int64  `json:"botId"`
	UserName string `json:"userName"`
}

type inboxSettingsResponse struct {
	BotID  int64      `json:"botId"`
	Status string     `json:"status"`
	Error  string     `json:"error,omitempty"`
	Bots   []inboxBot `json:"bots"`
}

// inboxBots lists the bots the user added, named where the name is known.
func (a *apiService) inboxBots(ctx context.Context, userID int64) ([]inboxBot, error) {
	var bots []models.Bot
	if err := a.db.WithContext(ctx).Where("user_id = ?", userID).Order("token").Find(&bots).Error; err != nil {
		return nil, err
	}
	out := make([]inboxBot, len(bots))
	var group errgroup.Group
	group.SetLimit(4)
	lookupCtx, cancel := context.WithTimeout(ctx, inboxNameTimeout)
	defer cancel()
	for i, bot := range bots {
		id := botIDFromToken(bot.BotId, bot.Token)
		out[i] = inboxBot{BotID: id}
		group.Go(func() error {
			out[i].UserName = a.resolveBotName(lookupCtx, userID, id, bot.Token)
			return nil
		})
	}
	_ = group.Wait()
	return out, nil
}

// resolveBotName returns a bot's username, asking Telegram the first time. An empty
// answer is not asked again for a while, so a dead token cannot slow every load.
func (a *apiService) resolveBotName(ctx context.Context, userID, botID int64, token string) string {
	if name, ok := a.botNames.Load(botID); ok {
		return name.(string)
	}
	key := fmt.Sprintf("botname:%d", botID)
	name := knownBotUsername(ctx, tgstorage.NewPeerStorage(a.db, cache.KeyPeer(userID)), botID)
	if name == "" {
		var rows []tgstorage.KeyValue
		if err := a.db.WithContext(ctx).Where("key = ?", key).Limit(1).Find(&rows).Error; err == nil && len(rows) == 1 {
			name = string(rows[0].Value)
		}
	}
	if name == "" {
		if failed, ok := a.botNameFailed.Load(botID); ok && time.Since(failed.(time.Time)) < inboxNameRetry {
			return ""
		}
		lookup := a.lookupBotName
		if lookup == nil {
			lookup = a.askBotName
		}
		var err error
		if name, err = lookup(ctx, userID, token); err != nil || name == "" {
			logging.FromContext(ctx).Warn("inbox.bot_name_failed", zap.Int64("bot_id", botID), zap.Error(err))
			a.botNameFailed.Store(botID, time.Now())
			return ""
		}
		if err := a.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "key"}},
			DoUpdates: clause.AssignmentColumns([]string{"value"}),
		}).Create(&tgstorage.KeyValue{Key: key, Value: []byte(name)}).Error; err != nil {
			logging.FromContext(ctx).Warn("inbox.bot_name_not_saved", zap.Error(err))
		}
	}
	a.botNames.Store(botID, name)
	return name
}

func (a *apiService) askBotName(ctx context.Context, userID int64, token string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, err := a.clientPool.GetClient(ctx, userID, token)
	if err != nil {
		return "", err
	}
	self, err := client.Self(ctx)
	if err != nil {
		return "", err
	}
	return self.Username, nil
}

func (a *apiService) writeInboxSettings(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	cfg, err := a.inboxConfig(ctx)
	if err == nil {
		var bots []inboxBot
		if bots, err = a.inboxBots(ctx, auth.GetUser(ctx)); err == nil {
			a.inbox.mu.Lock()
			response := inboxSettingsResponse{BotID: cfg.BotID, Status: a.inbox.status, Error: a.inbox.err, Bots: bots}
			a.inbox.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(response)
			return
		}
	}
	http.Error(w, `{"error":"failed to load settings"}`, http.StatusInternalServerError)
}

func (a *apiService) handleGetInboxSettings(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) {
		a.writeInboxSettings(w, r)
	}
}

func (a *apiService) handlePutInboxSettings(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var cfg inboxConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if cfg.BotID != 0 {
		bots, err := a.inboxBots(ctx, auth.GetUser(ctx))
		if err != nil {
			http.Error(w, `{"error":"failed to load bots"}`, http.StatusInternalServerError)
			return
		}
		known := false
		for _, bot := range bots {
			known = known || bot.BotID == cfg.BotID
		}
		if !known {
			http.Error(w, `{"error":"pick one of your own bots"}`, http.StatusBadRequest)
			return
		}
	}
	value, err := json.Marshal(cfg)
	if err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	setting := models.InstanceSettings{Key: inboxSetting, Value: datatypes.JSON(value)}
	if err := a.db.WithContext(ctx).Where("key = ?", setting.Key).Assign(setting).FirstOrCreate(&setting).Error; err != nil {
		http.Error(w, `{"error":"failed to save settings"}`, http.StatusInternalServerError)
		return
	}
	if cfg.BotID == 0 {
		a.inbox.set("off", nil)
	} else {
		a.inbox.set("connecting", nil)
	}
	select {
	case a.inbox.reload <- struct{}{}:
	default:
	}
	a.writeInboxSettings(w, r)
}
