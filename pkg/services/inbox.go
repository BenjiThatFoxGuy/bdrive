package services

// The bot inbox: DM a bot a file, pick a folder from an inline keyboard, and
// the document already on Telegram is posted into the drive's channel. Nothing
// is uploaded. This file holds the flow; inbox_listener.go talks to Telegram.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gotd/td/tg"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgstorage"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	inboxPageSize   = 8
	inboxListLimit  = 8
	inboxItemTTL    = 7 * 24 * time.Hour
	inboxEditEvery  = 3 * time.Second
	inboxStatePick  = "picking"
	inboxStateName  = "renaming"
	inboxStateClash = "conflict"
	inboxStateSave  = "saving"
	inboxStateFail  = "failed"
	inboxStateIdle  = "idle" // a /start message waiting for its button
)

type intakeKey struct{}

// intakeInfo changes how filesCreate treats a document the bot inbox posted.
type intakeInfo struct {
	hash    string // empty: filled in after the file is created
	replace bool   // overwrite a file of the same name
}

func intakeFrom(ctx context.Context) *intakeInfo {
	info, _ := ctx.Value(intakeKey{}).(*intakeInfo)
	return info
}

type inboxPeer struct {
	UserID     int64
	AccessHash int64
}

type inboxButton struct{ Text, Data string }

// inboxTransport is everything the flow needs from Telegram.
type inboxTransport interface {
	Send(ctx context.Context, peer inboxPeer, text string, keyboard [][]inboxButton) (int, error)
	Edit(ctx context.Context, peer inboxPeer, msgID int, text string, keyboard [][]inboxButton) error
	// Documents returns the documents of the DM messages, freshly fetched.
	Documents(ctx context.Context, msgIDs []int) (map[int]*tg.Document, error)
	Post(ctx context.Context, channelID int64, doc *tg.Document) (int, error)
	Hash(ctx context.Context, msgID int, doc *tg.Document, progress func(done int64)) (string, error)
}

type inboxFile struct {
	MsgID     int    `json:"msgId"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Mime      string `json:"mime"`
	PostedID  int    `json:"postedId,omitempty"`
	ChannelID int64  `json:"channelId,omitempty"`
	FileID    string `json:"fileId,omitempty"`
	Done      bool   `json:"done,omitempty"`
	Error     string `json:"error,omitempty"`
	note      string // live progress, not persisted
}

// inboxItem is one batch of files waiting for, or going to, a folder.
type inboxItem struct {
	ID       string      `json:"id"`
	Peer     inboxPeer   `json:"peer"`
	Files    []inboxFile `json:"files"`
	FolderID string      `json:"folderId"`
	Page     int         `json:"page"`
	Shown    []string    `json:"shown"` // folder ids on the keyboard
	StatusID int         `json:"statusId"`
	State    string      `json:"state"`
	Clash    string      `json:"clash,omitempty"` // "keep" or "replace"
	Created  time.Time   `json:"created"`
	// Pin marks the folder browser opened from /start: it chooses where every
	// later file goes and carries no files.
	Pin bool `json:"pin,omitempty"`
}

type inbox struct {
	a     *apiService
	botID int64
	tr    inboxTransport

	mu      sync.Mutex    // guards item transitions
	running sync.Map      // item ids with a save in flight
	slots   chan struct{} // one download for hashing at a time
	wg      sync.WaitGroup
}

func newInbox(a *apiService, botID int64, tr inboxTransport) *inbox {
	return &inbox{a: a, botID: botID, tr: tr, slots: make(chan struct{}, 1)}
}

// allowed reports whether the sender has a drive here. Nobody else gets one.
func (in *inbox) allowed(ctx context.Context, userID int64) bool {
	var count int64
	err := in.a.db.WithContext(ctx).Model(&models.User{}).Where("user_id = ?", userID).Count(&count).Error
	return err == nil && count == 1
}

// userContext makes ctx act as the drive's owner, as a web request would.
func (in *inbox) userContext(ctx context.Context, userID int64) context.Context {
	claims := &types.JWTClaims{}
	claims.Subject = strconv.FormatInt(userID, 10)
	var session models.Session
	if err := in.a.db.WithContext(ctx).Where("user_id = ?", userID).Order("created_at DESC").Limit(1).Find(&session).Error; err == nil {
		claims.TgSession = session.Session
	}
	return auth.WithClaims(ctx, claims)
}

func (in *inbox) itemKey(id string) string {
	return fmt.Sprintf("inbox:item:%d:%s", in.botID, id)
}

func (in *inbox) kvPut(ctx context.Context, key string, value []byte) error {
	return in.a.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&tgstorage.KeyValue{Key: key, Value: value}).Error
}

func (in *inbox) kvGet(ctx context.Context, key string) []byte {
	var rows []tgstorage.KeyValue
	if err := in.a.db.WithContext(ctx).Where("key = ?", key).Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil
	}
	return rows[0].Value
}

func (in *inbox) put(ctx context.Context, item *inboxItem) error {
	value, err := json.Marshal(item)
	if err != nil {
		return err
	}
	return in.kvPut(ctx, in.itemKey(item.ID), value)
}

// get loads an item, but only for the user it belongs to.
func (in *inbox) get(ctx context.Context, userID int64, id string) *inboxItem {
	var item inboxItem
	if json.Unmarshal(in.kvGet(ctx, in.itemKey(id)), &item) != nil || item.Peer.UserID != userID {
		return nil
	}
	return &item
}

func (in *inbox) drop(ctx context.Context, id string) {
	in.a.db.WithContext(ctx).Where("key = ?", in.itemKey(id)).Delete(&tgstorage.KeyValue{})
}

func (in *inbox) items(ctx context.Context) []*inboxItem {
	var rows []tgstorage.KeyValue
	in.a.db.WithContext(ctx).Where("key LIKE ?", in.itemKey("")+"%").Find(&rows)
	out := make([]*inboxItem, 0, len(rows))
	for _, row := range rows {
		item := &inboxItem{}
		if json.Unmarshal(row.Value, item) == nil {
			out = append(out, item)
		}
	}
	return out
}

// resume restarts saves a restart interrupted and forgets stale keyboards.
func (in *inbox) resume(ctx context.Context) {
	for _, item := range in.items(ctx) {
		switch {
		case item.State == inboxStateSave:
			in.start(ctx, item)
		case !item.Pin && time.Since(item.Created) > inboxItemTTL:
			in.drop(ctx, item.ID)
		}
	}
}

func (in *inbox) rootFolder(ctx context.Context, userID int64) (string, error) {
	var folder models.File
	err := in.a.db.WithContext(ctx).Where("user_id = ? AND parent_id IS NULL AND name = 'root' AND type = 'folder' AND status = 'active'", userID).First(&folder).Error
	return folder.ID, err
}

func (in *inbox) folder(ctx context.Context, userID int64, id string) (*models.File, bool) {
	var folders []models.File
	err := in.a.db.WithContext(ctx).Where("id = ? AND user_id = ? AND type = 'folder' AND status = 'active'", id, userID).Limit(1).Find(&folders).Error
	if err != nil || len(folders) == 0 {
		return nil, false
	}
	return &folders[0], true
}

func (in *inbox) folderPath(ctx context.Context, userID int64, id string) string {
	var names []string
	for range 64 {
		folder, ok := in.folder(ctx, userID, id)
		if !ok || folder.ParentId == nil {
			break
		}
		names = append([]string{folder.Name}, names...)
		id = *folder.ParentId
	}
	return "/" + strings.Join(names, "/")
}

func humanSize(size int64) string {
	units := []string{"B", "KB", "MB", "GB"}
	value, unit := float64(size), 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", size)
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

// cleanName keeps a name usable as a single path element.
func cleanName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' {
			return '_'
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "." || name == ".." {
		return ""
	}
	if runes := []rune(name); len(runes) > 250 {
		ext := []rune(path.Ext(name))
		if len(ext) > 20 {
			ext = nil
		}
		name = string(runes[:250-len(ext)]) + string(ext)
	}
	return name
}

// freeName numbers name until taken rejects nothing: "a.txt" -> "a (2).txt".
func freeName(name string, taken func(string) bool) string {
	ext := path.Ext(name)
	if ext == name {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	for n := 2; taken(name); n++ {
		name = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
	return name
}

// existing returns what already uses name in the folder.
func (in *inbox) existing(ctx context.Context, userID int64, folderID, name string) (*models.File, error) {
	var rows []models.File
	err := in.a.db.WithContext(ctx).Where("user_id = ? AND parent_id = ? AND name = ? AND status = 'active'", userID, folderID, name).Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func batchTitle(files []inboxFile) string {
	if len(files) == 1 {
		return fmt.Sprintf("%s - %s", files[0].Name, humanSize(files[0].Size))
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	lines := []string{fmt.Sprintf("%d files - %s", len(files), humanSize(total))}
	for i, f := range files {
		if i == inboxListLimit {
			lines = append(lines, fmt.Sprintf("… and %d more", len(files)-i))
			break
		}
		lines = append(lines, "• "+f.Name)
	}
	return strings.Join(lines, "\n")
}

func (in *inbox) data(item *inboxItem, action string) string {
	return "ib:" + item.ID + ":" + action
}

func (in *inbox) pinKey(userID int64) string {
	return fmt.Sprintf("inbox:pin:%d", userID)
}

// pinned is the folder files go to without asking, if one is set.
func (in *inbox) pinned(ctx context.Context, userID int64) string {
	return string(in.kvGet(ctx, in.pinKey(userID)))
}

func (in *inbox) unpin(ctx context.Context, userID int64) {
	in.a.db.WithContext(ctx).Where("key = ?", in.pinKey(userID)).Delete(&tgstorage.KeyValue{})
}

// home is the /start message: what happens to files, and a button to change it.
func (in *inbox) home(ctx context.Context, item *inboxItem) (string, [][]inboxButton) {
	text, label := "send me a file and i'll ask which folder it goes in.", "📁 pick a folder"
	if pin := in.pinned(ctx, item.Peer.UserID); pin != "" {
		if _, ok := in.folder(ctx, item.Peer.UserID, pin); ok {
			text = "send me a file and it goes straight to " + in.folderPath(ctx, item.Peer.UserID, pin) + "."
			label = "📁 change folder"
		}
	}
	return text + "\nphotos need to be sent as files.", [][]inboxButton{{{label, in.data(item, "browse")}}}
}

// welcome answers /start. Only the newest one keeps a working button.
func (in *inbox) welcome(ctx context.Context, peer inboxPeer) {
	for _, old := range in.items(ctx) {
		if old.Pin && old.Peer.UserID == peer.UserID {
			in.drop(ctx, old.ID)
		}
	}
	item, err := newInboxItem(peer)
	if err != nil {
		return
	}
	item.Pin, item.State = true, inboxStateIdle
	text, keyboard := in.home(ctx, item)
	if item.StatusID, err = in.tr.Send(ctx, peer, text, keyboard); err != nil {
		in.log(ctx).Error("inbox.send_failed", zap.Error(err))
		return
	}
	if err := in.put(ctx, item); err != nil {
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
	}
}

// showHome turns a folder browser back into the /start message.
func (in *inbox) showHome(ctx context.Context, item *inboxItem) {
	item.State = inboxStateIdle
	if err := in.put(ctx, item); err != nil {
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
	}
	text, keyboard := in.home(ctx, item)
	if err := in.tr.Edit(ctx, item.Peer, item.StatusID, text, keyboard); err != nil {
		in.log(ctx).Warn("inbox.edit_failed", zap.Error(err))
	}
}

func newInboxItem(peer inboxPeer) (*inboxItem, error) {
	id := make([]byte, 4)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return &inboxItem{ID: hex.EncodeToString(id), Peer: peer, State: inboxStatePick, Created: time.Now().UTC()}, nil
}

// picker renders the folder browser and records which folders it offered.
func (in *inbox) picker(ctx context.Context, item *inboxItem) (string, [][]inboxButton, error) {
	userID := item.Peer.UserID
	folder, ok := in.folder(ctx, userID, item.FolderID)
	if !ok {
		root, err := in.rootFolder(ctx, userID)
		if err != nil {
			return "", nil, fmt.Errorf("find drive root: %w", err)
		}
		item.FolderID, item.Page = root, 0
		if folder, ok = in.folder(ctx, userID, root); !ok {
			return "", nil, errors.New("drive root is missing")
		}
	}
	var children []models.File
	if err := in.a.db.WithContext(ctx).Where("user_id = ? AND parent_id = ? AND type = 'folder' AND status = 'active'", userID, item.FolderID).
		Order("name").Find(&children).Error; err != nil {
		return "", nil, err
	}
	pages := max(1, (len(children)+inboxPageSize-1)/inboxPageSize)
	item.Page = min(max(item.Page, 0), pages-1)
	page := children[item.Page*inboxPageSize : min(len(children), (item.Page+1)*inboxPageSize)]

	var keyboard [][]inboxButton
	item.Shown = item.Shown[:0]
	for i, child := range page {
		item.Shown = append(item.Shown, child.ID)
		keyboard = append(keyboard, []inboxButton{{"📁 " + child.Name, in.data(item, "o"+strconv.Itoa(i))}})
	}
	if pages > 1 {
		keyboard = append(keyboard, []inboxButton{
			{"◀", in.data(item, "prev")},
			{fmt.Sprintf("%d/%d", item.Page+1, pages), in.data(item, "noop")},
			{"▶", in.data(item, "next")},
		})
	}
	var nav []inboxButton
	if folder.ParentId != nil {
		nav = append(nav, inboxButton{"⬆ up", in.data(item, "up")})
	}
	if last := string(in.kvGet(ctx, in.lastKey(userID))); last != "" && last != item.FolderID {
		if lastFolder, ok := in.folder(ctx, userID, last); ok && lastFolder.ParentId != nil {
			nav = append(nav, inboxButton{"⭐ " + lastFolder.Name, in.data(item, "last")})
		}
	}
	if len(nav) > 0 {
		keyboard = append(keyboard, nav)
	}
	if item.Pin {
		keyboard = append(keyboard, []inboxButton{{"📌 always save here", in.data(item, "pin")}})
		if in.pinned(ctx, userID) != "" {
			keyboard = append(keyboard, []inboxButton{{"ask me each time", in.data(item, "unpin")}})
		}
		keyboard = append(keyboard, []inboxButton{{"✖ close", in.data(item, "cancel")}})
		return "where should everything you send me go?\n\nhere: " + in.folderPath(ctx, userID, item.FolderID), keyboard, nil
	}
	keyboard = append(keyboard, []inboxButton{{"✅ save here", in.data(item, "save")}})
	tail := []inboxButton{{"✖ cancel", in.data(item, "cancel")}}
	if len(item.Files) == 1 {
		tail = append([]inboxButton{{"✏️ rename", in.data(item, "rename")}}, tail...)
	}
	keyboard = append(keyboard, tail)

	text := batchTitle(item.Files) + "\n\nwhere? " + in.folderPath(ctx, userID, item.FolderID)
	return text, keyboard, nil
}

func (in *inbox) lastKey(userID int64) string {
	return fmt.Sprintf("inbox:last:%d", userID)
}

func (in *inbox) show(ctx context.Context, item *inboxItem) {
	text, keyboard, err := in.picker(ctx, item)
	if err != nil {
		text, keyboard = "couldn't list folders: "+err.Error(), nil
	}
	if err := in.put(ctx, item); err != nil {
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
	}
	if err := in.tr.Edit(ctx, item.Peer, item.StatusID, text, keyboard); err != nil {
		in.log(ctx).Warn("inbox.edit_failed", zap.Error(err))
	}
}

func (in *inbox) log(ctx context.Context) *zap.Logger {
	return logging.FromContext(ctx).Named("INBOX")
}

// offer asks where a batch of received documents should go.
func (in *inbox) offer(ctx context.Context, peer inboxPeer, files []inboxFile) {
	if !in.allowed(ctx, peer.UserID) || len(files) == 0 {
		return
	}
	names := map[string]bool{}
	for i := range files {
		files[i].Name = freeName(files[i].Name, func(n string) bool { return names[n] })
		names[files[i].Name] = true
	}
	item, err := newInboxItem(peer)
	if err != nil {
		return
	}
	item.Files = files
	item.FolderID = string(in.kvGet(ctx, in.lastKey(peer.UserID)))

	in.mu.Lock()
	defer in.mu.Unlock()
	note := ""
	if pin := in.pinned(ctx, peer.UserID); pin != "" {
		if _, ok := in.folder(ctx, peer.UserID, pin); ok {
			in.saveStraight(ctx, item, pin)
			return
		}
		in.unpin(ctx, peer.UserID)
		note = "your default folder is gone, so pick one.\n\n"
	}
	text, keyboard, err := in.picker(ctx, item)
	if err != nil {
		_, _ = in.tr.Send(ctx, peer, "couldn't list folders: "+err.Error(), nil)
		return
	}
	if item.StatusID, err = in.tr.Send(ctx, peer, note+text, keyboard); err != nil {
		in.log(ctx).Error("inbox.send_failed", zap.Error(err))
		return
	}
	if err := in.put(ctx, item); err != nil {
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
	}
}

// saveStraight saves into the pinned folder. A taken name still asks.
func (in *inbox) saveStraight(ctx context.Context, item *inboxItem, folderID string) {
	item.FolderID = folderID
	var err error
	text := batchTitle(item.Files) + "\n\nsaving to " + in.folderPath(ctx, item.Peer.UserID, folderID)
	if item.StatusID, err = in.tr.Send(ctx, item.Peer, text, nil); err != nil {
		in.log(ctx).Error("inbox.send_failed", zap.Error(err))
		return
	}
	if err := in.put(ctx, item); err != nil {
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
		return
	}
	if problem := in.confirm(ctx, item); problem != "" {
		in.show(ctx, item) // leaves a keyboard to try again from
	}
}

// text handles a plain message: a new name, or anything else (/start).
func (in *inbox) text(ctx context.Context, peer inboxPeer, text string) {
	if !in.allowed(ctx, peer.UserID) {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if !strings.HasPrefix(text, "/") {
		var renaming *inboxItem
		for _, item := range in.items(ctx) {
			if item.Peer.UserID == peer.UserID && item.State == inboxStateName &&
				(renaming == nil || item.Created.After(renaming.Created)) {
				renaming = item
			}
		}
		if renaming != nil {
			name := cleanName(text)
			if name == "" {
				_, _ = in.tr.Send(ctx, peer, "that name won't work, send another", nil)
				return
			}
			renaming.Files[0].Name, renaming.State = name, inboxStatePick
			in.show(ctx, renaming)
			return
		}
	}
	in.welcome(ctx, peer)
}

// tap handles a keyboard button and returns the toast to show.
func (in *inbox) tap(ctx context.Context, userID int64, data string) string {
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != "ib" || !in.allowed(ctx, userID) {
		return ""
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	item := in.get(ctx, userID, parts[1])
	if item == nil {
		return "that one is gone, send /start or the file again"
	}
	action := parts[2]
	if item.State == inboxStateSave {
		return "already saving"
	}
	switch {
	case action == "noop":
		return ""
	case item.Pin && action == "browse":
		item.State, item.Page = inboxStatePick, 0
		if pin := in.pinned(ctx, userID); pin != "" {
			item.FolderID = pin
		}
	case item.Pin && item.State != inboxStatePick:
		return ""
	case item.Pin && action == "cancel":
		in.showHome(ctx, item)
		return ""
	case item.Pin && action == "unpin":
		in.unpin(ctx, userID)
		in.showHome(ctx, item)
		return ""
	case item.Pin && action == "pin":
		if _, ok := in.folder(ctx, userID, item.FolderID); !ok {
			in.show(ctx, item)
			return "that folder is gone"
		}
		if err := in.kvPut(ctx, in.pinKey(userID), []byte(item.FolderID)); err != nil {
			return "couldn't save that"
		}
		in.showHome(ctx, item)
		return "done"
	case action == "cancel":
		in.drop(ctx, item.ID)
		_ = in.tr.Edit(ctx, item.Peer, item.StatusID, "cancelled", nil)
		return ""
	case action == "retry" && item.State == inboxStateFail:
		for i := range item.Files {
			item.Files[i].Error = ""
		}
		in.start(ctx, item)
		return ""
	case (action == "keep" || action == "replace") && item.State == inboxStateClash:
		item.Clash = action
		in.start(ctx, item)
		return ""
	case action == "back":
		item.State, item.Clash = inboxStatePick, ""
	case item.State == inboxStateFail || item.State == inboxStateClash:
		return ""
	case strings.HasPrefix(action, "o"):
		index, err := strconv.Atoi(action[1:])
		if err != nil || index < 0 || index >= len(item.Shown) {
			return ""
		}
		item.FolderID, item.Page, item.State = item.Shown[index], 0, inboxStatePick
	case action == "up":
		if folder, ok := in.folder(ctx, userID, item.FolderID); ok && folder.ParentId != nil {
			item.FolderID, item.Page = *folder.ParentId, 0
		}
		item.State = inboxStatePick
	case action == "last":
		item.FolderID, item.Page, item.State = string(in.kvGet(ctx, in.lastKey(userID))), 0, inboxStatePick
	case action == "prev":
		item.Page--
	case action == "next":
		item.Page++
	case action == "rename" && len(item.Files) == 1:
		item.State = inboxStateName
		if err := in.put(ctx, item); err != nil {
			return "couldn't save that"
		}
		_ = in.tr.Edit(ctx, item.Peer, item.StatusID, "send me the new name for "+item.Files[0].Name,
			[][]inboxButton{{{"↩ back", in.data(item, "back")}}})
		return ""
	case action == "save" && !item.Pin:
		return in.confirm(ctx, item)
	default:
		return ""
	}
	in.show(ctx, item)
	return ""
}

// confirm starts the save, or asks first when names are taken.
func (in *inbox) confirm(ctx context.Context, item *inboxItem) string {
	if _, ok := in.folder(ctx, item.Peer.UserID, item.FolderID); !ok {
		in.show(ctx, item)
		return "that folder is gone"
	}
	var clashes []string
	folderClash := false
	for _, f := range item.Files {
		existing, err := in.existing(ctx, item.Peer.UserID, item.FolderID, f.Name)
		if err != nil {
			return "database error, try again"
		}
		if existing != nil {
			clashes = append(clashes, "• "+f.Name)
			folderClash = folderClash || existing.Type == "folder"
		}
	}
	if len(clashes) == 0 {
		in.start(ctx, item)
		return ""
	}
	item.State = inboxStateClash
	if err := in.put(ctx, item); err != nil {
		return "couldn't save that"
	}
	row := []inboxButton{{"keep both", in.data(item, "keep")}}
	if !folderClash {
		row = append(row, inboxButton{"replace", in.data(item, "replace")})
	}
	if len(clashes) > inboxListLimit {
		clashes = append(clashes[:inboxListLimit], "…")
	}
	_ = in.tr.Edit(ctx, item.Peer, item.StatusID,
		"already in "+in.folderPath(ctx, item.Peer.UserID, item.FolderID)+":\n"+strings.Join(clashes, "\n"),
		[][]inboxButton{row, {{"↩ back", in.data(item, "back")}, {"✖ cancel", in.data(item, "cancel")}}})
	return ""
}

// start marks the item as saving and saves it in the background. The caller
// holds in.mu, or nothing else can reach the item yet.
func (in *inbox) start(ctx context.Context, item *inboxItem) {
	// A restart's resume and a button press can both ask for the same item.
	if _, busy := in.running.LoadOrStore(item.ID, true); busy {
		return
	}
	item.State = inboxStateSave
	if err := in.put(ctx, item); err != nil {
		in.running.Delete(item.ID)
		in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
		return
	}
	in.wg.Add(1)
	go func() {
		defer in.wg.Done()
		defer in.running.Delete(item.ID)
		defer func() {
			if r := recover(); r != nil {
				in.log(ctx).Error("inbox.save_panic", zap.Any("panic", r))
			}
		}()
		in.save(ctx, item)
	}()
}

type inboxStatus struct {
	in    *inbox
	item  *inboxItem
	where string
	last  time.Time
}

func (s *inboxStatus) text(final bool) string {
	done, failed := 0, 0
	for _, f := range s.item.Files {
		if f.Error != "" {
			failed++
		} else if f.Done {
			done++
		}
	}
	head := fmt.Sprintf("saving to %s - %d/%d", s.where, done, len(s.item.Files))
	if final {
		head = "✅ saved to " + s.where
		if failed > 0 {
			head = fmt.Sprintf("⚠️ saved %d/%d to %s", done, len(s.item.Files), s.where)
		}
	}
	lines := []string{head}
	hidden := 0
	for _, f := range s.item.Files {
		var line string
		switch {
		case f.Error != "":
			line = "⚠️ " + f.Name + " - " + f.Error
		case f.note != "":
			line = "⏳ " + f.Name + " - " + f.note
		case f.Done:
			line = "✅ " + f.Name
		default:
			line = "• " + f.Name
		}
		if len(lines) > inboxListLimit && f.note == "" && f.Error == "" {
			hidden++
			continue
		}
		lines = append(lines, line)
	}
	if hidden > 0 {
		lines = append(lines, fmt.Sprintf("… and %d more", hidden))
	}
	return strings.Join(lines, "\n")
}

// update edits the status message, at most every few seconds unless forced.
func (s *inboxStatus) update(ctx context.Context, force bool) {
	if !force && time.Since(s.last) < inboxEditEvery {
		return
	}
	s.last = time.Now()
	if err := s.in.tr.Edit(ctx, s.item.Peer, s.item.StatusID, s.text(false), nil); err != nil {
		s.in.log(ctx).Debug("inbox.progress_failed", zap.Error(err))
	}
}

func (s *inboxStatus) progress(ctx context.Context, f *inboxFile, label string) func(int64) {
	return func(done int64) {
		f.note = fmt.Sprintf("%s %d%%", label, done*100/max(f.Size, 1))
		s.update(ctx, false)
	}
}

func (in *inbox) save(ctx context.Context, item *inboxItem) {
	userID := item.Peer.UserID
	ctx = in.userContext(ctx, userID)
	status := &inboxStatus{in: in, item: item, where: in.folderPath(ctx, userID, item.FolderID)}
	status.update(ctx, true)

	for i := range item.Files {
		f := &item.Files[i]
		if f.Done {
			continue
		}
		if err := in.saveFile(ctx, item, f, status); err != nil {
			if ctx.Err() != nil {
				return // shutting down: resume picks this up
			}
			in.log(ctx).Error("inbox.save_failed", zap.String("file_name", f.Name), zap.Error(err))
			f.Error = err.Error()
		}
		f.note = ""
		if err := in.put(ctx, item); err != nil {
			in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
		}
		status.update(ctx, false)
	}

	failed := false
	for _, f := range item.Files {
		failed = failed || f.Error != ""
	}
	var keyboard [][]inboxButton
	in.mu.Lock()
	defer in.mu.Unlock()
	if failed {
		item.State = inboxStateFail
		if err := in.put(ctx, item); err != nil {
			in.log(ctx).Error("inbox.save_item_failed", zap.Error(err))
		}
		keyboard = [][]inboxButton{{{"🔁 retry", in.data(item, "retry")}, {"✖ dismiss", in.data(item, "cancel")}}}
	} else {
		in.drop(ctx, item.ID)
		if err := in.kvPut(ctx, in.lastKey(userID), []byte(item.FolderID)); err != nil {
			in.log(ctx).Warn("inbox.save_last_folder_failed", zap.Error(err))
		}
	}
	if err := in.tr.Edit(ctx, item.Peer, item.StatusID, status.text(true), keyboard); err != nil {
		in.log(ctx).Warn("inbox.edit_failed", zap.Error(err))
	}
}

// saveFile adds one document to the drive. Content that could already be there
// is hashed before anything is posted; content that cannot is posted at once
// and hashed afterwards.
func (in *inbox) saveFile(ctx context.Context, item *inboxItem, f *inboxFile, status *inboxStatus) error {
	userID := item.Peer.UserID
	if f.FileID != "" { // created before a restart, only the hash is owed
		return in.backfill(ctx, item, f, status)
	}
	docs, err := in.tr.Documents(ctx, []int{f.MsgID})
	if err != nil {
		return err
	}
	doc := docs[f.MsgID]
	if doc == nil {
		return errors.New("the message is gone from our chat")
	}

	var fileHash string
	var channelID int64
	var parts []api.Part

	if f.PostedID == 0 {
		var sameSize int64
		if err := in.a.db.WithContext(ctx).Model(&models.File{}).
			Where("user_id = ? AND size = ? AND hash IS NOT NULL AND hash != '' AND encrypted = false AND status = 'active' AND type = 'file'", userID, f.Size).
			Count(&sameSize).Error; err != nil {
			return err
		}
		if sameSize > 0 {
			fileHash, err = in.hash(ctx, f, doc, status, "checking for duplicates")
			if err != nil {
				return err
			}
			duplicate, err := in.a.findReadableDuplicate(ctx, in.a.db, userID, fileHash, "")
			if err != nil {
				return err
			}
			if duplicate != nil {
				existing, err := in.existing(ctx, userID, item.FolderID, f.Name)
				if err != nil {
					return err
				}
				if existing != nil && existing.ID == duplicate.ID && item.Clash == "replace" {
					f.FileID, f.Done = duplicate.ID, true // already exactly this
					return nil
				}
				channelID = *duplicate.ChannelId
				parts = *duplicate.Parts
			}
		}
	}

	switch {
	case parts != nil:
	case f.PostedID != 0:
		channelID, parts = f.ChannelID, []api.Part{{ID: f.PostedID}}
	default:
		if channelID, err = in.a.resolveUploadChannel(ctx, userID); err != nil {
			return fmt.Errorf("no channel to save into: %w", err)
		}
		f.note = "adding"
		status.update(ctx, false)
		posted, err := in.tr.Post(ctx, channelID, doc)
		if err != nil {
			return err
		}
		f.PostedID, f.ChannelID = posted, channelID
		if err := in.put(ctx, item); err != nil {
			return err
		}
		parts = []api.Part{{ID: posted}}
	}

	for attempt := 0; ; attempt++ {
		name := f.Name
		if item.Clash != "replace" {
			var lookupErr error
			name = freeName(name, func(candidate string) bool {
				existing, err := in.existing(ctx, userID, item.FolderID, candidate)
				lookupErr = errors.Join(lookupErr, err)
				return existing != nil
			})
			if lookupErr != nil {
				return lookupErr
			}
		}
		created, err := in.a.filesCreate(context.WithValue(ctx, intakeKey{}, &intakeInfo{hash: fileHash, replace: item.Clash == "replace"}), &api.FileCreate{
			Name:      name,
			Type:      api.FileCreateTypeFile,
			ParentId:  api.NewOptString(item.FolderID),
			ChannelId: api.NewOptInt64(channelID),
			MimeType:  api.NewOptString(f.Mime),
			Size:      api.NewOptInt64(f.Size),
			Parts:     parts,
		})
		if err != nil {
			// The name was taken between the check and the insert.
			if attempt == 0 && strings.Contains(err.Error(), "unique_file_idx") {
				continue
			}
			return err
		}
		f.Name, f.FileID = name, created.ID.Value
		break
	}
	if err := in.put(ctx, item); err != nil {
		return err
	}
	if fileHash != "" {
		f.Done = true
		return nil
	}
	return in.backfill(ctx, item, f, status)
}

func (in *inbox) hash(ctx context.Context, f *inboxFile, doc *tg.Document, status *inboxStatus, label string) (string, error) {
	f.note = "queued for " + label
	status.update(ctx, false)
	select {
	case in.slots <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-in.slots }()
	f.note = label + " 0%"
	status.update(ctx, true)
	sum, err := in.tr.Hash(ctx, f.MsgID, doc, status.progress(ctx, f, label))
	if err != nil {
		return "", fmt.Errorf("couldn't read it back to hash: %w", err)
	}
	return sum, nil
}

// backfill hashes a file that is already saved, so later uploads can find it.
// Failing leaves it unhashed for `deduplicate --backfill`; the file is fine.
func (in *inbox) backfill(ctx context.Context, item *inboxItem, f *inboxFile, status *inboxStatus) error {
	docs, err := in.tr.Documents(ctx, []int{f.MsgID})
	if err == nil && docs[f.MsgID] != nil {
		var sum string
		sum, err = in.hash(ctx, f, docs[f.MsgID], status, "saved, hashing")
		if err == nil {
			// Only if the file still holds the message this hash describes.
			err = in.a.db.WithContext(ctx).Model(&models.File{}).
				Where("id = ? AND user_id = ? AND (hash IS NULL OR hash = '') AND channel_id = ? AND parts->0->>'id' = ? AND jsonb_array_length(parts) = 1",
					f.FileID, item.Peer.UserID, f.ChannelID, strconv.Itoa(f.PostedID)).
				UpdateColumn("hash", sum).Error
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		in.log(ctx).Warn("inbox.hash_failed", zap.String("file_id", f.FileID), zap.Error(err))
	}
	f.Done = true
	return nil
}
