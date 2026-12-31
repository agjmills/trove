package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

type AdminHandler struct {
	cfg     *config.Config
	storage storage.StorageBackend
	users   *services.UserService
}

func NewAdminHandler(db *gorm.DB, cfg *config.Config, storageBackend storage.StorageBackend) *AdminHandler {
	return &AdminHandler{
		cfg:     cfg,
		storage: storageBackend,
		users:   services.NewUserService(db, cfg),
	}
}

// requireAdmin returns the logged-in admin. If the user is not an admin it
// responds with an error and returns nil.
func requireAdmin(w http.ResponseWriter, r *http.Request) *models.User {
	user := auth.GetUser(r)
	if user == nil || !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return nil
	}
	return user
}

// userIDParam returns the "id" URL parameter. If it is invalid it responds with
// an error and returns false.
func userIDParam(w http.ResponseWriter, r *http.Request) (uint, bool) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 32)
	if err != nil {
		http.Error(w, "Invalid user ID", http.StatusBadRequest)
		return 0, false
	}
	return uint(id), true
}

// ShowDashboard displays the admin dashboard with usage statistics
func (h *AdminHandler) ShowDashboard(w http.ResponseWriter, r *http.Request) {
	user := requireAdmin(w, r)
	if user == nil {
		return
	}
	stats, err := h.users.Stats()
	if err != nil {
		writeError(w, err, "Database error")
		return
	}
	if err := render(w, "admin.html", map[string]any{
		"Title":     "Admin Dashboard",
		"User":      user,
		"Stats":     stats,
		"FullWidth": true,
	}); err != nil {
		logger.Error("render error", "error", err)
	}
}

// ShowUsers displays the user management page
func (h *AdminHandler) ShowUsers(w http.ResponseWriter, r *http.Request) {
	user := requireAdmin(w, r)
	if user == nil {
		return
	}
	users, err := h.users.List()
	if err != nil {
		writeError(w, err, "Database error")
		return
	}
	if err := render(w, "admin_users.html", map[string]any{
		"Title":        "User Management",
		"User":         user,
		"Users":        users,
		"Flash":        flash.Get(w, r),
		"FullWidth":    true,
		"DefaultQuota": h.cfg.DefaultUserQuota,
		"OIDCEnabled":  h.cfg.OIDCEnabled,
	}); err != nil {
		logger.Error("render error", "error", err)
	}
}

// CreateUserRequest holds the request data for creating a new user
type CreateUserRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
	IsAdmin  bool   `json:"is_admin"`
}

// CreateUser allows admins to create new users with an initial password
func (h *AdminHandler) CreateUser(w http.ResponseWriter, r *http.Request) {
	if requireAdmin(w, r) == nil {
		return
	}

	var req CreateUserRequest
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
		req.IsAdmin = r.FormValue("is_admin") == "on"
	}

	user, err := h.users.Create(services.NewUser{
		Username: req.Username,
		Email:    req.Email,
		Password: req.Password,
		IsAdmin:  req.IsAdmin,
	})
	if err != nil {
		writeError(w, err, "Failed to create user")
		return
	}

	if isJSON {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       user.ID,
			"username": user.Username,
			"email":    user.Email,
			"is_admin": user.IsAdmin,
		})
	} else {
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
	}
}

// updateUser applies a change to the user with the "id" URL parameter on behalf
// of the logged-in admin.
func (h *AdminHandler) updateUser(w http.ResponseWriter, r *http.Request, failure string, change func(admin *models.User, userID uint) error) {
	admin := requireAdmin(w, r)
	if admin == nil {
		return
	}
	userID, ok := userIDParam(w, r)
	if !ok {
		return
	}
	if err := change(admin, userID); err != nil {
		writeError(w, err, failure)
		return
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ToggleAdmin toggles the admin status of a user
func (h *AdminHandler) ToggleAdmin(w http.ResponseWriter, r *http.Request) {
	h.updateUser(w, r, "Failed to update user", func(admin *models.User, userID uint) error {
		return h.users.ToggleAdmin(admin.ID, userID)
	})
}

// UpdateUserQuota updates a user's storage quota
func (h *AdminHandler) UpdateUserQuota(w http.ResponseWriter, r *http.Request) {
	h.updateUser(w, r, "Failed to update user quota", func(_ *models.User, userID uint) error {
		quota, err := strconv.ParseInt(r.FormValue("quota"), 10, 64)
		if err != nil {
			quota = -1 // Rejected as invalid
		}
		return h.users.SetQuota(userID, quota)
	})
}

// DeleteUser deletes a user and their files in the background (admins cannot delete themselves)
func (h *AdminHandler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	h.updateUser(w, r, "Failed to delete user", func(admin *models.User, userID uint) error {
		return h.users.Delete(admin.ID, userID, h.storage)
	})
}

// ResetUserPassword allows an admin to set a new password for a user
func (h *AdminHandler) ResetUserPassword(w http.ResponseWriter, r *http.Request) {
	h.updateUser(w, r, "Failed to update password", func(_ *models.User, userID uint) error {
		return h.users.ResetPassword(userID, r.FormValue("new_password"))
	})
}

// UpdateUserIDP sets the identity_provider for a user (e.g. "internal" or "oidc").
func (h *AdminHandler) UpdateUserIDP(w http.ResponseWriter, r *http.Request) {
	userID, ok := userIDParam(w, r)
	if !ok {
		return
	}
	var adminID uint
	if admin := auth.GetUser(r); admin != nil {
		adminID = admin.ID
	}

	err := h.users.SetIdentityProvider(adminID, userID, r.FormValue("identity_provider"))
	if errors.Is(err, services.ErrOwnAccountToOIDC) {
		flashError(w, err, "")
	} else if err != nil {
		writeError(w, err, "Failed to update user")
		return
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}
