package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

// ShareHandler handles share link creation, revocation, and public access.
type ShareHandler struct {
	shares  *services.ShareService
	storage storage.StorageBackend
}

func NewShareHandler(db *gorm.DB, storageService storage.StorageBackend) *ShareHandler {
	return &ShareHandler{shares: services.NewShareService(db), storage: storageService}
}

// streamFile sends the shared file as a download.
func (h *ShareHandler) streamFile(w http.ResponseWriter, r *http.Request, link *models.ShareLink) {
	serveObject(w, r, h.storage, objectResponse{
		path:        link.File.StoragePath,
		contentType: link.File.MimeType,
		disposition: contentDisposition("attachment", link.File.Filename),
		version:     link.File.Hash,
		// Every request spends a use, so do not invite clients to split a
		// limited download into several.
		noRanges: link.MaxUses != nil,
	})
}

// showPasswordForm renders the password entry page for a protected share link.
func (h *ShareHandler) showPasswordForm(w http.ResponseWriter, token, filename, errMsg string) {
	if err := render(w, "share_password.html", map[string]any{
		"Title":    "Protected Link",
		"Token":    token,
		"Filename": filename,
		"Error":    errMsg,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// linkOptions reads the options for a new share link from a form. If they are
// invalid it responds with an error and returns false.
func linkOptions(w http.ResponseWriter, r *http.Request) (services.LinkOptions, bool) {
	options := services.LinkOptions{Password: r.FormValue("password")}
	if v := strings.TrimSpace(r.FormValue("expires_at")); v != "" {
		day, err := time.Parse("2006-01-02", v)
		if err != nil {
			http.Error(w, "Invalid expiry date (use YYYY-MM-DD)", http.StatusBadRequest)
			return options, false
		}
		// Expire at end of the chosen day in UTC
		endOfDay := day.AddDate(0, 0, 1).Add(-time.Second)
		options.ExpiresAt = &endOfDay
	}
	if v := strings.TrimSpace(r.FormValue("max_uses")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			http.Error(w, "max_uses must be a positive integer", http.StatusBadRequest)
			return options, false
		}
		options.MaxUses = &n
	}
	return options, true
}

// CreateShareLink handles POST /files/{id}/share.
// Creates a new share link for a file owned by the authenticated user.
func (h *ShareHandler) CreateShareLink(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	fileID, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 63)
	if err != nil {
		http.Error(w, "Invalid file ID", http.StatusBadRequest)
		return
	}
	options, ok := linkOptions(w, r)
	if !ok {
		return
	}

	if _, err := h.shares.ShareFile(user.ID, uint(fileID), options); err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	flash.Success(w, "Share link created.")
	http.Redirect(w, r, "/files/"+strconv.FormatUint(fileID, 10), http.StatusSeeOther)
}

// RevokeShareLink handles POST /share/{token}/revoke.
// Only the owner of the linked file may revoke the link.
func (h *ShareHandler) RevokeShareLink(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	link, err := h.shares.RevokeFileLink(user.ID, chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	http.Redirect(w, r, "/files/"+strconv.FormatUint(uint64(link.FileID), 10), http.StatusSeeOther)
}

// AccessShareLink handles GET /s/{token}.
// Public endpoint — no authentication required.
// Returns 404 for expired, exhausted, revoked, or non-existent tokens (no enumeration).
// If the link is password-protected, renders a password entry form instead of serving the file.
func (h *ShareHandler) AccessShareLink(w http.ResponseWriter, r *http.Request) {
	link, err := h.shares.FileLink(chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// Password-protected: show form, do not consume a use yet.
	if link.PasswordHash != nil {
		h.showPasswordForm(w, link.Token, link.File.Filename, "")
		return
	}
	h.useLink(w, r, link, "")
}

// VerifySharePassword handles POST /s/{token}.
// Validates the submitted password and, if correct, streams the file.
func (h *ShareHandler) VerifySharePassword(w http.ResponseWriter, r *http.Request) {
	link, err := h.shares.FileLink(chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// No password required — redirect to GET which will serve directly.
	if link.PasswordHash == nil {
		http.Redirect(w, r, "/s/"+link.Token, http.StatusSeeOther)
		return
	}
	h.useLink(w, r, link, r.FormValue("password"))
}

func (h *ShareHandler) useLink(w http.ResponseWriter, r *http.Request, link *models.ShareLink, password string) {
	err := h.shares.UseFileLink(link, password)
	if errors.Is(err, services.ErrWrongPassword) {
		h.showPasswordForm(w, link.Token, link.File.Filename, errorMessage(err, ""))
		return
	}
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	h.streamFile(w, r, link)
}
