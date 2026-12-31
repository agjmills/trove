package handlers

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

// FolderShareHandler handles folder share link creation, revocation, and public access.
type FolderShareHandler struct {
	shares         *services.ShareService
	folders        *services.FolderService
	storage        storage.StorageBackend
	sessionManager *scs.SessionManager
}

func NewFolderShareHandler(db *gorm.DB, storageService storage.StorageBackend, sessionManager *scs.SessionManager) *FolderShareHandler {
	return &FolderShareHandler{
		shares:         services.NewShareService(db),
		folders:        services.NewFolderService(db),
		storage:        storageService,
		sessionManager: sessionManager,
	}
}

// folderShareSessionKey returns the session key used to track that a folder share token has been unlocked.
func folderShareSessionKey(token string) string {
	return "fsl_" + token
}

// isUnlocked reports whether the current session has unlocked this folder share token.
func (h *FolderShareHandler) isUnlocked(r *http.Request, token string) bool {
	return h.sessionManager.GetBool(r.Context(), folderShareSessionKey(token))
}

// showFolderPasswordForm renders the password entry form for a protected folder share.
func (h *FolderShareHandler) showFolderPasswordForm(w http.ResponseWriter, token, folderName, errMsg string) {
	if err := render(w, "folder_share_password.html", map[string]any{
		"Title":      "Protected Link",
		"Token":      token,
		"FolderName": folderName,
		"Error":      errMsg,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func folderDisplayName(folder string) string {
	if folder == "/" {
		return "Root"
	}
	return path.Base(folder)
}

// renderFolderListing renders the public folder view with all accessible files.
func (h *FolderShareHandler) renderFolderListing(w http.ResponseWriter, link *models.FolderShareLink) {
	files, err := h.shares.FilesInFolderLink(link)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	folderName := folderDisplayName(link.FolderPath)
	if err := render(w, "folder_share_view.html", map[string]any{
		"Title":      folderName + " — Shared Folder",
		"Token":      link.Token,
		"FolderName": folderName,
		"Files":      files,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// ShowFolderShareManagement handles GET /folders/view — share management for a folder (auth required).
func (h *FolderShareHandler) ShowFolderShareManagement(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	folderPath := services.SanitizeFolderPath(r.URL.Query().Get("path"))
	exists, err := h.folders.Exists(user.ID, folderPath)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	if !exists {
		http.NotFound(w, r)
		return
	}
	shareLinks, err := h.shares.FolderLinks(user.ID, folderPath)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	folderName := folderDisplayName(folderPath)
	if err := render(w, "folder_view.html", map[string]any{
		"Title":      folderName + " — Sharing",
		"User":       user,
		"FolderPath": folderPath,
		"FolderName": folderName,
		"ShareLinks": shareLinks,
		"Flash":      flash.Get(w, r),
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// CreateFolderShareLink handles POST /folders/share.
func (h *FolderShareHandler) CreateFolderShareLink(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	options, ok := linkOptions(w, r)
	if !ok {
		return
	}
	link, err := h.shares.ShareFolder(user.ID, services.SanitizeFolderPath(r.FormValue("folder_path")), options)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	flash.Success(w, "Folder share link created.")
	http.Redirect(w, r, "/folders/view?path="+url.QueryEscape(link.FolderPath), http.StatusSeeOther)
}

// RevokeFolderShareLink handles POST /f/{token}/revoke — only the owner may revoke.
func (h *FolderShareHandler) RevokeFolderShareLink(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	link, err := h.shares.RevokeFolderLink(user.ID, chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	flash.Success(w, "Share link revoked.")
	http.Redirect(w, r, "/folders/view?path="+url.QueryEscape(link.FolderPath), http.StatusSeeOther)
}

// AccessFolderShareLink handles GET /f/{token} — public endpoint.
func (h *FolderShareHandler) AccessFolderShareLink(w http.ResponseWriter, r *http.Request) {
	link, err := h.shares.FolderLink(chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// Restricted links count one use per session
	restricted := link.PasswordHash != nil || link.MaxUses != nil
	if restricted && h.isUnlocked(r, link.Token) {
		h.renderFolderListing(w, link)
		return
	}
	if link.PasswordHash != nil {
		h.showFolderPasswordForm(w, link.Token, path.Base(link.FolderPath), "")
		return
	}

	if err := h.shares.UseFolderLink(link, ""); err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	if restricted {
		h.sessionManager.Put(r.Context(), folderShareSessionKey(link.Token), true)
	}
	h.renderFolderListing(w, link)
}

// VerifyFolderSharePassword handles POST /f/{token} — validates password, unlocks via session.
func (h *FolderShareHandler) VerifyFolderSharePassword(w http.ResponseWriter, r *http.Request) {
	link, err := h.shares.FolderLink(chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	if link.PasswordHash != nil {
		err := h.shares.UseFolderLink(link, r.FormValue("password"))
		if errors.Is(err, services.ErrWrongPassword) {
			h.showFolderPasswordForm(w, link.Token, path.Base(link.FolderPath), errorMessage(err, ""))
			return
		}
		if err != nil {
			writeError(w, err, "Internal server error")
			return
		}
		h.sessionManager.Put(r.Context(), folderShareSessionKey(link.Token), true)
	}
	http.Redirect(w, r, "/f/"+link.Token, http.StatusSeeOther)
}

// DownloadSharedFolderFile handles GET /f/{token}/files/{id} — public file download.
func (h *FolderShareHandler) DownloadSharedFolderFile(w http.ResponseWriter, r *http.Request) {
	link, err := h.shares.FolderLink(chi.URLParam(r, "token"))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// Opening the listing is what uses up a limited link, so downloads need a
	// session that has done so.
	if (link.PasswordHash != nil || link.MaxUses != nil) && !h.isUnlocked(r, link.Token) {
		http.Redirect(w, r, "/f/"+link.Token, http.StatusSeeOther)
		return
	}

	fileID, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 63)
	if err != nil {
		http.Error(w, "Invalid file ID", http.StatusBadRequest)
		return
	}
	file, err := h.shares.FileInFolderLink(link, uint(fileID))
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	serveObject(w, r, h.storage, objectResponse{
		path:        file.StoragePath,
		contentType: file.MimeType,
		disposition: contentDisposition("attachment", file.Filename),
		version:     file.Hash,
	})
}
