package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/services"
)

type PageHandler struct {
	cfg     *config.Config
	files   *services.FileService
	folders *services.FolderService
}

// NewPageHandler returns a PageHandler initialized with the given GORM database handle and application configuration.
func NewPageHandler(db *gorm.DB, cfg *config.Config) *PageHandler {
	return &PageHandler{
		cfg:     cfg,
		files:   services.NewFileService(db),
		folders: services.NewFolderService(db),
	}
}

func (h *PageHandler) ShowFiles(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)

	// Get current folder from query param, default to root
	currentFolder := services.SanitizeFolderPath(r.URL.Query().Get("folder"))
	exists, err := h.folders.Exists(user.ID, currentFolder)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	if !exists {
		http.NotFound(w, r)
		return
	}

	sortField := r.URL.Query().Get("sort")
	if sortField != "file_size" && sortField != "created_at" {
		sortField = "filename"
	}
	sortOrder := strings.ToLower(r.URL.Query().Get("order"))
	if sortOrder != "desc" {
		sortOrder = "asc"
	}

	folderNames, err := h.folders.Subfolders(user.ID, currentFolder)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	allFiles, err := h.files.List(user.ID, currentFolder, sortField, sortOrder == "desc")
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	// Shown as toast notifications
	failedUploads, err := h.files.FailedUploads(user.ID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	// For the nav badge
	deletedCount, err := h.files.TrashCount(user.ID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}

	// FolderInfo holds folder name and sanitized ID for safe HTML rendering
	type FolderInfo struct {
		Name string
		ID   string
	}
	folderInfos := make([]FolderInfo, 0, len(folderNames))
	for i, name := range folderNames {
		// Use index-based ID to guarantee uniqueness even if sanitized names collide
		folderInfos = append(folderInfos, FolderInfo{
			Name: name,
			ID:   "folder-" + strconv.Itoa(i),
		})
	}

	// Pagination applies only to files (folders are always shown)
	page := pageParam(r)
	files, totalPages := paginate(allFiles, page)

	// Build breadcrumb trail
	type Breadcrumb struct {
		Name string
		Path string
	}
	breadcrumbs := []Breadcrumb{{Name: "Home", Path: "/"}}
	if currentFolder != "/" {
		parts := strings.Split(strings.Trim(currentFolder, "/"), "/")
		currentPath := ""
		for _, part := range parts {
			currentPath += "/" + part
			breadcrumbs = append(breadcrumbs, Breadcrumb{
				Name: part,
				Path: currentPath,
			})
		}
	}

	// Calculate parent folder
	parentFolder := "/"
	if currentFolder != "/" {
		lastSlash := strings.LastIndex(currentFolder, "/")
		if lastSlash == 0 {
			parentFolder = "/"
		} else {
			parentFolder = currentFolder[:lastSlash]
		}
	}

	if err := render(w, "files.html", map[string]any{
		"Title":         "Files",
		"User":          user,
		"Files":         files,
		"Folders":       folderInfos,
		"CurrentFolder": currentFolder,
		"ParentFolder":  parentFolder,
		"Breadcrumbs":   breadcrumbs,
		"Flash":         flash.Get(w, r),
		"Page":          page,
		"TotalPages":    totalPages,
		"TotalFiles":    len(allFiles),
		"FullWidth":     true,
		"MaxUploadSize": h.cfg.MaxUploadSize,
		"FailedUploads": failedUploads,
		"DeletedCount":  deletedCount,
		"SortField":     sortField,
		"SortOrder":     sortOrder,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
