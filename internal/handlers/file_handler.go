package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
	"github.com/agjmills/trove/internal/transcode"
)

// FileHandler serves the web endpoints for files and folders.
type FileHandler struct {
	cfg     *config.Config
	storage storage.StorageBackend
	files   *services.FileService
	folders *services.FolderService
	uploads *services.UploadService
	shares  *services.ShareService

	stopOnce sync.Once
	stop     chan struct{} // closed when the server starts shutting down
}

func NewFileHandler(db *gorm.DB, cfg *config.Config, storage storage.StorageBackend) *FileHandler {
	return &FileHandler{
		cfg:     cfg,
		storage: storage,
		files:   services.NewFileService(db),
		folders: services.NewFolderService(db),
		uploads: services.NewUploadService(db, cfg, storage),
		shares:  services.NewShareService(db),
		stop:    make(chan struct{}),
	}
}

// StopStreams ends open status streams. They would otherwise keep running until
// the client disconnects and hold up a graceful server shutdown.
func (h *FileHandler) StopStreams() {
	h.stopOnce.Do(func() { close(h.stop) })
}

// Shutdown finishes the queued uploads and stops the background workers. Call it
// after the HTTP server has stopped, so that no new uploads arrive.
func (h *FileHandler) Shutdown() {
	h.StopStreams()
	h.uploads.Shutdown()
}

// ResumeInterruptedUploads picks up uploads that a previous run did not finish.
// Call it once at startup, before serving requests.
func (h *FileHandler) ResumeInterruptedUploads() error {
	return h.uploads.ResumeInterrupted()
}

// WaitForPendingUploads waits for all currently queued uploads to complete.
// This is useful in tests to ensure background processing finishes before assertions.
func (h *FileHandler) WaitForPendingUploads() {
	h.uploads.Wait()
}

// uploadForm is the content of an upload request.
type uploadForm struct {
	received *services.ReceivedFile // nil if the form has no file
	details  services.NewFile
}

// readUploadForm reads a multipart form, streaming its file to disk. The caller
// must discard the received file, also after an error.
func (h *FileHandler) readUploadForm(body io.Reader, boundary string) (uploadForm, error) {
	form := uploadForm{details: services.NewFile{Folder: "/"}}
	reader := multipart.NewReader(body, boundary)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return form, nil
		}
		if err != nil {
			return form, &services.Error{Kind: services.KindInvalid, Message: "Failed to parse multipart form", Err: err}
		}

		switch part.FormName() {
		case "folder":
			if data, err := io.ReadAll(io.LimitReader(part, 1024)); err == nil {
				form.details.Folder = services.SanitizeFolderPath(string(data))
			}
		case "tags":
			data, _ := io.ReadAll(io.LimitReader(part, 4096))
			for _, tag := range strings.Split(string(data), ",") {
				if tag = strings.TrimSpace(tag); tag != "" {
					form.details.Tags = append(form.details.Tags, tag)
				}
			}
		case "file":
			if form.received != nil || part.FileName() == "" {
				break // Only the first file counts
			}
			form.details.Filename = part.FileName()
			form.details.MimeType = part.Header.Get("Content-Type")
			if form.details.MimeType == "" {
				form.details.MimeType = "application/octet-stream"
			}
			if form.received, err = h.uploads.Receive(part); err != nil {
				return form, err
			}
		}
		_ = part.Close() // Also skips the rest of its content
	}
}

func (h *FileHandler) Upload(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}

	// Reject early if the size is known
	tooLarge := services.FileTooLarge(h.cfg.MaxUploadSize)
	if r.ContentLength > h.cfg.MaxUploadSize {
		writeError(w, tooLarge, "")
		return
	}

	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		http.Error(w, "Invalid content type", http.StatusBadRequest)
		return
	}
	if params["boundary"] == "" {
		http.Error(w, "Missing multipart boundary", http.StatusBadRequest)
		return
	}

	form, err := h.readUploadForm(http.MaxBytesReader(w, r.Body, h.cfg.MaxUploadSize), params["boundary"])
	defer form.received.Discard()
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		err = tooLarge
	}
	if err != nil {
		writeError(w, err, "Failed to process upload")
		return
	}
	if form.received == nil {
		http.Error(w, "No file provided", http.StatusBadRequest)
		return
	}

	file, deduplicated, err := h.uploads.Upload(user.ID, form.received, form.details)
	if err != nil {
		writeError(w, err, "Failed to save file metadata")
		return
	}

	switch {
	case deduplicated:
		flash.Success(w, fmt.Sprintf("File \"%s\" uploaded (deduplicated)", file.Filename))
	case file.Filename != file.OriginalFilename:
		flash.Success(w, fmt.Sprintf("File uploaded as \"%s\"", file.Filename))
	default:
		flash.Success(w, "File uploaded successfully.")
	}
	http.Redirect(w, r, folderRedirectURL(file.LogicalPath), http.StatusSeeOther)
}

func (h *FileHandler) Download(w http.ResponseWriter, r *http.Request) {
	file := h.requestedFile(w, r)
	if file == nil {
		return
	}
	serveObject(w, r, h.storage, objectResponse{
		path:        file.StoragePath,
		contentType: file.MimeType,
		disposition: contentDisposition("attachment", file.Filename),
		version:     file.Hash,
	})
}

// Preview serves a file for in-browser preview (inline disposition)
func (h *FileHandler) Preview(w http.ResponseWriter, r *http.Request) {
	file := h.requestedFile(w, r)
	if file == nil {
		return
	}

	// Uploaded content must not run as part of this site: a script in it could
	// act as the logged-in user. The sandbox gives it a separate origin and
	// disables scripts. Browsers' built-in PDF viewers do not work in a sandbox,
	// and do not run page scripts, so PDFs are exempt. nosniff ensures that
	// content labeled as a PDF is not treated as anything else.
	contentType := file.MimeType
	csp := "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; media-src 'self'; frame-ancestors 'self'"
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && mediaType == "application/pdf" {
		contentType = "application/pdf"
		csp = "default-src 'none'; script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; style-src 'unsafe-inline'; img-src 'self' blob: data:; media-src 'self'; worker-src 'self' blob:; connect-src 'self'; frame-ancestors 'self'"
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", csp)

	serveObject(w, r, h.storage, objectResponse{
		path:        file.StoragePath,
		contentType: contentType,
		disposition: contentDisposition("inline", file.Filename),
		version:     file.Hash,
	})
}

// ViewFile displays a file view page with preview and metadata
func (h *FileHandler) ViewFile(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	file := h.requestedFile(w, r)
	if file == nil {
		return
	}

	// For the move dropdown
	uniqueFolders, err := h.folders.Paths(user.ID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	shareLinks, err := h.shares.FileLinks(user.ID, file.ID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// Determine preview capabilities
	canPreview := false
	isImage := false
	isPDF := false
	isAudio := false
	isText := false
	isVideo := transcode.IsVideoFile(file.MimeType, file.Filename)

	mimeType := strings.ToLower(file.MimeType)
	filename := strings.ToLower(file.Filename)

	// Check if file can be previewed
	if strings.HasPrefix(mimeType, "image/") {
		canPreview = true
		isImage = true
	} else if mimeType == "application/pdf" {
		canPreview = true
		isPDF = true
	} else if isVideo {
		canPreview = true
	} else if strings.HasPrefix(mimeType, "audio/") {
		canPreview = true
		isAudio = true
	} else if strings.HasPrefix(mimeType, "text/") ||
		mimeType == "application/json" ||
		mimeType == "application/xml" ||
		mimeType == "application/javascript" ||
		mimeType == "application/x-sh" ||
		isCodeFile(filename) {
		canPreview = true
		isText = true
	}

	// Render template
	data := map[string]interface{}{
		"Title":          file.Filename,
		"User":           user,
		"File":           file,
		"AllFolders":     uniqueFolders,
		"CanPreview":     canPreview,
		"IsImage":        isImage,
		"IsPDF":          isPDF,
		"IsAudio":        isAudio,
		"IsText":         isText,
		"IsVideo":        isVideo,
		"VideoReady":     isVideo && file.TranscodeStatus == transcode.StatusCompleted && file.VideoVariantPath != "",
		"TranscodeState": file.TranscodeStatus,
		"FullWidth":      true,
		"ShareLinks":     shareLinks,
	}

	if err := render(w, "file_view.html", data); err != nil {
		log.Printf("Error rendering file view template: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// isCodeFile checks if a filename has a code file extension
func isCodeFile(filename string) bool {
	codeExtensions := []string{
		".go", ".py", ".js", ".ts", ".jsx", ".tsx", ".java", ".c", ".cpp", ".h", ".hpp",
		".cs", ".php", ".rb", ".rs", ".swift", ".kt", ".scala", ".r", ".m", ".mm",
		".sh", ".bash", ".zsh", ".fish", ".ps1", ".bat", ".cmd",
		".html", ".htm", ".css", ".scss", ".sass", ".less",
		".xml", ".yaml", ".yml", ".toml", ".ini", ".conf", ".config",
		".json", ".md", ".markdown", ".rst", ".txt", ".log",
		".sql", ".graphql", ".proto", ".vue", ".svelte",
	}

	lowerFilename := strings.ToLower(filename)

	// Check exact matches for files without extensions
	if lowerFilename == "makefile" || lowerFilename == "dockerfile" || lowerFilename == "readme" {
		return true
	}

	// Check extensions
	for _, ext := range codeExtensions {
		if strings.HasSuffix(lowerFilename, ext) {
			return true
		}
	}

	return false
}

func (h *FileHandler) Delete(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}

	file, err := h.files.Trash(user.ID, id)
	if err != nil {
		writeError(w, err, "Failed to delete file")
		return
	}
	flash.Success(w, "File deleted.")
	http.Redirect(w, r, folderRedirectURL(file.LogicalPath), http.StatusSeeOther)
}

// RenameFile renames a file, preventing name collisions within the same folder.
func (h *FileHandler) RenameFile(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}

	file, err := h.files.Rename(user.ID, id, r.FormValue("new_name"))
	switch {
	case errors.Is(err, services.ErrUnchanged):
		flash.Success(w, "File name unchanged")
	case err != nil:
		flashError(w, err, "Failed to rename file")
	default:
		flash.Success(w, fmt.Sprintf("File renamed to %s", file.Filename))
	}

	redirect := "/files"
	if file != nil {
		redirect = folderRedirectURL(file.LogicalPath)
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// MoveFile moves a file to a different folder.
func (h *FileHandler) MoveFile(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}

	file, err := h.files.Move(user.ID, id, r.FormValue("destination_folder"))
	switch {
	case errors.Is(err, services.ErrUnchanged):
		flash.Success(w, "File is already in this folder")
	case err != nil:
		flashError(w, err, "Failed to move file")
	default:
		flash.Success(w, fmt.Sprintf("File moved to %s", file.LogicalPath))
	}

	redirect := "/files"
	if file != nil {
		redirect = folderRedirectURL(file.LogicalPath)
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// DismissFailedUpload removes a failed upload and restores the user's quota.
// This allows users to acknowledge and dismiss failed uploads from the UI.
func (h *FileHandler) DismissFailedUpload(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}

	if err := h.files.DismissFailedUpload(user.ID, id); err != nil {
		writeError(w, err, "Failed to dismiss upload")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}
