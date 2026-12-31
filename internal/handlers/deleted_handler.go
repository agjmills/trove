package handlers

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

// DeletedHandler handles deleted items operations
type DeletedHandler struct {
	trash *services.TrashService
}

// NewDeletedHandler creates a new DeletedHandler and starts the background cleanup job
func NewDeletedHandler(db *gorm.DB, cfg *config.Config, storage storage.StorageBackend) *DeletedHandler {
	trash := services.NewTrashService(db, cfg, storage)
	trash.StartCleanup()
	return &DeletedHandler{trash: trash}
}

// Shutdown stops the background cleanup worker
func (h *DeletedHandler) Shutdown() {
	h.trash.Shutdown()
}

// expiresIn describes when an item will be removed for good, or returns "" if never.
func expiresIn(deletedAt *time.Time, retentionDays int) string {
	if deletedAt == nil || retentionDays <= 0 {
		return ""
	}
	remaining := time.Until(deletedAt.Add(time.Duration(retentionDays) * 24 * time.Hour))
	switch {
	case remaining > 24*time.Hour:
		return fmt.Sprintf("%d days", int(remaining.Hours()/24))
	case remaining > time.Hour:
		return fmt.Sprintf("%d hours", int(remaining.Hours()))
	case remaining > 0:
		return "< 1 hour"
	default:
		return "expired"
	}
}

// ShowDeleted displays the user's deleted items
func (h *DeletedHandler) ShowDeleted(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}

	allFiles, folders, err := h.trash.List(user.ID)
	if err != nil {
		writeError(w, err, "Failed to load deleted items")
		return
	}
	page := pageParam(r)
	files, totalPages := paginate(allFiles, page)

	var totalDeletedSize int64
	for _, f := range allFiles {
		totalDeletedSize += f.FileSize
	}
	retentionDays := h.trash.RetentionDays(user)

	type FolderInfo struct {
		ID            uint
		Name          string
		OriginalPath  string
		SoftDeletedAt *time.Time
		ExpiresIn     string
	}
	folderInfos := make([]FolderInfo, 0, len(folders))
	for _, f := range folders {
		folderInfos = append(folderInfos, FolderInfo{
			ID:            f.ID,
			Name:          extractFolderName(f.OriginalFolderPath),
			OriginalPath:  f.OriginalFolderPath,
			SoftDeletedAt: f.SoftDeletedAt,
			ExpiresIn:     expiresIn(f.SoftDeletedAt, retentionDays),
		})
	}

	type FileInfo struct {
		models.File
		ExpiresIn string
	}
	fileInfos := make([]FileInfo, 0, len(files))
	for _, f := range files {
		fileInfos = append(fileInfos, FileInfo{File: f, ExpiresIn: expiresIn(f.SoftDeletedAt, retentionDays)})
	}

	if err := render(w, "deleted.html", map[string]any{
		"Title":            "Deleted Items",
		"User":             user,
		"Files":            fileInfos,
		"Folders":          folderInfos,
		"Flash":            flash.Get(w, r),
		"Page":             page,
		"TotalPages":       totalPages,
		"TotalFiles":       len(allFiles),
		"TotalFolders":     len(folders),
		"TotalDeletedSize": totalDeletedSize,
		"RetentionDays":    retentionDays,
		"FullWidth":        true,
	}); err != nil {
		logger.Error("render error", "error", err)
	}
}

const pageSize = 15

// pageParam returns the "page" query parameter, starting at 1.
func pageParam(r *http.Request) int {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		return 1
	}
	return page
}

// paginate returns one page of items and the total number of pages.
func paginate[T any](items []T, page int) ([]T, int) {
	totalPages := max((len(items)+pageSize-1)/pageSize, 1)
	if page > totalPages {
		return nil, totalPages
	}
	start := (page - 1) * pageSize
	return items[start:min(start+pageSize, len(items))], totalPages
}

// extractFolderName gets the last component of a folder path
func extractFolderName(path string) string {
	path = strings.TrimSuffix(path, "/")
	if path == "" || path == "/" {
		return "/"
	}
	parts := strings.Split(path, "/")
	return parts[len(parts)-1]
}

// RestoreFile restores a file from deleted items
func (h *DeletedHandler) RestoreFile(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}
	if file, err := h.trash.RestoreFile(user.ID, id); err != nil {
		flashError(w, err, "Failed to restore file")
	} else {
		flash.Success(w, fmt.Sprintf("File \"%s\" restored to %s", file.Filename, file.LogicalPath))
	}
	http.Redirect(w, r, "/deleted", http.StatusSeeOther)
}

// RestoreFolder restores a folder from deleted items
func (h *DeletedHandler) RestoreFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "Folder")
	if !ok {
		return
	}
	if folder, err := h.trash.RestoreFolder(user.ID, id); err != nil {
		flashError(w, err, "Failed to restore folder")
	} else {
		flash.Success(w, fmt.Sprintf("Folder \"%s\" restored", extractFolderName(folder)))
	}
	http.Redirect(w, r, "/deleted", http.StatusSeeOther)
}

// PermanentlyDeleteFile permanently deletes a file from deleted items
func (h *DeletedHandler) PermanentlyDeleteFile(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "File")
	if !ok {
		return
	}
	if file, err := h.trash.RemoveFile(r.Context(), user.ID, id); err != nil {
		flashError(w, err, "Failed to permanently delete file")
	} else {
		flash.Success(w, fmt.Sprintf("File \"%s\" permanently deleted", file.Filename))
	}
	http.Redirect(w, r, "/deleted", http.StatusSeeOther)
}

// PermanentlyDeleteFolder permanently deletes a folder and all its contents from deleted items
func (h *DeletedHandler) PermanentlyDeleteFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	id, ok := idParam(w, r, "Folder")
	if !ok {
		return
	}
	if folder, err := h.trash.RemoveFolder(r.Context(), user.ID, id); err != nil {
		flashError(w, err, "Failed to permanently delete folder")
	} else if name := extractFolderName(folder.OriginalFolderPath); name == "/" {
		flash.Success(w, "Folder permanently deleted")
	} else {
		flash.Success(w, fmt.Sprintf("Folder \"%s\" permanently deleted", name))
	}
	http.Redirect(w, r, "/deleted", http.StatusSeeOther)
}

// EmptyDeleted permanently deletes all items in the user's deleted items
func (h *DeletedHandler) EmptyDeleted(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	removed, err := h.trash.Empty(r.Context(), user.ID)
	finishEmpty(w, r, removed, err, "/deleted")
}

// AdminEmptyAllDeleted permanently deletes all items in all users' deleted items (admin only)
func (h *DeletedHandler) AdminEmptyAllDeleted(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	if !user.IsAdmin {
		http.Error(w, "Unauthorized", http.StatusForbidden)
		return
	}
	removed, err := h.trash.EmptyAll(r.Context())
	finishEmpty(w, r, removed, err, "/admin")
}

func finishEmpty(w http.ResponseWriter, r *http.Request, removed int, err error, redirect string) {
	if err != nil {
		flashError(w, err, "Failed to empty deleted items")
	} else {
		flash.Success(w, fmt.Sprintf("All deleted items permanently removed: %d files", removed))
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}
