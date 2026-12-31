package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/internal/tgstorage"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
)

// fakeInbox stands in for Telegram.
type fakeInbox struct {
	texts    []string
	keyboard [][]inboxButton
	posted   []int // DM message ids copied into the channel
	nextID   int
	sum      string
	hashed   int
}

func (f *fakeInbox) Send(_ context.Context, _ inboxPeer, text string, keyboard [][]inboxButton) (int, error) {
	f.texts, f.keyboard = append(f.texts, text), keyboard
	return 1, nil
}
func (f *fakeInbox) Edit(ctx context.Context, peer inboxPeer, _ int, text string, keyboard [][]inboxButton) error {
	_, err := f.Send(ctx, peer, text, keyboard)
	return err
}
func (f *fakeInbox) Documents(_ context.Context, ids []int) (map[int]*tg.Document, error) {
	docs := map[int]*tg.Document{}
	for _, id := range ids {
		docs[id] = &tg.Document{ID: int64(id), Size: 100}
	}
	return docs, nil
}
func (f *fakeInbox) Post(_ context.Context, _ int64, doc *tg.Document) (int, error) {
	f.posted = append(f.posted, int(doc.ID))
	f.nextID++
	return 5000 + f.nextID, nil
}
func (f *fakeInbox) Hash(context.Context, int, *tg.Document, func(int64)) (string, error) {
	f.hashed++
	return f.sum, nil
}

// button finds the callback data of the button with this label.
func (f *fakeInbox) button(t *testing.T, label string) string {
	t.Helper()
	for _, row := range f.keyboard {
		for _, b := range row {
			if strings.Contains(b.Text, label) {
				return b.Data
			}
		}
	}
	t.Fatalf("no %q button in %v after %q", label, f.keyboard, f.texts[len(f.texts)-1])
	return ""
}

const inboxTestChannel = int64(777000111)

func newTestInbox(t *testing.T) (*inbox, *fakeInbox, *models.File) {
	t.Helper()
	db := openUploadReplayTestDB(t)
	user := int64(uploadReplayTestUser)
	for _, q := range []string{"DELETE FROM teldrive.kv WHERE key LIKE 'inbox:%'", "DELETE FROM teldrive.channels", "DELETE FROM teldrive.users"} {
		require.NoError(t, db.Exec(q).Error)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM teldrive.channels WHERE channel_id = ?", inboxTestChannel) })
	require.NoError(t, db.Create(&models.User{UserId: user, Name: "benji"}).Error)
	require.NoError(t, db.Create(&models.Channel{ChannelId: inboxTestChannel, ChannelName: "c", UserId: user, Selected: true}).Error)
	root := &models.File{Name: "root", Type: "folder", MimeType: "drive/folder", UserId: user, Status: "active"}
	require.NoError(t, db.Create(root).Error)
	docs := &models.File{Name: "docs", Type: "folder", MimeType: "drive/folder", UserId: user, Status: "active", ParentId: &root.ID}
	require.NoError(t, db.Create(docs).Error)

	cnf := &config.ServerCmdConfig{}
	cacher := cache.NewNoopCache()
	a := &apiService{
		db: db, cnf: cnf, cache: cacher, events: uploadTestEvents{},
		channelManager: tgc.NewChannelManager(db, cacher, &cnf.TG), lookupFileParts: testPayloadLookup,
	}
	fake := &fakeInbox{sum: strings.Repeat("ab", 32)}
	return newInbox(a, 42, fake), fake, docs
}

func inboxTestPeer() inboxPeer { return inboxPeer{UserID: int64(uploadReplayTestUser)} }

func inboxRows(t *testing.T, in *inbox, folderID string) map[string]models.File {
	t.Helper()
	var files []models.File
	require.NoError(t, in.a.db.Where("parent_id = ? AND type = 'file' AND status = 'active'", folderID).Find(&files).Error)
	out := map[string]models.File{}
	for _, f := range files {
		out[f.Name] = f
	}
	return out
}

func tapInbox(t *testing.T, in *inbox, fake *fakeInbox, label string) {
	t.Helper()
	in.tap(context.Background(), inboxTestPeer().UserID, fake.button(t, label))
	in.wg.Wait()
}

func sendToInbox(in *inbox, names ...string) {
	var files []inboxFile
	for i, name := range names {
		files = append(files, inboxFile{MsgID: 10 + i, Name: name, Size: 100, Mime: "text/plain"})
	}
	in.offer(context.Background(), inboxTestPeer(), files)
}

func TestBotInbox(t *testing.T) {
	in, fake, docs := newTestInbox(t)
	ctx := context.Background()

	// Someone without a drive gets no reply and no file.
	in.offer(ctx, inboxPeer{UserID: 12345}, []inboxFile{{MsgID: 1, Name: "x", Size: 100}})
	in.text(ctx, inboxPeer{UserID: 12345}, "/start")
	assert.Empty(t, fake.texts)

	// New content is posted straight away and hashed afterwards.
	sendToInbox(in, "a.txt")
	tapInbox(t, in, fake, "docs")
	other := fake.button(t, "save here")
	assert.Empty(t, in.tap(ctx, 12345, other), "another user cannot press the button")
	tapInbox(t, in, fake, "save here")
	first := inboxRows(t, in, docs.ID)["a.txt"]
	require.NotEmpty(t, first.ID)
	require.NotNil(t, first.Hash)
	assert.Equal(t, fake.sum, *first.Hash)
	assert.Equal(t, inboxTestChannel, *first.ChannelId)
	assert.Equal(t, 5001, (*first.Parts)[0].ID)
	assert.Equal(t, []int{10}, fake.posted)
	assert.Contains(t, fake.texts[len(fake.texts)-1], "✅ saved to /docs")
	assert.Empty(t, in.items(ctx))

	// The same content again references it and posts nothing. The last folder
	// is remembered.
	sendToInbox(in, "b.txt")
	tapInbox(t, in, fake, "save here")
	second := inboxRows(t, in, docs.ID)["b.txt"]
	require.NotNil(t, second.ReferencedFileId)
	assert.Equal(t, first.ID, *second.ReferencedFileId)
	assert.Equal(t, 5001, (*second.Parts)[0].ID)
	assert.Len(t, fake.posted, 1)

	// A taken name asks first; keep both numbers the new one.
	fake.sum = strings.Repeat("cd", 32)
	sendToInbox(in, "a.txt")
	tapInbox(t, in, fake, "save here")
	assert.Len(t, inboxRows(t, in, docs.ID), 2, "nothing is written before the answer")
	tapInbox(t, in, fake, "keep both")
	rows := inboxRows(t, in, docs.ID)
	require.Contains(t, rows, "a (2).txt")
	assert.Equal(t, fake.sum, *rows["a (2).txt"].Hash)
	assert.Equal(t, (*first.Parts)[0].ID, (*rows["a.txt"].Parts)[0].ID)

	// Replace keeps the file's id and swaps its content.
	fake.sum = strings.Repeat("ef", 32)
	sendToInbox(in, "a.txt")
	tapInbox(t, in, fake, "save here")
	tapInbox(t, in, fake, "replace")
	replaced := inboxRows(t, in, docs.ID)["a.txt"]
	assert.Equal(t, first.ID, replaced.ID)
	assert.Equal(t, fake.sum, *replaced.Hash)
	assert.NotEqual(t, 5001, (*replaced.Parts)[0].ID)
}

func TestBotInboxResumesWithoutPostingTwice(t *testing.T) {
	in, fake, docs := newTestInbox(t)
	ctx := context.Background()
	item := &inboxItem{
		ID: "deadbeef", Peer: inboxTestPeer(), FolderID: docs.ID, State: inboxStateSave,
		Files: []inboxFile{{MsgID: 10, Name: "a.txt", Size: 100, PostedID: 900, ChannelID: inboxTestChannel}},
	}
	require.NoError(t, in.put(ctx, item))

	in.resume(ctx)
	in.wg.Wait()

	row := inboxRows(t, in, docs.ID)["a.txt"]
	require.NotEmpty(t, row.ID)
	assert.Equal(t, 900, (*row.Parts)[0].ID)
	assert.Empty(t, fake.posted)
	var left int64
	in.a.db.Model(&tgstorage.KeyValue{}).Where("key = ?", "inbox:item:42:"+item.ID).Count(&left)
	assert.Zero(t, left, strconv.Itoa(int(left)))
}

// An album arrives as separate messages and must become one question.
func TestBotInboxAsksOnceForAnAlbum(t *testing.T) {
	in, fake, _ := newTestInbox(t)
	ctx := context.Background()
	batcher := &inboxBatcher{in: in, pending: map[int64]*inboxBatch{}}
	user := inboxTestPeer().UserID
	for id, name := range map[int]string{1: "a.jpg", 2: "../b.jpg"} {
		batcher.receive(ctx, tg.Entities{}, &tg.Message{
			ID: id, PeerID: &tg.PeerUser{UserID: user},
			Media: &tg.MessageMediaDocument{Document: &tg.Document{Size: 100, MimeType: "image/jpeg",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}}},
		})
	}
	batcher.stop() // the test flushes by hand instead of waiting on the timer
	batcher.stopped = false
	batcher.flush(ctx, user)

	require.Len(t, fake.texts, 1)
	assert.Contains(t, fake.texts[0], "2 files")
	items := in.items(ctx)
	require.Len(t, items, 1)
	for _, f := range items[0].Files {
		assert.NotContains(t, f.Name, "/")
	}
}

func TestBotInboxSetting(t *testing.T) {
	in, _, _ := newTestInbox(t)
	a, user := in.a, inboxTestPeer().UserID
	a.inbox = newInboxRunner()
	a.cnf.JWT.Secret = "test-secret"
	lookups := 0
	a.lookupBotName = func(context.Context, int64, string) (string, error) {
		lookups++
		return "drop_bot", nil
	}
	for _, q := range []string{"DELETE FROM teldrive.bots", "DELETE FROM teldrive.sessions", "DELETE FROM teldrive.instance_settings", "DELETE FROM teldrive.kv WHERE key LIKE 'botname:%'"} {
		require.NoError(t, a.db.Exec(q).Error)
	}
	t.Cleanup(func() {
		a.db.Exec("DELETE FROM teldrive.bots")
		a.db.Exec("DELETE FROM teldrive.instance_settings")
	})
	require.NoError(t, a.db.Create(&models.Bot{UserId: user, Token: "42:secret"}).Error)
	require.NoError(t, a.db.Create(&models.Session{UserId: user, Hash: "h", Session: "s"}).Error)
	claims := &types.JWTClaims{Hash: "h"}
	claims.Subject = strconv.FormatInt(user, 10)
	token, err := auth.Encode(a.cnf.JWT.Secret, claims)
	require.NoError(t, err)

	call := func(method, body, bearer string) (int, string) {
		request := httptest.NewRequest(method, "/bot-inbox", strings.NewReader(body))
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		a.SettingsRouter().ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}

	code, _ := call(http.MethodPut, `{"botId":42}`, "")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = call(http.MethodPut, `{"botId":99}`, token)
	assert.Equal(t, http.StatusBadRequest, code, "only your own bots")
	code, body := call(http.MethodPut, `{"botId":42}`, token)
	require.Equal(t, http.StatusOK, code, body)
	code, body = call(http.MethodGet, "", token)
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, `{"botId":42,"status":"connecting","bots":[{"botId":42,"userName":"drop_bot"}]}`, body)
	assert.NotContains(t, body, "secret", "tokens stay on the server")
	assert.Equal(t, 1, lookups, "a name is asked for once")
}

func TestBotInboxDefaultFolder(t *testing.T) {
	in, fake, docs := newTestInbox(t)
	ctx := context.Background()

	in.text(ctx, inboxTestPeer(), "/start")
	tapInbox(t, in, fake, "pick a folder")
	tapInbox(t, in, fake, "docs")
	tapInbox(t, in, fake, "always save here")
	assert.Contains(t, fake.texts[len(fake.texts)-1], "straight to /docs")

	// A file is saved with no button pressed.
	sendToInbox(in, "a.txt")
	in.wg.Wait()
	require.Contains(t, inboxRows(t, in, docs.ID), "a.txt")
	assert.Contains(t, fake.texts[len(fake.texts)-1], "✅ saved to /docs")

	// A taken name is still asked about, never overwritten.
	sendToInbox(in, "a.txt")
	in.wg.Wait()
	assert.Len(t, inboxRows(t, in, docs.ID), 1)
	fake.button(t, "keep both")

	// Turning it off asks again.
	in.text(ctx, inboxTestPeer(), "/start")
	tapInbox(t, in, fake, "change folder")
	tapInbox(t, in, fake, "ask me each time")
	sendToInbox(in, "b.txt")
	in.wg.Wait()
	assert.NotContains(t, inboxRows(t, in, docs.ID), "b.txt")
	fake.button(t, "save here")

	// A default folder that was deleted falls back to asking.
	require.NoError(t, in.kvPut(ctx, in.pinKey(inboxTestPeer().UserID), []byte(docs.ID)))
	require.NoError(t, in.a.db.Model(docs).Update("status", "pending_deletion").Error)
	sendToInbox(in, "c.txt")
	in.wg.Wait()
	assert.Contains(t, fake.texts[len(fake.texts)-1], "default folder is gone")
}
