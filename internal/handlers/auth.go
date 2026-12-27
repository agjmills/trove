package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/alexedwards/scs/v2"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/metrics"
)

// isJSONRequest checks if the request expects JSON format.
// It uses a prefix match to handle Content-Type values like "application/json; charset=utf-8".
func isJSONRequest(r *http.Request) bool {
	contentType := r.Header.Get("Content-Type")
	return strings.HasPrefix(contentType, "application/json")
}

type AuthHandler struct {
	db             *gorm.DB
	cfg            *config.Config
	sessionManager *scs.SessionManager
}

func NewAuthHandler(db *gorm.DB, cfg *config.Config, sessionManager *scs.SessionManager) *AuthHandler {
	return &AuthHandler{
		db:             db,
		cfg:            cfg,
		sessionManager: sessionManager,
	}
}

type RegisterRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.EnableRegistration {
		http.Error(w, "Registration is disabled", http.StatusForbidden)
		return
	}

	var req RegisterRequest

	isJSON := isJSONRequest(r)
	if isJSON {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
	} else {
		req.Username = r.FormValue("username")
		req.Email = r.FormValue("email")
		req.Password = r.FormValue("password")
	}

	if req.Username == "" || req.Email == "" || req.Password == "" {
		if isJSON {
			http.Error(w, "All fields are required", http.StatusBadRequest)
		} else {
			if err := render(w, "register.html", map[string]any{
				"Title":              "Register",
				"Error":              "All fields are required",
				"EnableRegistration": h.cfg.EnableRegistration,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	var existing models.User
	if err := h.db.Where("username = ? OR email = ?", req.Username, req.Email).First(&existing).Error; err == nil {
		metrics.RecordRegistration(false)
		http.Error(w, "Username or email already exists", http.StatusConflict)
		return
	}

	passwordHash, err := auth.HashPassword(req.Password, h.cfg.BcryptCost)
	if err != nil {
		http.Error(w, "Failed to hash password", http.StatusInternalServerError)
		return
	}

	user := models.User{
		Username:     req.Username,
		Email:        req.Email,
		PasswordHash: passwordHash,
		StorageQuota: h.cfg.DefaultUserQuota,
	}

	// Use a serializable transaction to atomically check count and create user.
	// This prevents race condition where multiple concurrent registrations
	// could all see zero users and all become admins.
	// SERIALIZABLE isolation works on both SQLite and PostgreSQL.
	err = h.db.Transaction(func(tx *gorm.DB) error {
		var userCount int64
		if err := tx.Model(&models.User{}).Count(&userCount).Error; err != nil {
			return err
		}
		user.IsAdmin = userCount == 0
		return tx.Create(&user).Error
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		metrics.RecordRegistration(false)
		http.Error(w, "Failed to create user", http.StatusInternalServerError)
		return
	}

	// Create session using scs
	if err := auth.StartSession(r.Context(), h.sessionManager, &user); err != nil {
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}
	metrics.RecordRegistration(true)

	if isJSON {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       user.ID,
			"username": user.Username,
			"email":    user.Email,
		})
	} else {
		http.Redirect(w, r, "/files", http.StatusSeeOther)
	}
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest

	isJSON := isJSONRequest(r)
	if isJSON {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
	} else {
		req.Username = r.FormValue("username")
		req.Password = r.FormValue("password")
	}

	var user models.User
	if err := h.db.Where("username = ?", req.Username).First(&user).Error; err != nil {
		metrics.RecordLogin(false)
		if isJSON {
			http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		} else {
			if err := render(w, "login.html", map[string]any{
				"Title":              "Login",
				"Error":              "Invalid credentials",
				"EnableRegistration": h.cfg.EnableRegistration,
				"OIDCEnabled":        h.cfg.OIDCEnabled,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	if !auth.VerifyPassword(user.PasswordHash, req.Password) {
		metrics.RecordLogin(false)
		if isJSON {
			http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		} else {
			if err := render(w, "login.html", map[string]any{
				"Title":              "Login",
				"Error":              "Invalid credentials",
				"EnableRegistration": h.cfg.EnableRegistration,
				"OIDCEnabled":        h.cfg.OIDCEnabled,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	// Create session using scs
	if err := auth.StartSession(r.Context(), h.sessionManager, &user); err != nil {
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}
	metrics.RecordLogin(true)

	if isJSON {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       user.ID,
			"username": user.Username,
			"email":    user.Email,
		})
	} else {
		http.Redirect(w, r, "/files", http.StatusSeeOther)
	}
}

func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	// Destroy session using scs
	err := h.sessionManager.Destroy(r.Context())
	if err != nil {
		http.Error(w, "Failed to logout", http.StatusInternalServerError)
		return
	}

	if isJSONRequest(r) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Logged out"})
	} else {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

// Page rendering methods

func (h *AuthHandler) ShowLogin(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user != nil {
		http.Redirect(w, r, "/files", http.StatusSeeOther)
		return
	}

	if err := render(w, "login.html", map[string]any{
		"Title":              "Login",
		"EnableRegistration": h.cfg.EnableRegistration,
		"OIDCEnabled":        h.cfg.OIDCEnabled,
		"Flash":              flash.Get(w, r),
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AuthHandler) ShowRegister(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.EnableRegistration {
		http.NotFound(w, r)
		return
	}

	user := auth.GetUser(r)
	if user != nil {
		http.Redirect(w, r, "/files", http.StatusSeeOther)
		return
	}

	if err := render(w, "register.html", map[string]any{
		"Title":              "Register",
		"EnableRegistration": h.cfg.EnableRegistration,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AuthHandler) ShowSettings(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	if err := render(w, "settings.html", map[string]any{
		"Title":      "Settings",
		"User":       user,
		"FullWidth":  true,
		"IsOIDCUser": user.IdentityProvider == "oidc",
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
	ConfirmPassword string `json:"confirm_password"`
}

func (h *AuthHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	isJSON := isJSONRequest(r)
	if user == nil {
		if isJSON {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		} else {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		}
		return
	}

	// OIDC users have no password; block the endpoint entirely.
	if user.IdentityProvider == "oidc" {
		if isJSON {
			http.Error(w, "Password changes are not available for SSO accounts", http.StatusForbidden)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":      "Settings",
				"User":       user,
				"FullWidth":  true,
				"IsOIDCUser": true,
				"Error":      "Password changes are not available for SSO accounts.",
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	var req ChangePasswordRequest

	if isJSON {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
	} else {
		req.CurrentPassword = r.FormValue("current_password")
		req.NewPassword = r.FormValue("new_password")
		req.ConfirmPassword = r.FormValue("confirm_password")
	}

	// Validate input
	if req.CurrentPassword == "" || req.NewPassword == "" || req.ConfirmPassword == "" {
		if isJSON {
			http.Error(w, "All fields are required", http.StatusBadRequest)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":     "Settings",
				"User":      user,
				"Error":     "All fields are required",
				"FullWidth": true,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	if req.NewPassword != req.ConfirmPassword {
		if isJSON {
			http.Error(w, "New passwords do not match", http.StatusBadRequest)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":     "Settings",
				"User":      user,
				"Error":     "New passwords do not match",
				"FullWidth": true,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	if len(req.NewPassword) < 8 {
		if isJSON {
			http.Error(w, "New password must be at least 8 characters", http.StatusBadRequest)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":     "Settings",
				"User":      user,
				"Error":     "New password must be at least 8 characters",
				"FullWidth": true,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	if len(req.NewPassword) > 72 {
		if isJSON {
			http.Error(w, "New password must be at most 72 characters", http.StatusBadRequest)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":     "Settings",
				"User":      user,
				"Error":     "New password must be at most 72 characters",
				"FullWidth": true,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	// Fetch full user from database to get password hash
	var dbUser models.User
	if err := h.db.First(&dbUser, user.ID).Error; err != nil {
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}

	// Verify current password
	if !auth.VerifyPassword(dbUser.PasswordHash, req.CurrentPassword) {
		if isJSON {
			http.Error(w, "Current password is incorrect", http.StatusUnauthorized)
		} else {
			if err := render(w, "settings.html", map[string]any{
				"Title":     "Settings",
				"User":      user,
				"Error":     "Current password is incorrect",
				"FullWidth": true,
			}); err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}
		return
	}

	// Hash new password
	newPasswordHash, err := auth.HashPassword(req.NewPassword, h.cfg.BcryptCost)
	if err != nil {
		http.Error(w, "Failed to hash new password", http.StatusInternalServerError)
		return
	}

	// Update the password and invalidate every existing session, then log this
	// one back in so only the user's other sessions are signed out.
	sessionVersion := dbUser.SessionVersion + 1
	if err := h.db.Model(&dbUser).Updates(map[string]any{
		"password_hash":   newPasswordHash,
		"session_version": sessionVersion,
	}).Error; err != nil {
		http.Error(w, "Failed to update password", http.StatusInternalServerError)
		return
	}
	dbUser.SessionVersion = sessionVersion
	if err := auth.StartSession(r.Context(), h.sessionManager, &dbUser); err != nil {
		http.Error(w, "Password changed, but your session could not be renewed. Please log in again.", http.StatusInternalServerError)
		return
	}

	if isJSON {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Password changed successfully"})
	} else {
		if err := render(w, "settings.html", map[string]any{
			"Title":     "Settings",
			"User":      user,
			"Success":   "Password changed successfully",
			"FullWidth": true,
		}); err != nil {
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
	}
}
