package services

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/metrics"
	"github.com/agjmills/trove/internal/transcode"
)

// The functions in this file are the rules for adding a file, shared by every
// way of uploading one.

// addFile creates the record of a new file, under a name that is unique in its
// folder, and reserves quota for it. It locks the user until tx ends, so
// concurrent uploads cannot exceed the quota together or pick the same name.
func addFile(tx *gorm.DB, file *models.File) error {
	if err := reserveQuota(tx, file.UserID, file.FileSize); err != nil {
		return err
	}
	name, err := getUniqueFilename(tx, file.UserID, file.LogicalPath, file.OriginalFilename)
	if err != nil {
		return err
	}
	file.Filename = name
	return tx.Create(file).Error
}

// addDuplicate adds a file that shares the stored object of an existing file
// with the same content. It returns false if there is no such file.
func addDuplicate(tx *gorm.DB, cfg *config.Config, file *models.File) (bool, error) {
	if err := lockUser(tx, file.UserID); err != nil {
		return false, err
	}
	existing, err := findDuplicate(tx, cfg, file.UserID, file.Hash, 0)
	if err != nil || existing == nil {
		return false, err
	}

	file.StoragePath = existing.StoragePath
	file.UploadStatus = "completed"
	file.TempPath = ""
	if existing.VideoVariantPath != "" && existing.TranscodeStatus == transcode.StatusCompleted {
		file.VideoVariantPath = existing.VideoVariantPath
		file.VideoVariantSize = existing.VideoVariantSize
		file.VideoVariantMime = existing.VideoVariantMime
		file.TranscodeStatus = existing.TranscodeStatus
	}
	return true, addFile(tx, file)
}

// fileAdded does what follows once a new file's record is committed. Videos
// without a web-optimized variant are queued for transcoding.
func fileAdded(db *gorm.DB, cfg *config.Config, file *models.File) {
	metrics.RecordFileUpload(strconv.FormatUint(uint64(file.UserID), 10))

	if !cfg.TranscodeEnabled || file.VideoVariantPath != "" || !transcode.IsVideoFile(file.MimeType, file.OriginalFilename) {
		return
	}
	if err := transcode.Enqueue(db, file.ID, file.UserID); err != nil {
		logger.Error("failed to enqueue transcode job", "error", err, "file_id", file.ID)
		return
	}
	logger.Info("queued transcode job for uploaded video", "file_id", file.ID)
}

// getUniqueFilename returns originalFilename, or a numbered variation of it if the
// folder already has a file with that name. Deleted files do not count.
func getUniqueFilename(tx *gorm.DB, userID uint, folder, originalFilename string) (string, error) {
	ext := filepath.Ext(originalFilename)
	nameWithoutExt := strings.TrimSuffix(originalFilename, ext)

	name := originalFilename
	for i := 1; i <= 10000; i++ {
		taken, err := filenameTaken(tx, userID, folder, name, 0)
		if err != nil {
			return "", err
		}
		if !taken {
			return name, nil
		}
		name = fmt.Sprintf("%s (%d)%s", nameWithoutExt, i, ext)
	}

	// Fallback: use UUID suffix if too many collisions
	return fmt.Sprintf("%s (%s)%s", nameWithoutExt, uuid.New().String()[:8], ext), nil
}
