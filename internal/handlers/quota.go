package handlers

import (
	"errors"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
)

var errQuotaExceeded = errors.New("storage quota exceeded")

// Storage accounting: every file counts its full size towards the quota, even
// when deduplicated. A video variant counts once, however many files share it.

// reserveQuota adds size to the user's usage, or returns errQuotaExceeded if it
// does not fit. It locks the user row until tx ends, which also serialises
// deduplication lookups with permanent deletions (see lockUser).
func reserveQuota(tx *gorm.DB, userID uint, size int64) error {
	result := tx.Model(&models.User{}).
		Where("id = ? AND storage_used + ? <= storage_quota", userID, size).
		UpdateColumn("storage_used", gorm.Expr("storage_used + ?", size))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errQuotaExceeded
	}
	return nil
}

// releaseQuota subtracts size from the user's usage, stopping at zero.
func releaseQuota(tx *gorm.DB, userID uint, size int64) error {
	return tx.Model(&models.User{}).Where("id = ?", userID).
		UpdateColumn("storage_used", gorm.Expr("CASE WHEN storage_used >= ? THEN storage_used - ? ELSE 0 END", size, size)).Error
}

// lockUser locks the user row until tx ends. Creating and removing references
// to a stored object both take this lock, so an object cannot be deleted while
// a new file is being pointed at it.
func lockUser(tx *gorm.DB, userID uint) error {
	return tx.Model(&models.User{}).Where("id = ?", userID).
		UpdateColumn("storage_used", gorm.Expr("storage_used")).Error
}

// findDuplicate returns a stored file of the same user with the same content,
// or nil if there is none or deduplication is disabled. The caller must hold
// the user lock for the result to stay valid.
func findDuplicate(tx *gorm.DB, cfg *config.Config, userID uint, hash string, excludeID uint) (*models.File, error) {
	if !cfg.EnableFileDeduplication {
		return nil, nil
	}
	var matches []models.File
	if err := tx.Where("user_id = ? AND hash = ? AND upload_status = ? AND id <> ?", userID, hash, "completed", excludeID).
		Order("id").Limit(1).Find(&matches).Error; err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	return &matches[0], nil
}

// RecalculateStorageUsage recomputes every user's usage from their files. It
// repairs totals that drifted, such as from deduplicated files that earlier
// versions did not subtract on deletion.
func RecalculateStorageUsage(db *gorm.DB) error {
	return db.Exec(`
		UPDATE users SET storage_used =
			COALESCE((
				SELECT SUM(file_size) FROM files
				WHERE files.user_id = users.id AND files.deleted_at IS NULL
			), 0) +
			COALESCE((
				SELECT SUM(variants.video_variant_size) FROM (
					SELECT DISTINCT user_id, video_variant_path, video_variant_size FROM files
					WHERE deleted_at IS NULL AND video_variant_path <> '' AND video_variant_path <> storage_path
				) AS variants
				WHERE variants.user_id = users.id
			), 0)
	`).Error
}
