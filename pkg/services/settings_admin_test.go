package services

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/pkg/models"
)

func TestOnlyAdminsChangeInstanceSettings(t *testing.T) {
	db := openUploadReplayTestDB(t)
	require.NoError(t, db.Exec("DELETE FROM teldrive.users").Error)
	first := models.User{UserId: 1, UserName: "owner", Name: "o", CreatedAt: time.Now().Add(-time.Hour)}
	second := models.User{UserId: 2, UserName: "guest", Name: "g", CreatedAt: time.Now()}
	require.NoError(t, db.Create(&first).Error)
	require.NoError(t, db.Create(&second).Error)

	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, cache: cache.NewNoopCache()}
	ok, err := a.isAdmin(userContext(1), 1)
	require.NoError(t, err)
	require.True(t, ok, "the first user is the admin by default")
	ok, err = a.isAdmin(userContext(2), 2)
	require.NoError(t, err)
	require.False(t, ok)

	a.cnf.JWT.AdminUsers = []string{"@Guest"}
	ok, _ = a.isAdmin(userContext(2), 2)
	require.True(t, ok)
	ok, _ = a.isAdmin(userContext(1), 1)
	require.False(t, ok, "an explicit list replaces the default")

	// No credentials: every write is refused.
	for _, path := range []string{"/thumbnail", "/telegram"} {
		recorder := httptest.NewRecorder()
		a.SettingsRouter().ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, path, strings.NewReader("{}")))
		require.Equal(t, http.StatusUnauthorized, recorder.Code, path)
	}
}
