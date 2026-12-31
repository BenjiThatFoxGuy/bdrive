package services

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
)

// isAdmin reports whether the user may change settings that affect everyone:
// someone listed in jwt.admin-users, or, when the list is empty, the
// instance's first user.
func (a *apiService) isAdmin(ctx context.Context, userID int64) (bool, error) {
	var users []models.User
	query := a.db.WithContext(ctx)
	if len(a.cnf.JWT.AdminUsers) > 0 {
		query = query.Where("user_id = ?", userID)
	} else {
		query = query.Order("created_at, user_id")
	}
	if err := query.Limit(1).Find(&users).Error; err != nil || len(users) == 0 {
		return false, err
	}
	if len(a.cnf.JWT.AdminUsers) == 0 {
		return users[0].UserId == userID, nil
	}
	return slices.ContainsFunc(a.cnf.JWT.AdminUsers, func(name string) bool {
		return users[0].UserName != "" && strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(name), "@"), users[0].UserName)
	}), nil
}

// requireAdmin authenticates a hand-registered route, which has no user in its
// context yet, and writes the refusal itself.
func (a *apiService) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return false
	}
	ok, err := a.isAdmin(ctx, auth.GetUser(ctx))
	if err != nil {
		logging.FromContext(ctx).Error("admin.check_failed", zap.Error(err))
		http.Error(w, `{"error":"could not check permissions"}`, http.StatusInternalServerError)
		return false
	}
	if !ok {
		http.Error(w, `{"error":"only an admin can change this; see jwt.admin-users"}`, http.StatusForbidden)
		return false
	}
	return true
}
