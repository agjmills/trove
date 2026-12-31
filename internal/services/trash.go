package services

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/metrics"
	"github.com/agjmills/trove/internal/storage"
)

// TrashService restores deleted files and folders, or removes them for good.
type TrashService struct {
	db      *gorm.DB
	cfg     *config.Config
	storage storage.StorageBackend
	folders *FolderService

	stopOnce sync.Once
	stop     chan struct{}
	worker   sync.WaitGroup
}

func NewTrashService(db *gorm.DB, cfg *config.Config, backend storage.StorageBackend) *TrashService {
	return &TrashService{
		db:      db,
		cfg:     cfg,
		storage: backend,
		folders: NewFolderService(db),
		stop:    make(chan struct{}),
	}
}

// StartCleanup removes expired items periodically until Shutdown is called.
func (s *TrashService) StartCleanup() {
	s.worker.Go(func() {
		// Skip immediate cleanup in test environment to avoid race conditions
		if s.cfg.Env != "test" {
			s.RemoveExpired(context.Background())
		}
		ticker := time.NewTicker(max(time.Duration(s.cfg.DeletedCleanupIntervalMin)*time.Minute, time.Minute))
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				s.RemoveExpired(context.Background())
			}
		}
	})
}

// Shutdown stops the periodic cleanup.
func (s *TrashService) Shutdown() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.worker.Wait()
}

// RetentionDays returns how long the user's deleted items are kept. Zero or
// less means forever.
func (s *TrashService) RetentionDays(user *models.User) int {
	if user.DeletedRetentionDays != nil {
		return *user.DeletedRetentionDays
	}
	return s.cfg.DeletedRetentionDays
}

// List returns the user's deleted files and folders.
func (s *TrashService) List(userID uint) ([]models.File, []models.Folder, error) {
	var files []models.File
	if err := s.db.Where("user_id = ? AND trashed_at IS NOT NULL", userID).Find(&files).Error; err != nil {
		return nil, nil, err
	}
	var folders []models.Folder
	if err := s.db.Where("user_id = ? AND trashed_at IS NOT NULL", userID).Find(&folders).Error; err != nil {
		return nil, nil, err
	}
	sortFilesByFilenameNaturally(files)
	sortFoldersByPathNaturally(folders)
	return files, folders, nil
}

func (s *TrashService) findFile(userID, fileID uint) (*models.File, error) {
	var file models.File
	err := first(s.db.Where("id = ? AND user_id = ? AND trashed_at IS NOT NULL", fileID, userID), &file, "File not found in deleted items")
	return &file, err
}

func (s *TrashService) findFolder(userID, folderID uint) (*models.Folder, error) {
	var folder models.Folder
	err := first(s.db.Where("id = ? AND user_id = ? AND trashed_at IS NOT NULL", folderID, userID), &folder, "Folder not found in deleted items")
	return &folder, err
}

// RestoreFile puts a file back where it was, or in the root folder if its own
// folder is gone.
func (s *TrashService) RestoreFile(userID, fileID uint) (*models.File, error) {
	file, err := s.findFile(userID, fileID)
	if err != nil {
		return nil, err
	}

	folder := file.OriginalLogicalPath
	if folder == "" {
		folder = "/"
	}
	exists, err := s.folders.Exists(userID, folder)
	if err != nil {
		return nil, err
	}
	if !exists {
		folder = "/"
	}
	taken, err := filenameTaken(s.db, userID, folder, file.Filename, file.ID)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, newError(KindConflict, "A file with the same name already exists in the destination folder")
	}

	if err := s.db.Model(&models.File{}).Where("id = ?", file.ID).Updates(map[string]any{
		"logical_path":          folder,
		"trashed_at":            nil,
		"original_logical_path": "",
	}).Error; err != nil {
		return nil, err
	}
	file.LogicalPath, file.SoftDeletedAt, file.OriginalLogicalPath = folder, nil, ""
	return file, nil
}

// sameDeletion matches a user's items that were deleted together with a folder,
// given the user and folder IDs. FolderService.Trash stamps them with the same
// time.
const sameDeletion = "user_id = ? AND trashed_at = (SELECT trashed_at FROM folders WHERE id = ?)"

// RestoreFolder puts a folder and everything deleted with it back where it was.
// It returns the folder's path.
func (s *TrashService) RestoreFolder(userID, folderID uint) (string, error) {
	folder, err := s.findFolder(userID, folderID)
	if err != nil {
		return "", err
	}
	trashPath, originalPath := folder.FolderPath, folder.OriginalFolderPath
	if originalPath == "" {
		return "", newError(KindInvalid, "Cannot restore folder: original path unknown")
	}
	taken, err := s.folders.hasRecord(userID, originalPath)
	if err != nil {
		return "", err
	}
	if taken {
		return "", newError(KindConflict, "A folder with the same name already exists at the original location")
	}

	err = s.db.Transaction(func(tx *gorm.DB) error {
		fileCond, fileArgs := inFolder("logical_path", trashPath)
		if err := tx.Model(&models.File{}).
			Where(sameDeletion, userID, folder.ID).
			Where(fileCond, fileArgs...).
			Updates(map[string]any{
				"trashed_at":            nil,
				"original_logical_path": "",
			}).Error; err != nil {
			return err
		}

		folderCond, folderArgs := underFolder("folder_path", trashPath)
		if err := tx.Model(&models.Folder{}).
			Where(sameDeletion, userID, folder.ID).
			Where(folderCond, folderArgs...).
			Updates(map[string]any{
				"trashed_at":           nil,
				"original_folder_path": "",
			}).Error; err != nil {
			return err
		}

		// Last, because the conditions above read its timestamp.
		if err := tx.Model(folder).Updates(map[string]any{
			"folder_path":          originalPath,
			"trashed_at":           nil,
			"original_folder_path": "",
		}).Error; err != nil {
			return err
		}

		// Deleted items keep their path, so this only applies to folders
		// deleted by versions that renamed them on deletion.
		if trashPath != originalPath {
			return moveFolderTree(tx, userID, trashPath, originalPath)
		}
		return nil
	})
	return originalPath, err
}

// RemoveFile removes a deleted file for good.
func (s *TrashService) RemoveFile(ctx context.Context, userID, fileID uint) (*models.File, error) {
	file, err := s.findFile(userID, fileID)
	if err != nil {
		return nil, err
	}
	return file, s.remove(ctx, file)
}

// RemoveFolder removes a deleted folder and everything deleted with it for good.
//
// Another deleted folder can have the same path, and keeps its own contents.
func (s *TrashService) RemoveFolder(ctx context.Context, userID, folderID uint) (*models.Folder, error) {
	folder, err := s.findFolder(userID, folderID)
	if err != nil {
		return nil, err
	}

	var files []models.File
	fileCond, fileArgs := inFolder("logical_path", folder.FolderPath)
	if err := s.db.Where(sameDeletion, userID, folder.ID).Where(fileCond, fileArgs...).Find(&files).Error; err != nil {
		return nil, err
	}
	s.removeAll(ctx, files)

	folderCond, folderArgs := underFolder("folder_path", folder.FolderPath)
	if err := s.db.Unscoped().Where(sameDeletion, userID, folder.ID).Where(folderCond, folderArgs...).
		Delete(&models.Folder{}).Error; err != nil {
		return nil, err
	}
	return folder, s.db.Unscoped().Delete(folder).Error
}

// Empty removes all the user's deleted items for good. It returns the number of
// files removed.
func (s *TrashService) Empty(ctx context.Context, userID uint) (int, error) {
	return s.empty(ctx, "user_id = ? AND trashed_at IS NOT NULL", userID)
}

// EmptyAll removes the deleted items of all users for good. It returns the
// number of files removed.
func (s *TrashService) EmptyAll(ctx context.Context) (int, error) {
	return s.empty(ctx, "trashed_at IS NOT NULL")
}

func (s *TrashService) empty(ctx context.Context, cond string, args ...any) (int, error) {
	var files []models.File
	if err := s.db.Where(cond, args...).Find(&files).Error; err != nil {
		return 0, err
	}
	removed, _ := s.removeAll(ctx, files)
	if err := s.db.Unscoped().Where(cond, args...).Delete(&models.Folder{}).Error; err != nil {
		logger.Error("failed to delete folders", "error", err)
	}
	return removed, nil
}

// RemoveExpired removes items that were deleted longer ago than their owner's
// retention period.
func (s *TrashService) RemoveExpired(ctx context.Context) {
	logger.Debug("Running deleted items cleanup")
	var totalFiles int
	var totalFolders, totalBytes int64

	var batch []models.User
	err := s.db.FindInBatches(&batch, 100, func(*gorm.DB, int) error {
		for _, user := range batch {
			days := s.RetentionDays(&user)
			if days <= 0 {
				continue
			}
			expired := s.db.Where("user_id = ? AND trashed_at < ?", user.ID, time.Now().Add(-time.Duration(days)*24*time.Hour)).
				Session(&gorm.Session{}) // Reusable for several statements

			var files []models.File
			if err := expired.Find(&files).Error; err != nil {
				logger.Error("Deleted items cleanup: failed to find expired files", "user_id", user.ID, "error", err)
				continue
			}
			removed, bytes := s.removeAll(ctx, files)
			totalFiles += removed
			totalBytes += bytes

			result := expired.Delete(&models.Folder{})
			if result.Error != nil {
				logger.Error("Deleted items cleanup: failed to delete folders", "user_id", user.ID, "error", result.Error)
			}
			totalFolders += result.RowsAffected
		}
		return nil
	}).Error
	if err != nil {
		logger.Error("Deleted items cleanup: failed to fetch users", "error", err)
	}
	if totalFiles > 0 || totalFolders > 0 {
		logger.Info("Deleted items cleanup complete", "files", totalFiles, "bytes", totalBytes, "folders", totalFolders)
	}
}

// removeAll removes files for good, logging any failures. It returns how many
// were removed and their total size.
func (s *TrashService) removeAll(ctx context.Context, files []models.File) (removed int, bytes int64) {
	for _, file := range files {
		if err := s.remove(ctx, &file); err != nil {
			logger.Error("failed to delete file", "file_id", file.ID, "error", err)
			continue
		}
		removed++
		bytes += file.FileSize
	}
	return removed, bytes
}

// remove deletes a file from the database and storage and frees
// its quota. Stored objects are kept while other files still reference them.
func (s *TrashService) remove(ctx context.Context, file *models.File) error {
	userID := file.UserID
	var unreferenced []string
	deleted := false

	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockUser(tx, userID); err != nil {
			return err
		}

		// Reload: the transcoder may have added a variant in the meantime.
		var current []models.File
		if err := tx.Where("id = ?", file.ID).Limit(1).Find(&current).Error; err != nil {
			return err
		}
		if len(current) == 0 {
			return nil // Already deleted by a concurrent request.
		}
		storagePath, variantPath := current[0].StoragePath, current[0].VideoVariantPath

		if err := tx.Unscoped().Delete(&current[0]).Error; err != nil {
			return err
		}
		deleted = true
		freed := current[0].FileSize

		var refs int64
		if err := tx.Model(&models.File{}).Where("user_id = ? AND storage_path = ?", userID, storagePath).
			Count(&refs).Error; err != nil {
			return err
		}
		if refs == 0 {
			unreferenced = append(unreferenced, storagePath)
		}

		// The variant can be the original itself, which is handled above.
		if variantPath != "" && variantPath != storagePath {
			if err := tx.Model(&models.File{}).Where("video_variant_path = ?", variantPath).
				Count(&refs).Error; err != nil {
				return err
			}
			if refs == 0 {
				unreferenced = append(unreferenced, variantPath)
				freed += current[0].VideoVariantSize
			}
		}

		return releaseQuota(tx, userID, freed)
	})
	if err != nil {
		return fmt.Errorf("failed to delete file record: %w", err)
	}

	for _, path := range unreferenced {
		if err := s.storage.Delete(ctx, path); err != nil {
			logger.Warn("Failed to delete file from storage", "path", path, "error", err)
		}
	}
	if deleted {
		metrics.RecordFileDelete(strconv.FormatUint(uint64(userID), 10))
	}
	return nil
}
