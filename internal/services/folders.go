package services

import (
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
)

// FolderService manages folders. A folder exists if it has a record or if any
// file is in it. The root folder "/" always exists.
type FolderService struct {
	db *gorm.DB
}

func NewFolderService(db *gorm.DB) *FolderService {
	return &FolderService{db: db}
}

const folderNotFound = "Folder not found"

// Exists reports whether the user has a folder. Deleted items do not count.
func (s *FolderService) Exists(userID uint, folder string) (bool, error) {
	if folder == "/" {
		return true, nil
	}
	exists, err := s.hasRecord(userID, folder)
	if err != nil || exists {
		return exists, err
	}
	var files int64
	err = s.db.Model(&models.File{}).
		Where("user_id = ? AND logical_path = ? AND trashed_at IS NULL", userID, folder).
		Count(&files).Error
	return files > 0, err
}

func (s *FolderService) hasRecord(userID uint, folder string) (bool, error) {
	var folders int64
	err := s.db.Model(&models.Folder{}).
		Where("user_id = ? AND folder_path = ? AND trashed_at IS NULL", userID, folder).
		Count(&folders).Error
	return folders > 0, err
}

// Subfolders returns the names of the folders directly in parent.
func (s *FolderService) Subfolders(userID uint, parent string) ([]string, error) {
	prefix := subtreePrefix(parent)
	names := make(map[string]bool)
	for _, source := range []struct {
		model  any
		column string
	}{
		{&models.Folder{}, "folder_path"},
		{&models.File{}, "logical_path"},
	} {
		var paths []string
		cond, args := underFolder(source.column, parent)
		if err := s.db.Model(source.model).
			Where("user_id = ? AND trashed_at IS NULL", userID).
			Where(cond, args...).
			Where("SUBSTR("+source.column+", ?) NOT LIKE '%/%'", utf8.RuneCountInString(prefix)+1).
			Distinct().Pluck(source.column, &paths).Error; err != nil {
			return nil, err
		}
		for _, path := range paths {
			if name := strings.TrimPrefix(path, prefix); name != "" {
				names[name] = true
			}
		}
	}

	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sortStringsNaturally(sorted)
	return sorted, nil
}

// Paths returns the paths of all the user's folders except the root.
func (s *FolderService) Paths(userID uint) ([]string, error) {
	paths := []string{}
	err := s.db.Raw(`
		SELECT folder_path AS path FROM folders
		WHERE user_id = ? AND deleted_at IS NULL AND trashed_at IS NULL AND folder_path NOT IN ('', '/')
		UNION
		SELECT logical_path AS path FROM files
		WHERE user_id = ? AND deleted_at IS NULL AND trashed_at IS NULL AND logical_path NOT IN ('', '/')
	`, userID, userID).Scan(&paths).Error
	sort.Strings(paths)
	return paths, err
}

// Create adds a folder called name inside parent and returns its path.
func (s *FolderService) Create(userID uint, parent, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", newError(KindInvalid, "Folder name is required")
	}
	if strings.Contains(name, "/") || strings.Contains(name, "..") {
		return "", newError(KindInvalid, "Invalid folder name")
	}

	folder := JoinFolder(parent, name)
	exists, err := s.hasRecord(userID, folder)
	if err != nil {
		return "", err
	}
	if exists {
		return "", newError(KindConflict, "A folder with that name already exists.")
	}
	return folder, s.db.Create(&models.Folder{UserID: userID, FolderPath: folder}).Error
}

// Trash marks a folder and everything in it as deleted. All of it gets the same
// timestamp, which TrashService uses to restore the items together.
func (s *FolderService) Trash(userID uint, folder string) error {
	var record models.Folder
	if err := s.find(userID, folder, &record, folderNotFound+"."); err != nil {
		return err
	}

	now := time.Now()
	return s.db.Transaction(func(tx *gorm.DB) error {
		for _, target := range []struct {
			model          any
			column, backup string
		}{
			{&models.Folder{}, "folder_path", "original_folder_path"},
			{&models.File{}, "logical_path", "original_logical_path"},
		} {
			cond, args := inFolder(target.column, folder)
			if err := tx.Model(target.model).
				Where("user_id = ? AND trashed_at IS NULL", userID).
				Where(cond, args...).
				Updates(map[string]any{
					"trashed_at":  now,
					target.backup: gorm.Expr(target.column),
				}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Rename changes the name of the folder oldName inside parent. It returns
// ErrUnchanged if the names are the same.
func (s *FolderService) Rename(userID uint, parent, oldName, newName string) error {
	oldName, newName = strings.TrimSpace(oldName), strings.TrimSpace(newName)
	if oldName == "" || newName == "" {
		return newError(KindInvalid, "Folder name is required")
	}
	// Most filesystems limit names to 255 bytes
	if len(newName) > 255 {
		return newError(KindInvalid, "Folder name is too long (max 255 characters)")
	}
	if !validName(newName) {
		return newError(KindInvalid, "Invalid folder name")
	}

	src, dst := JoinFolder(parent, oldName), JoinFolder(parent, newName)
	if src == dst {
		return ErrUnchanged
	}
	taken, err := s.Exists(userID, dst)
	if err != nil {
		return err
	}
	if taken {
		return newError(KindConflict, "A folder with that name already exists")
	}
	if err := s.find(userID, src, &models.Folder{}, folderNotFound); err != nil {
		return err
	}
	return s.relocate(userID, src, dst)
}

// Move puts the folder called name from parent into destination, along with
// everything in it. It returns ErrUnchanged if it is already there.
func (s *FolderService) Move(userID uint, parent, name, destination string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return newError(KindInvalid, "Folder name is required")
	}

	src, dst := JoinFolder(parent, name), JoinFolder(destination, name)
	if src == dst {
		return ErrUnchanged
	}
	// Compare with a trailing slash, so /folder does not match /folderNew
	if strings.HasPrefix(destination+"/", src+"/") {
		return newError(KindInvalid, "Cannot move a folder into itself or its subfolder")
	}
	if err := s.find(userID, src, &models.Folder{}, "Source folder not found"); err != nil {
		return err
	}
	exists, err := s.Exists(userID, destination)
	if err != nil {
		return err
	}
	if !exists {
		return newError(KindNotFound, "Destination folder does not exist")
	}
	taken, err := s.Exists(userID, dst)
	if err != nil {
		return err
	}
	if taken {
		return newError(KindConflict, "A folder with that name already exists in the destination")
	}
	return s.relocate(userID, src, dst)
}

func (s *FolderService) find(userID uint, folder string, dest *models.Folder, notFound string) error {
	return first(s.db.Where("user_id = ? AND folder_path = ? AND trashed_at IS NULL", userID, folder), dest, notFound)
}

func (s *FolderService) relocate(userID uint, src, dst string) error {
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		return moveFolderTree(tx, userID, src, dst)
	}); err != nil {
		return err
	}
	logger.Info("folder moved", "user_id", userID, "source", src, "destination", dst)
	return nil
}
