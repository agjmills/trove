package services

import (
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
)

// FileService manages files that have been uploaded. See UploadService and
// ChunkedUploadService for adding them, and TrashService for deleted ones.
type FileService struct {
	db      *gorm.DB
	folders *FolderService
}

func NewFileService(db *gorm.DB) *FileService {
	return &FileService{db: db, folders: NewFolderService(db)}
}

const fileNotFound = "File not found"

// Get returns one of the user's files, including deleted ones.
func (s *FileService) Get(userID, fileID uint) (*models.File, error) {
	var file models.File
	if err := first(s.db.Where("id = ? AND user_id = ?", fileID, userID), &file, fileNotFound); err != nil {
		return nil, err
	}
	return &file, nil
}

// List returns the files directly in a folder, except failed uploads. sortBy is
// "file_size", "created_at" or, for anything else, the filename.
func (s *FileService) List(userID uint, folder, sortBy string, descending bool) ([]models.File, error) {
	query := s.db.Where("user_id = ? AND logical_path = ? AND upload_status != ? AND trashed_at IS NULL",
		userID, folder, "failed")

	byColumn := sortBy == "file_size" || sortBy == "created_at"
	if byColumn {
		order := sortBy + " ASC"
		if descending {
			order = sortBy + " DESC"
		}
		query = query.Order(order)
	}

	var files []models.File
	if err := query.Find(&files).Error; err != nil {
		return nil, err
	}
	if !byColumn {
		if descending {
			sort.SliceStable(files, func(i, j int) bool {
				return naturalLessInsensitive(files[j].Filename, files[i].Filename)
			})
		} else {
			sortFilesByFilenameNaturally(files)
		}
	}
	return files, nil
}

// Search finds files by a part of their name, folder path or tags.
func (s *FileService) Search(userID uint, term string) ([]models.File, error) {
	pattern := "%" + escapeSQLLike(strings.ToLower(term)) + "%"
	var files []models.File
	err := s.db.Where(
		`user_id = ? AND trashed_at IS NULL AND upload_status = 'completed'
			AND (LOWER(filename) LIKE ? ESCAPE '\' OR LOWER(original_filename) LIKE ? ESCAPE '\'
			     OR LOWER(logical_path) LIKE ? ESCAPE '\' OR LOWER(CAST(tags AS TEXT)) LIKE ? ESCAPE '\')`,
		userID, pattern, pattern, pattern, pattern,
	).Find(&files).Error
	sortFilesByPathAndFilenameNaturally(files)
	return files, err
}

// FailedUploads returns the uploads that failed and were not dismissed yet.
func (s *FileService) FailedUploads(userID uint) ([]models.File, error) {
	var files []models.File
	err := s.db.Where("user_id = ? AND upload_status = ? AND trashed_at IS NULL", userID, "failed").Find(&files).Error
	return files, err
}

// Unfinished returns the files whose upload or transcoding is in progress or failed.
func (s *FileService) Unfinished(userID uint) ([]models.File, error) {
	var files []models.File
	err := s.db.Where("user_id = ? AND (upload_status IN ? OR transcode_status IN ?)",
		userID, []string{"pending", "uploading", "failed"}, []string{"pending", "processing", "failed"}).
		Find(&files).Error
	return files, err
}

// CompletedSince returns the files that changed after the given time and whose
// upload or transcoding is complete.
func (s *FileService) CompletedSince(userID uint, since time.Time) ([]models.File, error) {
	var files []models.File
	err := s.db.Where("user_id = ? AND (upload_status = ? OR transcode_status = ?) AND updated_at > ?",
		userID, "completed", "completed", since).
		Find(&files).Error
	return files, err
}

// Rename changes a file's name. It returns ErrUnchanged if the file already has
// that name. The file is also returned with an error if it was found.
func (s *FileService) Rename(userID, fileID uint, name string) (*models.File, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, newError(KindInvalid, "New name is required")
	}
	// Most filesystems limit names to 255 bytes
	if len(name) > 255 {
		return nil, newError(KindInvalid, "File name is too long (max 255 characters)")
	}
	if !validName(name) {
		return nil, newError(KindInvalid, "Invalid file name")
	}

	file, err := s.Get(userID, fileID)
	if err != nil {
		return nil, err
	}
	if file.Filename == name {
		return file, ErrUnchanged
	}
	taken, err := filenameTaken(s.db, userID, file.LogicalPath, name, file.ID)
	if err != nil {
		return file, err
	}
	if taken {
		return file, newError(KindConflict, "A file with that name already exists in this folder")
	}

	if err := s.db.Model(&models.File{}).Where("id = ?", file.ID).Update("filename", name).Error; err != nil {
		return file, err
	}
	file.Filename = name
	return file, nil
}

// Move puts a file in another folder. It returns ErrUnchanged if the file is
// already there. The file is also returned with an error if it was found.
func (s *FileService) Move(userID, fileID uint, folder string) (*models.File, error) {
	folder = SanitizeFolderPath(folder)
	file, err := s.Get(userID, fileID)
	if err != nil {
		return nil, err
	}
	if file.LogicalPath == folder {
		return file, ErrUnchanged
	}
	exists, err := s.folders.Exists(userID, folder)
	if err != nil {
		return file, err
	}
	if !exists {
		return file, newError(KindNotFound, "Destination folder does not exist")
	}
	taken, err := filenameTaken(s.db, userID, folder, file.Filename, file.ID)
	if err != nil {
		return file, err
	}
	if taken {
		return file, newError(KindConflict, "A file with the same name already exists in the destination folder")
	}

	if err := s.db.Model(&models.File{}).Where("id = ?", file.ID).Update("logical_path", folder).Error; err != nil {
		return file, err
	}
	file.LogicalPath = folder
	return file, nil
}

// Trash marks a file as deleted. It stays restorable until it is removed by
// TrashService.
func (s *FileService) Trash(userID, fileID uint) (*models.File, error) {
	var file models.File
	if err := first(s.db.Where("id = ? AND user_id = ? AND trashed_at IS NULL", fileID, userID), &file, fileNotFound); err != nil {
		return nil, err
	}
	if err := s.db.Model(&file).Updates(map[string]any{
		"trashed_at":            time.Now(),
		"original_logical_path": file.LogicalPath,
	}).Error; err != nil {
		return nil, err
	}
	return &file, nil
}

// TrashCount returns how many deleted files and folders the user has.
func (s *FileService) TrashCount(userID uint) (int64, error) {
	var count int64
	err := s.db.Raw(`
		SELECT
			(SELECT COUNT(*) FROM files WHERE user_id = ? AND trashed_at IS NOT NULL AND deleted_at IS NULL) +
			(SELECT COUNT(*) FROM folders WHERE user_id = ? AND trashed_at IS NOT NULL AND deleted_at IS NULL) AS total
	`, userID, userID).Scan(&count).Error
	return count, err
}

// DismissFailedUpload removes the record of a failed upload and frees its quota.
func (s *FileService) DismissFailedUpload(userID, fileID uint) error {
	file, err := s.Get(userID, fileID)
	if err != nil {
		return err
	}
	if file.UploadStatus != "failed" {
		return newError(KindInvalid, "Can only dismiss failed uploads")
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Where("id = ? AND upload_status = ?", file.ID, "failed").Delete(&models.File{})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error // Already dismissed by a concurrent request
		}
		return releaseQuota(tx, userID, file.FileSize)
	})
}

// validName reports whether a file or folder can be renamed to name.
func validName(name string) bool {
	return !strings.ContainsAny(name, `/\`) && !strings.Contains(name, "..")
}

// filenameTaken reports whether a folder has a file with the given name, other
// than the one with excludeID. Deleted files do not count.
func filenameTaken(tx *gorm.DB, userID uint, folder, name string, excludeID uint) (bool, error) {
	var count int64
	err := tx.Model(&models.File{}).
		Where("user_id = ? AND logical_path = ? AND filename = ? AND trashed_at IS NULL AND id <> ?",
			userID, folder, name, excludeID).
		Count(&count).Error
	return count > 0, err
}
