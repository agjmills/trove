package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/storage"
)

// ChunkedUploadService adds large files that arrive in chunks over several
// requests, which clients can pause and resume.
type ChunkedUploadService struct {
	db      *gorm.DB
	cfg     *config.Config
	storage storage.StorageBackend
}

func NewChunkedUploadService(db *gorm.DB, cfg *config.Config, backend storage.StorageBackend) *ChunkedUploadService {
	return &ChunkedUploadService{db: db, cfg: cfg, storage: backend}
}

// NewChunkedUpload describes a file to upload in chunks.
type NewChunkedUpload struct {
	NewFile
	TotalSize   int64
	ChunkSize   int64
	TotalChunks int
	Hash        string // expected SHA-256 hash (optional)
}

func (u *NewChunkedUpload) normalize(maxSize int64) error {
	if u.Filename == "" || u.TotalSize <= 0 || u.ChunkSize <= 0 || u.TotalChunks <= 0 {
		return newError(KindInvalid, "Invalid upload parameters")
	}
	if u.TotalSize > maxSize {
		return FileTooLarge(maxSize)
	}
	// Written to avoid overflow with a huge chunk size
	if int64(u.TotalChunks) != (u.TotalSize-1)/u.ChunkSize+1 {
		return newError(KindInvalid, "Chunk count does not match the file size")
	}
	u.Filename = filepath.Base(u.Filename)
	if len(u.Filename) > 255 {
		return newError(KindInvalid, "File name too long")
	}
	u.Folder = normalizeLogicalPath(u.Folder)
	if u.Folder == "" {
		return newError(KindInvalid, "Invalid logical path")
	}

	if len(u.Tags) > 50 {
		return newError(KindInvalid, "Too many tags (max 50)")
	}
	var tags []string
	for _, tag := range u.Tags {
		tag = strings.TrimSpace(tag)
		if len(tag) > 64 {
			return newError(KindInvalid, "Tag too long (max 64 characters)")
		}
		if tag != "" {
			tags = append(tags, tag)
		}
	}
	u.Tags = tags
	return nil
}

// FileTooLarge returns the error for files over the maximum upload size.
func FileTooLarge(maxSize int64) error {
	return newError(KindTooLarge, fmt.Sprintf("File too large (max %d MB)", maxSize/(1024*1024)))
}

// Start begins an upload. It fails early if the file does not fit in the user's
// quota, but only Complete reserves the space.
func (s *ChunkedUploadService) Start(user *models.User, upload NewChunkedUpload) (*models.UploadSession, error) {
	if err := upload.normalize(s.cfg.MaxUploadSize); err != nil {
		return nil, err
	}
	if user.StorageUsed+upload.TotalSize > user.StorageQuota {
		return nil, ErrQuotaExceeded
	}

	baseDir := s.cfg.TempDir
	if baseDir == "" {
		baseDir = os.TempDir()
	}
	id := uuid.New().String()
	session := models.UploadSession{
		ID:             id,
		UserID:         user.ID,
		Filename:       upload.Filename,
		LogicalPath:    upload.Folder,
		TotalSize:      upload.TotalSize,
		TotalChunks:    upload.TotalChunks,
		ChunkSize:      upload.ChunkSize,
		ChunksReceived: []byte("[]"),
		Status:         "active",
		Hash:           upload.Hash,
		MimeType:       upload.MimeType,
		Tags:           datatypes.NewJSONType(upload.Tags),
		TempDir:        filepath.Join(baseDir, "trove-uploads", id),
		ExpiresAt:      time.Now().Add(s.cfg.UploadSessionTimeout),
	}
	if err := os.MkdirAll(session.TempDir, 0700); err != nil {
		return nil, fmt.Errorf("create temp directory: %w", err)
	}
	if err := s.db.Create(&session).Error; err != nil {
		_ = os.RemoveAll(session.TempDir)
		return nil, fmt.Errorf("create upload session: %w", err)
	}

	logger.Info("upload session initialized",
		"upload_id", id, "user_id", user.ID, "filename", session.Filename,
		"size", session.TotalSize, "chunks", session.TotalChunks)
	return &session, nil
}

// Get returns one of the user's uploads.
func (s *ChunkedUploadService) Get(userID uint, uploadID string) (*models.UploadSession, error) {
	var session models.UploadSession
	if err := first(s.db.Where("id = ? AND user_id = ?", uploadID, userID), &session, "Upload session not found"); err != nil {
		return nil, err
	}
	return &session, nil
}

// ReceivedChunks returns the numbers of the chunks that have arrived.
func ReceivedChunks(session *models.UploadSession) []int {
	chunks := []int{}
	if err := json.Unmarshal(session.ChunksReceived, &chunks); err != nil {
		logger.Error("failed to parse chunks received", "error", err, "upload_id", session.ID)
		return []int{}
	}
	return chunks
}

// SaveChunk stores one chunk, numbered from 0. Sending a chunk again replaces
// it. It returns the updated upload.
func (s *ChunkedUploadService) SaveChunk(userID uint, uploadID string, chunk int, content io.Reader) (*models.UploadSession, error) {
	session, err := s.Get(userID, uploadID)
	if err != nil {
		return nil, err
	}
	if session.Status != "active" {
		return nil, newError(KindInvalid, "Upload session is "+session.Status)
	}
	if time.Now().After(session.ExpiresAt) {
		if err := s.db.Model(session).Update("status", "expired").Error; err != nil {
			return nil, fmt.Errorf("mark session as expired: %w", err)
		}
		return nil, newError(KindGone, "Upload session has expired")
	}
	if chunk < 0 || chunk >= session.TotalChunks {
		return nil, newError(KindInvalid, "Invalid chunk number")
	}
	if err := writeChunk(session, chunk, content); err != nil {
		return nil, err
	}

	// Lock the row, so that concurrent chunks do not overwrite each other's update
	var updated models.UploadSession
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", uploadID).First(&updated).Error; err != nil {
			return err
		}
		chunks := ReceivedChunks(&updated)
		if slices.Contains(chunks, chunk) {
			return nil
		}
		chunks = append(chunks, chunk)
		encoded, err := json.Marshal(chunks)
		if err != nil {
			return err
		}
		updated.ChunksReceived = encoded
		updated.ReceivedChunks = len(chunks)
		return tx.Model(&models.UploadSession{}).Where("id = ?", uploadID).Updates(map[string]any{
			"received_chunks": len(chunks),
			"chunks_received": encoded,
		}).Error
	})
	if err != nil {
		return nil, fmt.Errorf("update upload session: %w", err)
	}
	return &updated, nil
}

func chunkPath(session *models.UploadSession, chunk int) string {
	return filepath.Join(session.TempDir, fmt.Sprintf("chunk_%d", chunk))
}

// writeChunk saves a chunk under a temporary name first, so that a failed or
// concurrent retry never damages a chunk that was already received.
func writeChunk(session *models.UploadSession, chunk int, content io.Reader) error {
	temp, err := os.CreateTemp(session.TempDir, "incoming-*")
	if err != nil {
		return fmt.Errorf("create chunk file: %w", err)
	}
	defer os.Remove(temp.Name()) //nolint:errcheck // already renamed on success

	expected := min(session.ChunkSize, session.TotalSize-int64(chunk)*session.ChunkSize)
	written, err := io.Copy(temp, io.LimitReader(content, expected+1))
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return &Error{KindInternal, "Failed to save chunk", err}
	}
	if written > expected {
		return newError(KindTooLarge, "Chunk is larger than declared")
	}
	if written < expected {
		return newError(KindInvalid, fmt.Sprintf("Incomplete chunk: expected %d bytes, got %d", expected, written))
	}
	return os.Rename(temp.Name(), chunkPath(session, chunk))
}

// Complete assembles the chunks and adds the result as a new file. If it fails,
// the client can try again.
func (s *ChunkedUploadService) Complete(ctx context.Context, userID uint, uploadID string) (*models.File, error) {
	session, err := s.Get(userID, uploadID)
	if err != nil {
		return nil, err
	}
	if err := checkChunks(session); err != nil {
		return nil, err
	}

	// Claim the session, so that a repeated request cannot store the file twice.
	claim := s.db.Model(&models.UploadSession{}).
		Where("id = ? AND status = ? AND expires_at > ?", uploadID, "active", time.Now()).
		Update("status", "completing")
	if claim.Error != nil {
		return nil, fmt.Errorf("claim upload session: %w", claim.Error)
	}
	if claim.RowsAffected == 0 {
		return nil, newError(KindConflict, "Upload session is not active")
	}

	status := "active"
	defer func() {
		if err := s.db.Model(&models.UploadSession{}).Where("id = ? AND status = ?", uploadID, "completing").
			Update("status", status).Error; err != nil {
			logger.Error("failed to update upload session", "error", err, "upload_id", uploadID, "status", status)
		}
	}()

	file, err := s.addAssembled(ctx, session)
	if err != nil {
		return nil, err
	}
	status = "completed"
	fileAdded(s.db, s.cfg, file)
	go removeTempDir(session)

	logger.Info("upload completed", "upload_id", uploadID, "file_id", file.ID, "size", file.FileSize)
	return file, nil
}

// checkChunks verifies that the chunks 0 to N-1 have all arrived.
func checkChunks(session *models.UploadSession) error {
	if session.ReceivedChunks != session.TotalChunks {
		return newError(KindInvalid, fmt.Sprintf("Missing chunks: %d/%d received", session.ReceivedChunks, session.TotalChunks))
	}
	chunks := ReceivedChunks(session)
	slices.Sort(chunks)
	if len(chunks) != session.TotalChunks {
		return newError(KindInvalid, fmt.Sprintf("Chunk count mismatch: expected %d, got %d unique chunks", session.TotalChunks, len(chunks)))
	}
	for i, chunk := range chunks {
		if chunk != i {
			return newError(KindInvalid, fmt.Sprintf("Missing chunk %d", i))
		}
	}
	return nil
}

func (s *ChunkedUploadService) addAssembled(ctx context.Context, session *models.UploadSession) (*models.File, error) {
	assembled, hash, err := assemble(session)
	if err != nil {
		return nil, err
	}
	defer assembled.Close() //nolint:errcheck

	file := &models.File{
		UserID:           session.UserID,
		LogicalPath:      session.LogicalPath,
		OriginalFilename: session.Filename,
		FileSize:         session.TotalSize,
		MimeType:         session.MimeType,
		Hash:             hash,
		UploadStatus:     "completed",
		Tags:             session.Tags,
	}

	// Reuse the stored copy if the user already has this content
	deduplicated := false
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		deduplicated, err = addDuplicate(tx, s.cfg, file)
		return err
	})
	if err != nil {
		return nil, err
	}
	if deduplicated {
		return file, nil
	}

	saved, err := s.storage.Save(ctx, assembled, storage.SaveOptions{
		OriginalFilename: session.Filename,
		ContentType:      session.MimeType,
	})
	if err != nil {
		return nil, &Error{KindInternal, "Failed to upload file", err}
	}
	file.StoragePath = saved.Path
	if err := s.db.Transaction(func(tx *gorm.DB) error { return addFile(tx, file) }); err != nil {
		// Finish the cleanup even if the client disconnects
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.storage.Delete(cleanupCtx, saved.Path); err != nil {
			logger.Error("failed to delete orphaned file", "error", err, "path", saved.Path)
		}
		return nil, err
	}
	return file, nil
}

// assemble joins the chunks into one file, checks it, and returns it opened at
// the start along with its hash.
func assemble(session *models.UploadSession) (_ *os.File, hash string, err error) {
	out, err := os.Create(filepath.Join(session.TempDir, "complete"))
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if err != nil {
			_ = out.Close()
		}
	}()

	hasher := sha256.New()
	target := io.MultiWriter(out, hasher)
	var size int64
	for chunk := range session.TotalChunks {
		written, err := copyFile(target, chunkPath(session, chunk))
		if err != nil {
			return nil, "", fmt.Errorf("copy chunk %d: %w", chunk, err)
		}
		size += written
	}

	hash = hex.EncodeToString(hasher.Sum(nil))
	if session.Hash != "" && session.Hash != hash {
		logger.Error("hash mismatch", "expected", session.Hash, "calculated", hash, "upload_id", session.ID)
		return nil, "", newError(KindInvalid, "File integrity check failed")
	}
	if size != session.TotalSize {
		logger.Error("file size mismatch", "expected", session.TotalSize, "actual", size, "upload_id", session.ID)
		return nil, "", newError(KindInvalid, "File size mismatch")
	}
	_, err = out.Seek(0, io.SeekStart)
	return out, hash, err
}

func copyFile(dst io.Writer, path string) (int64, error) {
	src, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer src.Close() //nolint:errcheck
	return io.Copy(dst, src)
}

// Cancel abandons an upload and removes its chunks. An upload that is being
// completed needs its chunks, so it can no longer be canceled.
func (s *ChunkedUploadService) Cancel(userID uint, uploadID string) error {
	session, err := s.Get(userID, uploadID)
	if err != nil {
		return err
	}
	result := s.db.Model(&models.UploadSession{}).
		Where("id = ? AND status <> ?", uploadID, "completing").
		Update("status", "canceled")
	if result.Error != nil {
		return fmt.Errorf("cancel upload session: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return newError(KindConflict, "Upload is already being completed")
	}
	go removeTempDir(session)
	logger.Info("upload canceled", "upload_id", uploadID, "user_id", userID)
	return nil
}

func removeTempDir(session *models.UploadSession) {
	if session.TempDir == "" {
		return
	}
	if err := os.RemoveAll(session.TempDir); err != nil {
		logger.Error("failed to clean up temp directory", "error", err, "dir", session.TempDir, "upload_id", session.ID)
	}
}

// CleanupExpired removes the chunks of expired uploads, and the records of
// finished ones after the configured retention period.
func (s *ChunkedUploadService) CleanupExpired() error {
	var expired []models.UploadSession
	if err := s.db.Where("status IN ? AND expires_at < ?", []string{"active", "completing"}, time.Now()).
		Find(&expired).Error; err != nil {
		return fmt.Errorf("failed to query expired sessions: %w", err)
	}

	var errs []error
	for _, session := range expired {
		if err := s.db.Model(&session).Update("status", "expired").Error; err != nil {
			// Keep the chunks, so that the next run tries again
			errs = append(errs, fmt.Errorf("mark session %s as expired: %w", session.ID, err))
			continue
		}
		removeTempDir(&session)
		logger.Info("cleaned up expired upload session", "upload_id", session.ID, "user_id", session.UserID)
	}

	retentionDays := s.cfg.UploadSessionRetentionDays
	if retentionDays < 0 {
		retentionDays = 7 // Not configured; 0 means delete immediately
	}
	result := s.db.Where("status IN ? AND updated_at < ?",
		[]string{"completed", "canceled", "expired"}, time.Now().AddDate(0, 0, -retentionDays)).
		Delete(&models.UploadSession{})
	if result.Error != nil {
		errs = append(errs, fmt.Errorf("failed to delete old sessions: %w", result.Error))
	} else if result.RowsAffected > 0 {
		logger.Info("deleted old upload sessions", "count", result.RowsAffected)
	}
	return errors.Join(errs...)
}
