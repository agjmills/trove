package handlers

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/services"
)

// requireUser returns the logged-in user. If there is none it responds with an
// error and returns nil.
func requireUser(w http.ResponseWriter, r *http.Request) *models.User {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}
	return user
}

// idParam returns the numeric "id" URL parameter. If it is missing it responds
// with an error and returns false. An invalid ID becomes 0, which nothing has, so
// it is handled like any other ID that does not exist.
func idParam(w http.ResponseWriter, r *http.Request, what string) (uint, bool) {
	value := chi.URLParam(r, "id")
	if value == "" {
		http.Error(w, what+" ID is required", http.StatusBadRequest)
		return 0, false
	}
	id, err := strconv.ParseUint(value, 10, 63)
	if err != nil {
		return 0, true
	}
	return uint(id), true
}

// requestedFile returns the logged-in user's file with the "id" URL parameter.
// If there is none it responds with an error and returns nil.
func (h *FileHandler) requestedFile(w http.ResponseWriter, r *http.Request) *models.File {
	user := requireUser(w, r)
	if user == nil {
		return nil
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return nil
	}
	file, err := h.files.Get(user.ID, id)
	if err != nil {
		writeError(w, err, "Internal server error")
		return nil
	}
	return file
}

var statusByKind = map[services.Kind]int{
	services.KindInternal:      http.StatusInternalServerError,
	services.KindInvalid:       http.StatusBadRequest,
	services.KindUnauthorized:  http.StatusUnauthorized,
	services.KindForbidden:     http.StatusForbidden,
	services.KindNotFound:      http.StatusNotFound,
	services.KindConflict:      http.StatusConflict,
	services.KindGone:          http.StatusGone,
	services.KindTooLarge:      http.StatusRequestEntityTooLarge,
	services.KindQuotaExceeded: http.StatusInsufficientStorage,
}

// writeError responds with the status and message of a service error. For
// unexpected errors, which may contain internal details, it shows fallback.
func writeError(w http.ResponseWriter, err error, fallback string) {
	http.Error(w, errorMessage(err, fallback), statusByKind[services.KindOf(err)])
}

// flashError is like writeError, but shows the message on the next page.
func flashError(w http.ResponseWriter, err error, fallback string) {
	flash.Error(w, errorMessage(err, fallback))
}

func errorMessage(err error, fallback string) string {
	if services.KindOf(err) == services.KindInternal {
		logger.Error("request failed", "error", err, "response", fallback)
	}
	var serviceErr *services.Error
	if errors.As(err, &serviceErr) {
		return serviceErr.Message
	}
	return fallback
}

// folderRedirectURL builds a URL-safe redirect path for the files page.
// Returns "/files" for root folder, or "/files?folder=<encoded>" otherwise.
func folderRedirectURL(folderPath string) string {
	if folderPath == "" || folderPath == "/" {
		return "/files"
	}
	return "/files?folder=" + url.QueryEscape(folderPath)
}
