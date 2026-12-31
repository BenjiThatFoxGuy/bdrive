package services

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"net/http/httptest"
	"testing"
)

func TestCatalogueRepair(t *testing.T) {
	f := newCommitFixture(t)
	user := int64(uploadReplayTestUser)
	f.sendPart(t, "lost", "hello")
	lost, err := f.create(f.ctx, "lost.txt", "lost", 5)
	require.NoError(t, err)
	id := lost.ID.Value
	var original models.File
	require.NoError(t, f.db.First(&original, "id=?", id).Error)
	require.NoError(t, f.db.Model(&models.File{}).Where("id=?", id).UpdateColumn("parts", ptrParts(0)).Error)
	f.sendPart(t, "other", "hello")
	other, err := f.create(f.ctx, "safe.txt", "other", 5)
	require.NoError(t, err)
	require.NoError(t, f.db.Where("file_id=?", id).Delete(&models.UploadCommit{}).Error)
	page, err := f.a.scanCatalogue(f.ctx, user, "", false)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	item := page.Items[0]
	require.Equal(t, id, item.ID)
	require.Zero(t, f.parts(t, id)[0].ID, "scan must be read only")
	_, err = f.a.repairCatalogue(f.ctx, user+1, id, item.Version)
	require.Error(t, err)
	f.a.repairHash = func(context.Context, *models.File) (string, error) { return "wrong", nil }
	_, err = f.a.repairCatalogue(f.ctx, user, id, item.Version)
	require.Error(t, err)
	require.Zero(t, f.parts(t, id)[0].ID)
	f.a.repairHash = func(context.Context, *models.File) (string, error) { return *original.Hash, nil }
	result, err := f.a.repairCatalogue(f.ctx, user, id, item.Version)
	require.NoError(t, err)
	require.Equal(t, "verified duplicate", result)
	require.Equal(t, f.parts(t, other.ID.Value)[0].ID, f.parts(t, id)[0].ID)
	page, err = f.a.scanCatalogue(f.ctx, user, "", false)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	_, err = f.a.repairCatalogue(f.ctx, user, id, item.Version)
	require.Error(t, err, "stale scan cannot write again")
}

func TestReconcileFromSnapshotAndConcurrentChange(t *testing.T) {
	f := newCommitFixture(t)
	user := int64(uploadReplayTestUser)
	f.sendPart(t, "s", "photo")
	file, err := f.create(f.ctx, "photo.jpg", "s", 5)
	require.NoError(t, err)
	id := file.ID.Value
	var original models.File
	require.NoError(t, f.db.First(&original, "id=?", id).Error)
	damage := func() {
		require.NoError(t, f.db.Model(&models.File{}).Where("id=?", id).UpdateColumn("parts", ptrParts(0)).Error)
	}
	damage()
	page, err := f.a.scanCatalogue(f.ctx, user, "", false)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	f.a.repairHash = func(context.Context, *models.File) (string, error) { return *original.Hash, nil }
	result, err := f.a.repairCatalogue(f.ctx, user, id, page.Items[0].Version)
	require.NoError(t, err)
	require.Equal(t, "verified upload record", result)
	require.Equal(t, 1001, f.parts(t, id)[0].ID)
	damage()
	page, err = f.a.scanCatalogue(f.ctx, user, "", false)
	require.NoError(t, err)
	f.a.repairHash = func(context.Context, *models.File) (string, error) {
		require.NoError(t, f.db.Model(&models.File{}).Where("id=?", id).UpdateColumn("parts", ptrParts(4000)).Error)
		return *original.Hash, nil
	}
	_, err = f.a.repairCatalogue(f.ctx, user, id, page.Items[0].Version)
	require.Error(t, err)
	require.Equal(t, 4000, f.parts(t, id)[0].ID)
}

func TestCatalogueScanDoesNotMistakeOutageOrInlineForLoss(t *testing.T) {
	f := newCommitFixture(t)
	user := int64(uploadReplayTestUser)
	f.sendPart(t, "s", "photo")
	file, err := f.create(f.ctx, "photo.jpg", "s", 5)
	require.NoError(t, err)
	f.a.lookupFileParts = func(context.Context, *models.File) ([]types.Part, error) { return nil, errors.New("offline") }
	p, err := f.a.scanCatalogue(f.ctx, user, "", true)
	require.NoError(t, err)
	require.Len(t, p.Items, 1)
	require.False(t, p.Items[0].CanRepair)
	require.True(t, p.Items[0].Unavailable)
	_, err = f.a.repairCatalogue(f.ctx, user, file.ID.Value, p.Items[0].Version)
	require.Error(t, err)
	require.NoError(t, f.db.Exec(`INSERT INTO teldrive.file_metadata (file_id,key,value) VALUES (?, 'inline_content', 'bytes')`, file.ID.Value).Error)
	p, err = f.a.scanCatalogue(f.ctx, user, "", true)
	require.NoError(t, err)
	require.Empty(t, p.Items)
	for _, method := range []string{"GET", "POST"} {
		w := httptest.NewRecorder()
		f.a.UploadRecoveryRouter().ServeHTTP(w, httptest.NewRequest(method, "/catalogue", nil))
		require.Equal(t, 401, w.Code)
	}
}
