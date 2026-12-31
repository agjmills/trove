package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/storage"
)

// Reasons for a failed upload that are safe to show to the user.
const (
	UploadInterruptedMessage = "The upload was interrupted by a server restart. Please upload the file again."
	UploadQueueFullMessage   = "Upload queue is full. Please try again later."
)

const (
	uploadWorkers   = 3
	uploadQueueSize = 100
)

type uploadJob struct {
	fileID   uint
	tempPath string
}

// UploadService adds files that arrive in a single request. It accepts a file as
// soon as it is on the local disk, and background workers move it to storage.
type UploadService struct {
	db      *gorm.DB
	cfg     *config.Config
	storage storage.StorageBackend

	queue   chan uploadJob
	workers sync.WaitGroup
	pending sync.WaitGroup // jobs that are queued or being processed

	queueMu     sync.RWMutex // guards queueClosed and closing queue
	queueClosed bool

	stopOnce sync.Once
	stop     chan struct{} // closed when shutting down
}

// NewUploadService also starts the background workers. Stop them with Shutdown.
func NewUploadService(db *gorm.DB, cfg *config.Config, backend storage.StorageBackend) *UploadService {
	s := &UploadService{
		db:      db,
		cfg:     cfg,
		storage: backend,
		queue:   make(chan uploadJob, uploadQueueSize),
		stop:    make(chan struct{}),
	}
	for range uploadWorkers {
		s.workers.Go(func() {
			for job := range s.queue {
				s.store(job)
				s.pending.Done()
			}
		})
	}
	return s
}

// Shutdown finishes the queued uploads and stops the background workers.
// Uploads that arrive afterwards are marked as failed.
func (s *UploadService) Shutdown() {
	s.stopOnce.Do(func() { close(s.stop) })

	s.queueMu.Lock()
	if !s.queueClosed {
		s.queueClosed = true
		close(s.queue)
	}
	s.queueMu.Unlock()

	s.workers.Wait()
}

// Wait blocks until all accepted uploads are stored.
func (s *UploadService) Wait() {
	s.pending.Wait()
}

// ReceivedFile is uploaded content in a temporary file. Call Discard when done
// with it, which does nothing if an upload has taken it over.
type ReceivedFile struct {
	path string
	hash string
	size int64
}

func (f *ReceivedFile) Discard() {
	if f != nil && f.path != "" {
		_ = os.Remove(f.path)
		f.path = ""
	}
}

// Receive copies content to a temporary file. Errors from reading content are
// returned wrapped.
func (s *UploadService) Receive(content io.Reader) (*ReceivedFile, error) {
	temp, err := os.CreateTemp(s.cfg.TempDir, "trove-upload-*")
	if err != nil {
		return nil, &Error{KindInternal, "Failed to create temp file", err}
	}
	file := &ReceivedFile{path: temp.Name()}

	hasher := sha256.New()
	file.size, err = io.Copy(io.MultiWriter(temp, hasher), content)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		file.Discard()
		return nil, fmt.Errorf("receive upload: %w", err)
	}
	file.hash = hex.EncodeToString(hasher.Sum(nil))
	return file, nil
}

// NewFile describes a file to add.
type NewFile struct {
	Folder   string
	Filename string
	MimeType string
	Tags     []string
}

// Upload adds received content as a new file. The file may get another name if
// its own is taken. deduplicated is true if the user already had this content.
func (s *UploadService) Upload(userID uint, received *ReceivedFile, details NewFile) (file *models.File, deduplicated bool, err error) {
	file = &models.File{
		UserID:           userID,
		LogicalPath:      details.Folder,
		OriginalFilename: details.Filename,
		FileSize:         received.size,
		MimeType:         details.MimeType,
		Hash:             received.hash,
		Tags:             datatypes.NewJSONType(details.Tags),
		// The worker replaces this placeholder
		StoragePath:  "pending-" + uuid.New().String() + filepath.Ext(details.Filename),
		UploadStatus: "pending",
		TempPath:     received.path,
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		if deduplicated, err = addDuplicate(tx, s.cfg, file); err != nil || deduplicated {
			return err
		}
		return addFile(tx, file)
	})
	if err != nil {
		return nil, false, err
	}
	fileAdded(s.db, s.cfg, file)

	if !deduplicated {
		received.path = "" // The worker removes it from here on
		if !s.enqueue(uploadJob{fileID: file.ID, tempPath: file.TempPath}) {
			logger.Warn("upload queue full", "file_id", file.ID)
			_ = os.Remove(file.TempPath)
			s.markFailed(file, UploadQueueFullMessage)
		}
	}
	return file, deduplicated, nil
}

// enqueue hands a file to the background workers. It returns false if the queue
// is full or shutting down.
func (s *UploadService) enqueue(job uploadJob) bool {
	s.queueMu.RLock()
	defer s.queueMu.RUnlock()
	if s.queueClosed {
		return false
	}

	s.pending.Add(1)
	select {
	case s.queue <- job:
		return true
	default:
		s.pending.Done()
		return false
	}
}

// ResumeInterrupted picks up uploads that a previous run accepted but did not
// finish storing. Call it once at startup, before accepting uploads. Files whose
// temporary copy is gone are marked as failed so the user is told.
func (s *UploadService) ResumeInterrupted() error {
	var files []models.File
	if err := s.db.Where("upload_status IN ?", []string{"pending", "uploading"}).Order("id").Find(&files).Error; err != nil {
		return err
	}

	var jobs []uploadJob
	for _, file := range files {
		if file.TempPath != "" {
			if info, err := os.Stat(file.TempPath); err == nil && info.Size() == file.FileSize {
				jobs = append(jobs, uploadJob{fileID: file.ID, tempPath: file.TempPath})
				continue
			}
			_ = os.Remove(file.TempPath)
		}
		s.markFailed(&file, UploadInterruptedMessage)
	}
	if len(jobs) == 0 {
		return nil
	}

	logger.Info("resuming interrupted uploads", "count", len(jobs))
	s.pending.Add(len(jobs))
	s.workers.Go(func() {
		for _, job := range jobs {
			select {
			case <-s.stop: // Left as is: the next start resumes them.
			default:
				s.store(job)
			}
			s.pending.Done()
		}
	})
	return nil
}

// store moves an accepted file from its temporary file to the storage backend.
func (s *UploadService) store(job uploadJob) {
	defer os.Remove(job.tempPath) //nolint:errcheck
	ctx := context.Background()

	var file models.File
	if err := s.db.First(&file, job.fileID).Error; err != nil {
		logger.Error("upload worker: failed to find file", "file_id", job.fileID, "error", err)
		return
	}
	if err := s.db.Model(&file).Update("upload_status", "uploading").Error; err != nil {
		logger.Error("upload worker: failed to update status", "file_id", file.ID, "error", err)
	}

	// The same content may have been stored while this file was in the queue
	deduplicated, err := s.reuseStored(&file)
	if err != nil {
		// Not fatal: store the file as a separate copy instead.
		logger.Error("upload worker: deduplication failed", "file_id", file.ID, "error", err)
	} else if deduplicated {
		return
	}

	temp, err := os.Open(job.tempPath)
	if err != nil {
		logger.Error("upload worker: failed to open temp file", "file_id", file.ID, "error", err)
		s.markFailed(&file, "Failed to process uploaded file")
		return
	}
	defer temp.Close() //nolint:errcheck

	result, err := s.storage.Save(ctx, temp, storage.SaveOptions{
		OriginalFilename: file.OriginalFilename,
		ContentType:      file.MimeType,
	})
	if err != nil {
		logger.Error("upload worker: failed to store file", "file_id", file.ID, "error", err)
		s.markFailed(&file, "Storage upload failed")
		return
	}

	if err := s.markStored(s.db, &file, result.Path); err != nil {
		logger.Error("upload worker: failed to update file record", "file_id", file.ID, "error", err)
		if err := s.storage.Delete(ctx, result.Path); err != nil {
			logger.Error("upload worker: failed to delete orphaned file", "path", result.Path, "error", err)
		}
		return
	}
	logger.Info("upload worker: stored file", "file_id", file.ID, "path", result.Path)
}

func (s *UploadService) reuseStored(file *models.File) (reused bool, err error) {
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockUser(tx, file.UserID); err != nil {
			return err
		}
		existing, err := findDuplicate(tx, s.cfg, file.UserID, file.Hash, file.ID)
		if err != nil || existing == nil {
			return err
		}
		reused = true
		return s.markStored(tx, file, existing.StoragePath)
	})
	return reused, err
}

func (s *UploadService) markStored(tx *gorm.DB, file *models.File, path string) error {
	return tx.Model(file).Updates(map[string]any{
		"storage_path":  path,
		"upload_status": "completed",
		"temp_path":     "",
	}).Error
}

// markFailed keeps the record of a failed upload, so that the user is told and
// can dismiss it.
func (s *UploadService) markFailed(file *models.File, message string) {
	if err := s.db.Model(file).Updates(map[string]any{
		"upload_status": "failed",
		"error_message": message,
		"temp_path":     "",
	}).Error; err != nil {
		logger.Error("failed to mark upload as failed", "file_id", file.ID, "error", err)
		return
	}
	logger.Warn("upload failed", "file_id", file.ID, "reason", message)
}
