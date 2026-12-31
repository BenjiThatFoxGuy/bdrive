package services

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	extraClausePlugin "github.com/WinterYukky/gorm-extra-clause-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/osmeta"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/datatypes"
)

type thumbFixture struct {
	t      *testing.T
	a      *apiService
	ctx    context.Context
	folder models.File
	parent models.File
	part   int
}

func newThumbFixture(t *testing.T) *thumbFixture {
	t.Helper()
	db := openUploadReplayTestDB(t)
	// The server registers this; listing queries need it.
	require.NoError(t, db.Use(extraClausePlugin.New()))
	user := int64(uploadReplayTestUser)
	require.NoError(t, db.Exec("DELETE FROM teldrive.files WHERE user_id = ?", user).Error)
	require.NoError(t, db.Exec("DELETE FROM teldrive.users WHERE user_id = ?", user).Error)
	require.NoError(t, db.Create(&models.User{UserId: user, Name: "benji"}).Error)
	claims := &types.JWTClaims{}
	claims.Subject = strconv.FormatInt(user, 10)
	cnf := &config.ServerCmdConfig{}
	cacher := cache.NewNoopCache()
	f := &thumbFixture{t: t, ctx: auth.WithClaims(context.Background(), claims),
		a: &apiService{db: db, cnf: cnf, cache: cacher, events: uploadTestEvents{}}}
	f.parent = f.row("root", "folder", nil)
	f.folder = f.row("album", "folder", &f.parent.ID)
	return f
}

func (f *thumbFixture) row(name, kind string, parent *string) models.File {
	f.t.Helper()
	file := models.File{Name: name, Type: kind, MimeType: "drive/folder", UserId: int64(uploadReplayTestUser),
		Status: "active", ParentId: parent, Encrypted: utils.Ptr(false), UpdatedAt: utils.Ptr(time.Now().UTC())}
	if kind == "file" {
		f.part++
		file.MimeType, file.Size = "image/jpeg", utils.Ptr(int64(10))
		file.ChannelId = utils.Ptr(int64(55))
		file.Parts = utils.Ptr(datatypes.NewJSONSlice([]api.Part{{ID: f.part}}))
	}
	require.NoError(f.t, f.a.db.Create(&file).Error)
	return file
}

func (f *thumbFixture) image(name string) models.File { return f.row(name, "file", &f.folder.ID) }

func (f *thumbFixture) list(folderID string) (map[string]api.File, api.Meta) {
	f.t.Helper()
	res, err := f.a.FilesList(f.ctx, api.FilesListParams{
		ParentId: api.NewOptString(folderID), Limit: api.NewOptInt(100), Page: api.NewOptInt(1),
		Status:    api.NewOptFileQueryStatus(api.FileQueryStatusActive),
		Sort:      api.NewOptFileQuerySort(api.FileQuerySortName),
		Order:     api.NewOptFileQueryOrder(api.FileQueryOrderAsc),
		Operation: api.NewOptFileQueryOperation(api.FileQueryOperationList),
	})
	require.NoError(f.t, err)
	out := map[string]api.File{}
	for _, item := range res.Items {
		out[item.Name] = item
	}
	return out, res.Meta
}

// thumb is what the parent's listing reports for the folder.
func (f *thumbFixture) thumb() api.FolderThumbnail {
	items, _ := f.list(f.parent.ID)
	return items["album"].Thumbnail.Value
}

func (f *thumbFixture) content(name string) string {
	f.t.Helper()
	items, _ := f.list(f.folder.ID)
	require.Contains(f.t, items, name)
	data, err := getInlineContent(f.ctx, f.a.db, items[name].ID.Value, name)
	require.NoError(f.t, err)
	return osmeta.DecodeText(data)
}

func (f *thumbFixture) pointer(name string, content []byte) {
	f.t.Helper()
	file := f.row(name, "file", &f.folder.ID)
	require.NoError(f.t, upsertMetadata(f.a.db, file.ID, models.MetaKeyInlineContent, content, nil))
}

func TestFolderThumbnailByConvention(t *testing.T) {
	f := newThumbFixture(t)
	f.image("holiday.jpg")
	assert.Empty(t, f.thumb().ID, "an ordinary image is not a thumbnail")

	f.image("Cover.JPG")
	assert.Equal(t, "Cover.JPG", f.thumb().Name)
	f.image("folder.webp")
	assert.Equal(t, "folder.webp", f.thumb().Name)
	assert.False(t, f.thumb().Custom)

	// desktop.ini, as Windows writes it, beats a conventional name.
	f.pointer("desktop.ini", osmeta.EncodeUTF16("[ViewState]\r\nLogo=holiday.jpg\r\n"))
	assert.Equal(t, "holiday.jpg", f.thumb().Name)
}

func TestFolderThumbnailChosen(t *testing.T) {
	f := newThumbFixture(t)
	f.pointer("desktop.ini", []byte("[.ShellClassInfo]\r\nInfoTip=mine\r\n"))
	picked := f.image("sunset.png")
	other := f.image("cover.jpg")

	require.NoError(t, f.a.FilesSetFolderThumbnail(f.ctx, api.FilesSetFolderThumbnailParams{ID: picked.ID}))
	assert.Equal(t, api.FolderThumbnail{ID: picked.ID, Name: "sunset.png", Custom: true}, f.thumb())

	items, meta := f.list(f.folder.ID)
	assert.Equal(t, picked.ID, meta.FolderThumbnail.Value.ID)
	alias := items["folder.png"]
	require.True(t, alias.Generated.Value, "folder.png is written for file system clients")
	assert.Equal(t, picked.ID, alias.ReferencedFileId.Value, "it shares the message, nothing is uploaded")
	assert.True(t, items[".directory"].Generated.Value)
	assert.False(t, items["desktop.ini"].Generated.Value, "the user's desktop.ini stays theirs")
	assert.Contains(t, f.content("desktop.ini"), "InfoTip=mine")
	assert.Contains(t, f.content("desktop.ini"), "Logo=sunset.png")
	assert.Contains(t, f.content(".directory"), "Icon=./sunset.png")

	again, _ := f.list(f.folder.ID)
	assert.Equal(t, items, again, "listing again changes nothing")

	// A rename is picked up on the next listing.
	require.NoError(t, f.a.db.Model(&picked).Update("name", "dusk é.png").Error)
	f.list(f.folder.ID)
	assert.Contains(t, f.content(".directory"), "Icon=./dusk é.png")
	assert.Contains(t, f.content("desktop.ini"), "Logo=dusk é.png")

	// Choosing another image moves everything to it.
	require.NoError(t, f.a.FilesSetFolderThumbnail(f.ctx, api.FilesSetFolderThumbnailParams{ID: other.ID}))
	items, _ = f.list(f.folder.ID)
	assert.NotContains(t, items, "folder.png")
	assert.Equal(t, other.ID, items["folder.jpg"].ReferencedFileId.Value)

	// Clearing from any image removes what was written and nothing else.
	require.NoError(t, f.a.FilesClearFolderThumbnail(f.ctx, api.FilesClearFolderThumbnailParams{ID: picked.ID}))
	items, meta = f.list(f.folder.ID)
	assert.ElementsMatch(t, []string{"cover.jpg", "desktop.ini", "dusk é.png"}, slices.Collect(maps.Keys(items)))
	assert.NotContains(t, f.content("desktop.ini"), "Logo")
	assert.Contains(t, f.content("desktop.ini"), "InfoTip=mine")
	assert.False(t, meta.FolderThumbnail.Value.Custom, "cover.jpg takes over again")
}

func TestFolderThumbnailKeepsWhatItDidNotWrite(t *testing.T) {
	f := newThumbFixture(t)
	picked := f.image("a.jpg")
	require.NoError(t, f.a.FilesSetFolderThumbnail(f.ctx, api.FilesSetFolderThumbnailParams{ID: picked.ID}))

	// Someone overwrites a generated file: it is theirs from then on.
	items, _ := f.list(f.folder.ID)
	require.NoError(t, f.a.db.Exec("UPDATE teldrive.files SET updated_at = ? WHERE id = ?",
		time.Now().Add(time.Hour).UTC(), items["folder.jpg"].ID.Value).Error)

	// Deleting the chosen image drops the choice on the next listing.
	require.NoError(t, f.a.db.Model(&picked).Update("status", "pending_deletion").Error)
	items, meta := f.list(f.folder.ID)
	assert.ElementsMatch(t, []string{"folder.jpg"}, slices.Collect(maps.Keys(items)))
	assert.False(t, meta.FolderThumbnail.Value.Custom)

	// Other people's files and non-images are refused.
	stranger := &types.JWTClaims{}
	stranger.Subject = "12345"
	err := f.a.FilesSetFolderThumbnail(auth.WithClaims(context.Background(), stranger),
		api.FilesSetFolderThumbnailParams{ID: items["folder.jpg"].ID.Value})
	assert.Error(t, err)
	text := f.row("notes.txt", "file", &f.folder.ID)
	assert.Error(t, f.a.FilesSetFolderThumbnail(f.ctx, api.FilesSetFolderThumbnailParams{ID: text.ID}))
}
