package services

// A folder's thumbnail is an image directly inside it: one a user chose, else
// one named by desktop.ini or .directory, else one with a conventional name.
//
// A choice is also written into the folder as files, so that clients which only
// see the file system (rclone mounts, media servers) get it too.

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/category"
	"github.com/tgdrive/teldrive/internal/events"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/osmeta"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	// metaFolderThumbnail is kept on a folder: text_value is the chosen image,
	// value is the file name last written into the pointer files.
	metaFolderThumbnail = "folder_thumbnail"
	// metaGenerated marks a file written here. text_value is its updated_at, so
	// a file anyone has touched since stops counting as ours.
	metaGenerated = "generated_thumbnail"
)

const sqlGenerated = `EXISTS (SELECT 1 FROM teldrive.file_metadata g WHERE g.file_id = f.id
	AND g.key = 'generated_thumbnail' AND g.text_value = f.updated_at::text)`

var thumbExts = []string{".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".bmp"}

// thumbStems are the conventional names, best first.
var thumbStems = []string{"folder", ".folder", "cover", "poster", "front", "default",
	"thumb", "thumbnail", "albumart", "albumartsmall", "movie", "show", "jacket"}

// pointerFiles name a folder's image from inside it.
var pointerFiles = []struct {
	name, section, key, prefix, eol, header string
}{
	{"desktop.ini", "ViewState", "Logo", "", "\r\n", "[ViewState]\r\nMode=\r\nVid=\r\nFolderType=Generic\r\n"},
	{".directory", "Desktop Entry", "Icon", "./", "\n", "[Desktop Entry]\n"},
}

func isThumbImage(name string) bool {
	return slices.Contains(thumbExts, strings.ToLower(filepath.Ext(name)))
}

// thumbRank orders conventionally named images; lower wins, -1 is no match.
func thumbRank(name string) int {
	lower := strings.ToLower(name)
	ext := slices.Index(thumbExts, filepath.Ext(lower))
	if ext < 0 {
		return -1
	}
	stem := strings.TrimSuffix(lower, filepath.Ext(lower))
	i := slices.Index(thumbStems, stem)
	// Windows Media Player writes AlbumArt_{GUID}_Large.jpg.
	if i < 0 && strings.HasPrefix(stem, "albumart_") && strings.HasSuffix(stem, "_large") {
		i = slices.Index(thumbStems, "albumart")
	}
	if i < 0 {
		return -1
	}
	return i*len(thumbExts) + ext
}

// pointerTarget returns the image in the same folder that a desktop.ini or
// .directory names, or "".
func pointerTarget(fileName string, content []byte) string {
	text := osmeta.DecodeText(content)
	var values []string
	if strings.EqualFold(fileName, "desktop.ini") {
		icon, _, _ := strings.Cut(osmeta.INIValue(text, ".ShellClassInfo", "IconResource"), ",")
		values = []string{osmeta.INIValue(text, "ViewState", "Logo"), icon,
			osmeta.INIValue(text, ".ShellClassInfo", "IconFile")}
	} else {
		values = []string{osmeta.INIValue(text, "Desktop Entry", "Icon")}
	}
	for _, value := range values {
		value = strings.TrimPrefix(strings.TrimPrefix(value, "./"), ".\\")
		if value != "" && !strings.ContainsAny(value, `/\`) && isThumbImage(value) {
			return value
		}
	}
	return ""
}

type folderChild struct {
	ID       string
	Name     string
	ParentID string
}

// folderThumbnails resolves the thumbnail of each folder that has one.
func folderThumbnails(db *gorm.DB, userID int64, folderIDs []string) (map[string]api.FolderThumbnail, error) {
	out := map[string]api.FolderThumbnail{}
	if len(folderIDs) == 0 {
		return out, nil
	}
	var chosen []folderChild
	if err := db.Raw(`SELECT f.id, f.name, f.parent_id FROM teldrive.file_metadata m
		JOIN teldrive.files f ON f.id::text = m.text_value AND f.parent_id = m.file_id
		WHERE m.key = ? AND m.file_id IN ? AND f.user_id = ? AND f.status = 'active'`,
		metaFolderThumbnail, folderIDs, userID).Scan(&chosen).Error; err != nil {
		return nil, err
	}
	for _, c := range chosen {
		out[c.ParentID] = api.FolderThumbnail{ID: c.ID, Name: c.Name, Custom: true}
	}

	names := []string{}
	for _, stem := range thumbStems {
		for _, ext := range thumbExts {
			names = append(names, stem+ext)
		}
	}
	for _, p := range pointerFiles {
		names = append(names, p.name)
	}
	var children []folderChild
	if err := db.Raw(`SELECT f.id, f.name, f.parent_id FROM teldrive.files f
		WHERE f.parent_id IN ? AND f.user_id = ? AND f.status = 'active' AND f.type = 'file'
		AND (lower(f.name) IN ? OR lower(f.name) LIKE 'albumart\_%\_large.jpg') AND NOT `+sqlGenerated+`
		ORDER BY f.name`, folderIDs, userID, names).Scan(&children).Error; err != nil {
		return nil, err
	}

	// Pointer files win over names.
	for _, c := range children {
		if _, done := out[c.ParentID]; done || thumbRank(c.Name) >= 0 {
			continue
		}
		var meta []models.FileMetadata
		if err := db.Where("file_id = ? AND key = ?", c.ID, models.MetaKeyInlineContent).Limit(1).Find(&meta).Error; err != nil {
			return nil, err
		}
		if len(meta) == 0 {
			continue
		}
		target := pointerTarget(c.Name, meta[0].Value)
		if target == "" {
			continue
		}
		var found []folderChild
		if err := db.Raw(`SELECT id, name, parent_id FROM teldrive.files WHERE parent_id = ? AND user_id = ?
			AND status = 'active' AND type = 'file' AND lower(name) = lower(?) LIMIT 1`,
			c.ParentID, userID, target).Scan(&found).Error; err != nil {
			return nil, err
		}
		if len(found) == 1 {
			out[c.ParentID] = api.FolderThumbnail{ID: found[0].ID, Name: found[0].Name}
		}
	}

	best := map[string]folderChild{}
	for _, c := range children {
		rank := thumbRank(c.Name)
		if current, ok := best[c.ParentID]; rank >= 0 && (!ok || rank < thumbRank(current.Name)) {
			best[c.ParentID] = c
		}
	}
	for folderID, c := range best {
		if _, done := out[folderID]; !done {
			out[folderID] = api.FolderThumbnail{ID: c.ID, Name: c.Name}
		}
	}
	return out, nil
}

// generatedFiles reports which of the files were written here.
func generatedFiles(db *gorm.DB, fileIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(fileIDs) == 0 {
		return out, nil
	}
	var ids []string
	if err := db.Raw("SELECT f.id FROM teldrive.files f WHERE f.id IN ? AND "+sqlGenerated, fileIDs).Scan(&ids).Error; err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

var folderThumbLocks sync.Map // folder id -> *sync.Mutex

// syncFolderThumbnail makes the folder's files match the chosen thumbnail. It
// is safe to repeat, and drops a choice whose image has left the folder.
func (a *apiService) syncFolderThumbnail(ctx context.Context, userID int64, folderID string) error {
	lock, _ := folderThumbLocks.LoadOrStore(folderID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	db := a.db.WithContext(ctx)
	var picks []models.FileMetadata
	if err := db.Where("file_id = ? AND key = ?", folderID, metaFolderThumbnail).Limit(1).Find(&picks).Error; err != nil {
		return err
	}
	if len(picks) == 0 {
		return nil
	}
	written := string(picks[0].Value)

	var source *models.File
	if id := derefString(picks[0].TextValue); id != "" {
		var files []models.File
		if err := db.Where("id = ? AND parent_id = ? AND user_id = ? AND status = 'active' AND type = 'file'",
			id, folderID, userID).Limit(1).Find(&files).Error; err != nil {
			return err
		}
		if len(files) == 1 && isThumbImage(files[0].Name) {
			source = &files[0]
		}
	}

	if err := a.syncPointerFiles(ctx, userID, folderID, source, written); err != nil {
		return err
	}
	if err := a.syncThumbAlias(ctx, userID, folderID, source); err != nil {
		return err
	}
	if source == nil {
		return db.Where("file_id = ? AND key = ?", folderID, metaFolderThumbnail).Delete(&models.FileMetadata{}).Error
	}
	return db.Exec("UPDATE teldrive.file_metadata SET value = ? WHERE file_id = ? AND key = ?",
		[]byte(source.Name), folderID, metaFolderThumbnail).Error
}

type thumbFile struct {
	models.File
	Generated bool
}

func (a *apiService) thumbFiles(ctx context.Context, userID int64, folderID, where string, args ...any) ([]thumbFile, error) {
	var out []thumbFile
	err := a.db.WithContext(ctx).Raw("SELECT f.*, "+sqlGenerated+` AS generated FROM teldrive.files f
		WHERE f.parent_id = ? AND f.user_id = ? AND f.status = 'active' AND f.type = 'file' AND `+where,
		append([]any{folderID, userID}, args...)...).Scan(&out).Error
	return out, err
}

func (a *apiService) syncPointerFiles(ctx context.Context, userID int64, folderID string, source *models.File, written string) error {
	for _, p := range pointerFiles {
		existing, err := a.thumbFiles(ctx, userID, folderID, "lower(f.name) = ?", p.name)
		if err != nil {
			return err
		}
		value := ""
		if source != nil {
			value = p.prefix + source.Name
		}
		if len(existing) == 0 {
			if value != "" {
				text := osmeta.SetINIValue(p.header, p.section, p.key, value, p.eol)
				if err := a.writeGenerated(ctx, userID, folderID, p.name, encodePointer(p.name, text)); err != nil {
					return err
				}
			}
			continue
		}
		file := existing[0]
		content, err := getInlineContent(ctx, a.db, file.ID, file.Name)
		if err != nil {
			return err
		}
		if content == nil {
			continue // stored on Telegram, so not ours to edit
		}
		text := osmeta.DecodeText(content)
		current := osmeta.INIValue(text, p.section, p.key)
		if current == value || (value == "" && (written == "" || current != p.prefix+written)) {
			continue
		}
		// A file we made holds nothing but our line and the header.
		if value == "" && file.Generated {
			if err := a.db.WithContext(ctx).Delete(&models.File{}, "id = ?", file.ID).Error; err != nil {
				return err
			}
			a.forgetThumbFile(ctx, userID, &file.File, events.OpDelete)
			continue
		}
		data := encodePointer(p.name, osmeta.SetINIValue(text, p.section, p.key, value, p.eol))
		if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := upsertMetadata(tx, file.ID, models.MetaKeyInlineContent, data, nil); err != nil {
				return err
			}
			if err := tx.Exec("UPDATE teldrive.files SET size = ?, hash = NULL, updated_at = ? WHERE id = ?",
				len(data), time.Now().UTC(), file.ID).Error; err != nil {
				return err
			}
			if file.Generated {
				return markGenerated(tx, file.ID)
			}
			return nil
		}); err != nil {
			return err
		}
		a.forgetThumbFile(ctx, userID, &file.File, events.OpCreate)
	}
	return nil
}

func encodePointer(name, text string) []byte {
	if name == "desktop.ini" && !osmeta.IsASCII(text) {
		return osmeta.EncodeUTF16(text)
	}
	return []byte(text)
}

func markGenerated(tx *gorm.DB, fileID string) error {
	return tx.Exec(`INSERT INTO teldrive.file_metadata (file_id, key, text_value)
		SELECT id, ?, updated_at::text FROM teldrive.files WHERE id = ?
		ON CONFLICT (file_id, key) DO UPDATE SET text_value = EXCLUDED.text_value`, metaGenerated, fileID).Error
}

func (a *apiService) writeGenerated(ctx context.Context, userID int64, folderID, name string, content []byte) error {
	file := models.File{
		Name: name, Type: "file", MimeType: "text/plain", UserId: userID, ParentId: &folderID, Status: "active",
		Category: utils.Ptr(string(category.GetCategory(name))), Size: utils.Ptr(int64(len(content))),
		Encrypted: utils.Ptr(false), UpdatedAt: utils.Ptr(time.Now().UTC()),
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&file).Error; err != nil {
			return err
		}
		if err := upsertMetadata(tx, file.ID, models.MetaKeyInlineContent, content, nil); err != nil {
			return err
		}
		return markGenerated(tx, file.ID)
	}); err != nil {
		return err
	}
	a.forgetThumbFile(ctx, userID, &file, events.OpCreate)
	return nil
}

// syncThumbAlias keeps folder.<ext> pointing at the chosen image's Telegram
// message, for clients that only look for that name. Nothing is uploaded.
func (a *apiService) syncThumbAlias(ctx context.Context, userID int64, folderID string, source *models.File) error {
	existing, err := a.thumbFiles(ctx, userID, folderID, "lower(f.name) LIKE 'folder.%'")
	if err != nil {
		return err
	}
	name := ""
	if source != nil && source.ChannelId != nil && source.Parts != nil {
		name = "folder" + strings.ToLower(filepath.Ext(source.Name))
	}
	// Someone's own folder image is left to do the job.
	for _, f := range existing {
		if !f.Generated && isThumbImage(f.Name) {
			name = ""
		}
	}
	kept := false
	for _, f := range existing {
		if !f.Generated {
			continue
		}
		if name != "" && strings.EqualFold(f.Name, name) && f.ChannelId != nil &&
			*f.ChannelId == *source.ChannelId && slices.Equal(partIDs(f.Parts), partIDs(source.Parts)) {
			kept = true
			continue
		}
		// The cleanup job removes the message only if nothing else uses it.
		if err := a.db.WithContext(ctx).Exec("UPDATE teldrive.files SET status = 'pending_deletion' WHERE id = ?", f.ID).Error; err != nil {
			return err
		}
		a.forgetThumbFile(ctx, userID, &f.File, events.OpDelete)
	}
	if name == "" || kept {
		return nil
	}
	alias := *source
	alias.ID, alias.Name, alias.Starred = "", name, utils.Ptr(false)
	alias.UpdatedAt = utils.Ptr(time.Now().UTC())
	if alias.ReferencedFileId == nil {
		alias.ReferencedFileId = &source.ID
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The same lock Telegram deletion takes while looking for references.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", *source.ChannelId).Error; err != nil {
			return err
		}
		var alive int64
		if err := tx.Model(&models.File{}).Where("id = ? AND status = 'active'", source.ID).Count(&alive).Error; err != nil {
			return err
		}
		if alive != 1 {
			return nil
		}
		if err := tx.Create(&alias).Error; err != nil {
			return err
		}
		return markGenerated(tx, alias.ID)
	}); err != nil {
		return err
	}
	if alias.ID != "" {
		a.forgetThumbFile(ctx, userID, &alias, events.OpCreate)
	}
	return nil
}

func partIDs(parts *datatypes.JSONSlice[api.Part]) []int {
	var ids []int
	if parts != nil {
		for _, p := range *parts {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// forgetThumbFile drops cached copies and tells listeners the folder changed.
func (a *apiService) forgetThumbFile(ctx context.Context, userID int64, file *models.File, op events.EventType) {
	a.cache.Delete(ctx, cache.KeyFile(file.ID), cache.KeyFileMessages(file.ID))
	if a.fileCache != nil {
		a.fileCache.Delete(file.ID)
	}
	a.events.Record(op, userID, &models.Source{
		ID: file.ID, Type: file.Type, Name: file.Name, ParentID: derefString(file.ParentId),
	})
}

// thumbTarget loads one of the caller's active files or folders.
func (a *apiService) thumbTarget(ctx context.Context, id string) (*models.File, error) {
	var file models.File
	if err := a.db.WithContext(ctx).Where("id = ? AND user_id = ? AND status = 'active'", id, auth.GetUser(ctx)).
		First(&file).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, &apiError{err: errors.New("file not found"), code: http.StatusNotFound}
		}
		return nil, &apiError{err: err}
	}
	return &file, nil
}

// chooseThumbnail records the choice ("" clears it) and writes it out.
func (a *apiService) chooseThumbnail(ctx context.Context, folderID, imageID string) error {
	err := a.db.WithContext(ctx).Exec(`INSERT INTO teldrive.file_metadata (file_id, key, text_value)
		VALUES (?, ?, ?) ON CONFLICT (file_id, key) DO UPDATE SET text_value = EXCLUDED.text_value`,
		folderID, metaFolderThumbnail, imageID).Error
	if err == nil {
		err = a.syncFolderThumbnail(ctx, auth.GetUser(ctx), folderID)
	}
	if err != nil {
		logging.FromContext(ctx).Error("folder_thumbnail.save_failed", zap.Error(err))
		return &apiError{err: errors.New("could not save the folder thumbnail")}
	}
	return nil
}

func (a *apiService) FilesSetFolderThumbnail(ctx context.Context, params api.FilesSetFolderThumbnailParams) error {
	file, err := a.thumbTarget(ctx, params.ID)
	if err != nil {
		return err
	}
	if file.Type != "file" || !isThumbImage(file.Name) {
		return &apiError{err: errors.New("only an image can be a folder thumbnail"), code: http.StatusBadRequest}
	}
	if file.ParentId == nil {
		return &apiError{err: errors.New("this image is not inside a folder"), code: http.StatusBadRequest}
	}
	return a.chooseThumbnail(ctx, *file.ParentId, file.ID)
}

func (a *apiService) FilesClearFolderThumbnail(ctx context.Context, params api.FilesClearFolderThumbnailParams) error {
	file, err := a.thumbTarget(ctx, params.ID)
	if err != nil {
		return err
	}
	folderID := file.ID
	if file.Type != "folder" {
		folderID = derefString(file.ParentId)
	}
	var chosen int64
	if err := a.db.WithContext(ctx).Model(&models.FileMetadata{}).
		Where("file_id = ? AND key = ?", folderID, metaFolderThumbnail).Count(&chosen).Error; err != nil {
		return &apiError{err: err}
	}
	if chosen == 0 {
		return nil
	}
	return a.chooseThumbnail(ctx, folderID, "")
}

// refreshFolderThumbnail brings the folder being listed up to date, so that
// renames, moves and deletions are reflected without hooking each of them.
func (a *apiService) refreshFolderThumbnail(ctx context.Context, userID int64, params *api.FilesListParams) {
	if params.Operation.Value != api.FileQueryOperationList {
		return
	}
	folderID := params.ParentId.Value
	if folderID == "" && params.Path.Value != "" {
		id, err := resolvePathID(a.db, params.Path.Value, userID)
		if err != nil || id == nil {
			return
		}
		folderID = *id
	}
	if folderID == "" || folderID == "nil" {
		return
	}
	var chosen int64
	// Scoped to the caller: the id comes from the request.
	err := a.db.WithContext(ctx).Raw(`SELECT count(*) FROM teldrive.file_metadata m JOIN teldrive.files f ON f.id = m.file_id
		WHERE m.key = ? AND f.id::text = ? AND f.user_id = ?`, metaFolderThumbnail, folderID, userID).Scan(&chosen).Error
	if err == nil && chosen > 0 {
		err = a.syncFolderThumbnail(ctx, userID, folderID)
	}
	if err != nil {
		logging.FromContext(ctx).Warn("folder_thumbnail.refresh_failed", zap.Error(err))
	}
}
