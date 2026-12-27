package auth

import (
	"context"
	"net/http"

	"github.com/alexedwards/scs/v2"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
)

type contextKey string

const UserContextKey contextKey = "user"

const (
	sessionUserIDKey  = "user_id"
	sessionVersionKey = "session_version"
)

// StartSession logs the user in on the current session, rotating its token to
// prevent session fixation.
func StartSession(ctx context.Context, sessionManager *scs.SessionManager, user *models.User) error {
	if err := sessionManager.RenewToken(ctx); err != nil {
		return err
	}
	sessionManager.Put(ctx, sessionUserIDKey, int(user.ID))
	sessionManager.Put(ctx, sessionVersionKey, user.SessionVersion)
	return nil
}

// sessionUser returns the user logged in on the current session, or nil if
// there is none or the session was invalidated (see User.SessionVersion).
func sessionUser(ctx context.Context, db *gorm.DB, sessionManager *scs.SessionManager) *models.User {
	userID := sessionManager.GetInt(ctx, sessionUserIDKey)
	if userID == 0 {
		return nil
	}
	var user models.User
	if err := db.First(&user, userID).Error; err != nil {
		return nil
	}
	if sessionManager.GetInt(ctx, sessionVersionKey) != user.SessionVersion {
		return nil
	}
	return &user
}

func RequireAuth(db *gorm.DB, sessionManager *scs.SessionManager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := sessionUser(r.Context(), db, sessionManager)
			if user == nil {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}

			ctx := context.WithValue(r.Context(), UserContextKey, user)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func GetUser(r *http.Request) *models.User {
	user, _ := r.Context().Value(UserContextKey).(*models.User)
	return user
}

func OptionalAuth(db *gorm.DB, sessionManager *scs.SessionManager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user := sessionUser(r.Context(), db, sessionManager); user != nil {
				r = r.WithContext(context.WithValue(r.Context(), UserContextKey, user))
			}
			next.ServeHTTP(w, r)
		})
	}
}
