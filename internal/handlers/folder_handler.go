package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/agjmills/trove/internal/flash"
	"github.com/agjmills/trove/internal/services"
)

func (h *FileHandler) CreateFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	currentFolder := services.SanitizeFolderPath(r.FormValue("current_folder"))

	folder, err := h.folders.Create(user.ID, currentFolder, r.FormValue("folder_name"))
	if services.KindOf(err) == services.KindInvalid {
		writeError(w, err, "")
		return
	}
	if err != nil {
		flashError(w, err, "Failed to create folder. Please try again.")
		http.Redirect(w, r, folderRedirectURL(currentFolder), http.StatusSeeOther)
		return
	}
	flash.Success(w, "Folder created successfully.")
	http.Redirect(w, r, folderRedirectURL(folder), http.StatusSeeOther)
}

func (h *FileHandler) DeleteFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	name := chi.URLParam(r, "name")
	if name == "" {
		http.Error(w, "Folder name is required", http.StatusBadRequest)
		return
	}
	currentFolder := services.SanitizeFolderPath(r.FormValue("current_folder"))

	if err := h.folders.Trash(user.ID, services.JoinFolder(currentFolder, name)); err != nil {
		flashError(w, err, "Failed to delete folder. Please try again.")
	} else {
		flash.Success(w, "Folder deleted.")
	}
	http.Redirect(w, r, folderRedirectURL(currentFolder), http.StatusSeeOther)
}

// RenameFolder renames a folder, preventing name collisions within the same parent folder.
func (h *FileHandler) RenameFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	currentFolder := services.SanitizeFolderPath(r.FormValue("current_folder"))
	newName := strings.TrimSpace(r.FormValue("new_name"))

	err := h.folders.Rename(user.ID, currentFolder, r.FormValue("old_name"), newName)
	switch {
	case errors.Is(err, services.ErrUnchanged):
		flash.Success(w, "Folder name unchanged")
	case err != nil:
		flashError(w, err, "Failed to rename folder")
	default:
		flash.Success(w, fmt.Sprintf("Folder renamed to %s", newName))
	}
	http.Redirect(w, r, folderRedirectURL(currentFolder), http.StatusSeeOther)
}

// MoveFolder moves a folder and all its contents to a different destination.
func (h *FileHandler) MoveFolder(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	currentFolder := services.SanitizeFolderPath(r.FormValue("current_folder"))
	destination := services.SanitizeFolderPath(r.FormValue("destination_folder"))

	redirect := currentFolder
	err := h.folders.Move(user.ID, currentFolder, r.FormValue("folder_name"), destination)
	switch {
	case errors.Is(err, services.ErrUnchanged):
		// Nothing to report
	case err != nil:
		flashError(w, err, "Failed to move folder")
	default:
		flash.Success(w, fmt.Sprintf("Folder moved to %s", destination))
		redirect = destination
	}
	http.Redirect(w, r, folderRedirectURL(redirect), http.StatusSeeOther)
}
