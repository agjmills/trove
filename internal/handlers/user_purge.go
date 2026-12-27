package handlers

import (
	"context"
	"os"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/storage"
)

// purgeUser removes a user and everything they own from the database. It returns
// the storage objects that are no longer referenced, for the caller to delete.
//
// The rows are removed for good rather than soft-deleted, because the unique
// indexes on username and email would otherwise block reusing them.
func purgeUser(db *gorm.DB, userID uint) ([]string, error) {
	var files []models.File
	var sessions []models.UploadSession

	err := db.Transaction(func(tx *gorm.DB) error {
		tx = tx.Unscoped().Session(&gorm.Session{}) // Reusable for several statements
		if err := tx.Where("user_id = ?", userID).Find(&files).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", userID).Find(&sessions).Error; err != nil {
			return err
		}
		for _, model := range []any{
			&models.TranscodeJob{},
			&models.ShareLink{},
			&models.FolderShareLink{},
			&models.UploadSession{},
			&models.File{},
			&models.Folder{},
		} {
			if err := tx.Where("user_id = ?", userID).Delete(model).Error; err != nil {
				return err
			}
		}
		return tx.Where("id = ?", userID).Delete(&models.User{}).Error
	})
	if err != nil {
		return nil, err
	}

	for _, session := range sessions {
		if session.TempDir != "" {
			_ = os.RemoveAll(session.TempDir)
		}
	}

	seen := make(map[string]bool)
	var paths []string
	for _, file := range files {
		if file.TempPath != "" {
			_ = os.Remove(file.TempPath)
		}
		for _, path := range []string{file.StoragePath, file.VideoVariantPath} {
			if path != "" && !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	return paths, nil
}

// deleteObjects removes objects from storage, logging any failures.
func deleteObjects(ctx context.Context, backend storage.StorageBackend, paths []string) {
	failed := 0
	for _, path := range paths {
		if err := backend.Delete(ctx, path); err != nil {
			logger.Error("Failed to delete file from storage", "path", path, "error", err)
			failed++
		}
	}
	logger.Info("Storage deletion complete", "deleted", len(paths)-failed, "failed", failed)
}

// PurgeDeletedUsers finishes removing users that earlier versions only marked
// as deleted, freeing their usernames and any leftover video variants.
func PurgeDeletedUsers(ctx context.Context, db *gorm.DB, backend storage.StorageBackend) error {
	var users []models.User
	if err := db.Unscoped().Where("deleted_at IS NOT NULL").Find(&users).Error; err != nil {
		return err
	}
	for _, user := range users {
		paths, err := purgeUser(db, user.ID)
		if err != nil {
			return err
		}
		logger.Info("Purged previously deleted user", "user_id", user.ID)
		deleteObjects(ctx, backend, paths)
	}
	return nil
}
