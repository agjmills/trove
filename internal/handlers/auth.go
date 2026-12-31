package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/alexedwards/scs/v2"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/metrics"
	"github.com/agjmills/trove/internal/services"
)

// isJSONRequest checks if the request expects JSON format.
// It uses a prefix match to handle Content-Type values like "application/json; charset=utf-8".
func isJSONRequest(r *http.Request) bool {
	contentType := r.Header.Get("Content-Type")
	return strings.HasPrefix(contentType, "application/json")
}

type AuthHandler struct {
	cfg            *config.Config
	users          *services.UserService
	sessionManager *scs.SessionManager
}

func NewAuthHandler(db *gorm.DB, cfg *config.Config, sessionManager *scs.SessionManager) *AuthHandler {
	return &AuthHandler{
		cfg:            cfg,
		users:          services.NewUserService(db, cfg),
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

	user, err := h.users.Register(services.NewUser{
		Username: req.Username,
		Email:    req.Email,
		Password: req.Password,
	})
	if err != nil {
		invalid := services.KindOf(err) == services.KindInvalid
		if !invalid {
			metrics.RecordRegistration(false)
		}
		if isJSON || !invalid {
			writeError(w, err, "Failed to create user")
			return
		}
		if err := render(w, "register.html", map[string]any{
			"Title":              "Register",
			"Error":              errorMessage(err, ""),
			"EnableRegistration": h.cfg.EnableRegistration,
		}); err != nil {
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Create session using scs
	if err := auth.StartSession(r.Context(), h.sessionManager, user); err != nil {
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

	user, err := h.users.Authenticate(req.Username, req.Password)
	if err != nil {
		metrics.RecordLogin(false)
		if isJSON || !errors.Is(err, services.ErrInvalidCredentials) {
			writeError(w, err, "Internal server error")
			return
		}
		if err := render(w, "login.html", map[string]any{
			"Title":              "Login",
			"Error":              errorMessage(err, ""),
			"EnableRegistration": h.cfg.EnableRegistration,
			"OIDCEnabled":        h.cfg.OIDCEnabled,
		}); err != nil {
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Create session using scs
	if err := auth.StartSession(r.Context(), h.sessionManager, user); err != nil {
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
	renderSettings(w, user, "", "")
}

// renderSettings shows the settings page, with a success or error message if set.
func renderSettings(w http.ResponseWriter, user *models.User, success, failure string) {
	if err := render(w, "settings.html", map[string]any{
		"Title":      "Settings",
		"User":       user,
		"FullWidth":  true,
		"IsOIDCUser": user.IdentityProvider == "oidc",
		"Success":    success,
		"Error":      failure,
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

	updated, err := h.users.ChangePassword(user, req.CurrentPassword, req.NewPassword, req.ConfirmPassword)
	if err != nil {
		if isJSON || services.KindOf(err) == services.KindInternal {
			writeError(w, err, "Failed to update password")
		} else {
			renderSettings(w, user, "", errorMessage(err, ""))
		}
		return
	}

	// The change invalidated every session. Log this one back in, so only the
	// user's other sessions are signed out.
	if err := auth.StartSession(r.Context(), h.sessionManager, updated); err != nil {
		http.Error(w, "Password changed, but your session could not be renewed. Please log in again.", http.StatusInternalServerError)
		return
	}

	const message = "Password changed successfully"
	if isJSON {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	} else {
		renderSettings(w, user, message, "")
	}
}
