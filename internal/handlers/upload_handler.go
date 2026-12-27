package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/metrics"
	"github.com/agjmills/trove/internal/storage"
	"github.com/agjmills/trove/internal/transcode"
)

type UploadHandler struct {
	db      *gorm.DB
	cfg     *config.Config
	storage storage.StorageBackend
}

func NewUploadHandler(db *gorm.DB, cfg *config.Config, storage storage.StorageBackend) *UploadHandler {
	return &UploadHandler{
		db:      db,
		cfg:     cfg,
		storage: storage,
	}
}

// InitUploadRequest represents the request to initialize a chunked upload
type InitUploadRequest struct {
	Filename    string   `json:"filename"`
	TotalSize   int64    `json:"total_size"`
	ChunkSize   int64    `json:"chunk_size"`
	TotalChunks int      `json:"total_chunks"`
	LogicalPath string   `json:"logical_path"`
	MimeType    string   `json:"mime_type"`
	Hash        string   `json:"hash,omitempty"` // Optional client-side hash for verification
	Tags        []string `json:"tags,omitempty"`
}

// InitUploadResponse represents the response after initializing an upload
type InitUploadResponse struct {
	UploadID       string `json:"upload_id"`
	ChunksReceived []int  `json:"chunks_received"` // List of chunks already received (for resume)
}

// ChunkStatusResponse represents the status of a specific upload session
type ChunkStatusResponse struct {
	UploadID       string `json:"upload_id"`
	Status         string `json:"status"`
	ReceivedChunks int    `json:"received_chunks"`
	TotalChunks    int    `json:"total_chunks"`
	ChunksReceived []int  `json:"chunks_received"`
}

// normalizeLogicalPath validates and normalizes a logical path to prevent
// directory traversal attacks. It returns an empty string if the path is invalid.
// Uses path.Clean (not filepath.Clean) for consistent cross-platform behavior
// since these are web paths using forward slashes, not OS filesystem paths.
func normalizeLogicalPath(p string) string {
	// Default to root if empty
	if p == "" {
		return "/"
	}

	// Replace backslashes with forward slashes for consistency
	p = strings.ReplaceAll(p, "\\", "/")

	// Use path.Clean (not filepath.Clean) to normalize the path.
	// path.Clean always uses forward slashes and provides consistent behavior
	// across platforms, which is appropriate for web/logical paths.
	cleanPath := path.Clean(p)

	// Reject paths that try to escape root (start with .. or resolve to ..)
	if cleanPath == ".." || strings.HasPrefix(cleanPath, "../") {
		return ""
	}

	// Ensure path starts with /
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}

	// Reject paths containing null bytes
	if strings.ContainsRune(cleanPath, 0) {
		return ""
	}

	return cleanPath
}

// InitUpload initializes a new chunked upload session
func (h *UploadHandler) InitUpload(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	userID := user.ID

	var req InitUploadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logger.Error("failed to decode init upload request", "error", err)
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	// Validate request
	if req.Filename == "" || req.TotalSize <= 0 || req.ChunkSize <= 0 || req.TotalChunks <= 0 {
		http.Error(w, "Invalid upload parameters", http.StatusBadRequest)
		return
	}

	if req.TotalSize > h.cfg.MaxUploadSize {
		http.Error(w, fmt.Sprintf("File too large (max %d MB)", h.cfg.MaxUploadSize/(1024*1024)), http.StatusRequestEntityTooLarge)
		return
	}
	// Written to avoid overflow with a huge chunk size
	if int64(req.TotalChunks) != (req.TotalSize-1)/req.ChunkSize+1 {
		http.Error(w, "Chunk count does not match the file size", http.StatusBadRequest)
		return
	}
	req.Filename = filepath.Base(req.Filename)
	if len(req.Filename) > 255 {
		http.Error(w, "File name too long", http.StatusBadRequest)
		return
	}

	// Validate and normalize LogicalPath to prevent directory traversal
	req.LogicalPath = normalizeLogicalPath(req.LogicalPath)
	if req.LogicalPath == "" {
		http.Error(w, "Invalid logical path", http.StatusBadRequest)
		return
	}

	// Normalize tags: strip whitespace, drop empties, enforce limits
	if len(req.Tags) > 50 {
		http.Error(w, "Too many tags (max 50)", http.StatusBadRequest)
		return
	}
	normalizedTags := req.Tags[:0]
	for _, tag := range req.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if len(tag) > 64 {
			http.Error(w, "Tag too long (max 64 characters)", http.StatusBadRequest)
			return
		}
		normalizedTags = append(normalizedTags, tag)
	}
	req.Tags = normalizedTags

	// Check user quota
	if user.StorageUsed+req.TotalSize > user.StorageQuota {
		http.Error(w, "Storage quota exceeded", http.StatusForbidden)
		return
	}

	// Create temporary directory for chunks
	// Use configured TempDir if set, otherwise fall back to system temp directory
	uploadID := uuid.New().String()
	baseTempDir := h.cfg.TempDir
	if baseTempDir == "" {
		baseTempDir = os.TempDir()
	}
	tempDir := filepath.Join(baseTempDir, "trove-uploads", uploadID)
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		logger.Error("failed to create temp directory", "error", err, "dir", tempDir)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Create upload session
	session := models.UploadSession{
		ID:             uploadID,
		UserID:         userID,
		Filename:       req.Filename,
		LogicalPath:    req.LogicalPath,
		TotalSize:      req.TotalSize,
		TotalChunks:    req.TotalChunks,
		ChunkSize:      req.ChunkSize,
		ReceivedChunks: 0,
		ChunksReceived: []byte("[]"), // Empty JSON array
		Status:         "active",
		Hash:           req.Hash,
		MimeType:       req.MimeType,
		Tags:           datatypes.NewJSONType(req.Tags),
		TempDir:        tempDir,
		ExpiresAt:      time.Now().Add(h.cfg.UploadSessionTimeout),
	}

	if err := h.db.Create(&session).Error; err != nil {
		logger.Error("failed to create upload session", "error", err)
		_ = os.RemoveAll(tempDir) // Clean up temp dir
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	logger.Info("upload session initialized",
		"upload_id", uploadID,
		"user_id", userID,
		"filename", req.Filename,
		"size", req.TotalSize,
		"chunks", req.TotalChunks,
	)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(InitUploadResponse{
		UploadID:       uploadID,
		ChunksReceived: []int{},
	})
}

// UploadChunk handles uploading a single chunk
func (h *UploadHandler) UploadChunk(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	userID := user.ID

	uploadID := chi.URLParam(r, "id")
	if uploadID == "" {
		http.Error(w, "Missing upload ID", http.StatusBadRequest)
		return
	}

	chunkNumStr := r.URL.Query().Get("chunk")
	if chunkNumStr == "" {
		http.Error(w, "Missing chunk number", http.StatusBadRequest)
		return
	}

	chunkNum, err := strconv.Atoi(chunkNumStr)
	if err != nil || chunkNum < 0 {
		http.Error(w, "Invalid chunk number", http.StatusBadRequest)
		return
	}

	// Get upload session
	var session models.UploadSession
	if err := h.db.Where("id = ? AND user_id = ?", uploadID, userID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			http.Error(w, "Upload session not found", http.StatusNotFound)
		} else {
			logger.Error("failed to get upload session", "error", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Check session status
	if session.Status != "active" {
		http.Error(w, fmt.Sprintf("Upload session is %s", session.Status), http.StatusBadRequest)
		return
	}

	// Check if session has expired
	if time.Now().After(session.ExpiresAt) {
		if err := h.db.Model(&session).Update("status", "expired").Error; err != nil {
			logger.Error("failed to mark session as expired", "error", err, "upload_id", uploadID)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		http.Error(w, "Upload session has expired", http.StatusGone)
		return
	}

	// Validate chunk number
	if chunkNum >= session.TotalChunks {
		http.Error(w, "Invalid chunk number", http.StatusBadRequest)
		return
	}

	// Save the chunk under a temporary name first, so that a failed or concurrent
	// retry never damages a chunk that was already received.
	chunkPath := filepath.Join(session.TempDir, fmt.Sprintf("chunk_%d", chunkNum))
	chunkFile, err := os.CreateTemp(session.TempDir, "incoming-*")
	if err != nil {
		logger.Error("failed to create chunk file", "error", err, "path", chunkPath)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer os.Remove(chunkFile.Name()) //nolint:errcheck // already renamed on success

	expectedSize := min(session.ChunkSize, session.TotalSize-int64(chunkNum)*session.ChunkSize)
	written, err := io.Copy(chunkFile, http.MaxBytesReader(w, r.Body, expectedSize))
	if closeErr := chunkFile.Close(); err == nil {
		err = closeErr
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "Chunk is larger than declared", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		logger.Error("failed to write chunk", "error", err)
		http.Error(w, "Failed to save chunk", http.StatusInternalServerError)
		return
	}
	if written != expectedSize {
		http.Error(w, fmt.Sprintf("Incomplete chunk: expected %d bytes, got %d", expectedSize, written), http.StatusBadRequest)
		return
	}
	if err := os.Rename(chunkFile.Name(), chunkPath); err != nil {
		logger.Error("failed to save chunk", "error", err, "path", chunkPath)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	logger.Debug("chunk saved",
		"upload_id", uploadID,
		"chunk", chunkNum,
		"size", written,
	)

	// Use a database transaction with SELECT ... FOR UPDATE to prevent lost updates
	// This locks the row during the read-modify-write sequence
	var chunksReceived []int
	err = h.db.Transaction(func(tx *gorm.DB) error {
		// Re-fetch session with row lock to get current state
		var lockedSession models.UploadSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", uploadID).First(&lockedSession).Error; err != nil {
			return err
		}

		// Parse chunks received from locked row
		if err := json.Unmarshal(lockedSession.ChunksReceived, &chunksReceived); err != nil {
			logger.Error("failed to parse chunks received", "error", err)
			chunksReceived = []int{}
		}

		// Check if chunk already received (idempotent)
		for _, num := range chunksReceived {
			if num == chunkNum {
				// Chunk already received, nothing to update
				return nil
			}
		}

		// Append new chunk and update
		chunksReceived = append(chunksReceived, chunkNum)
		chunksReceivedJSON, _ := json.Marshal(chunksReceived)

		updates := map[string]interface{}{
			"received_chunks": len(chunksReceived),
			"chunks_received": chunksReceivedJSON,
			"updated_at":      time.Now(),
		}

		return tx.Model(&lockedSession).Updates(updates).Error
	})

	if err != nil {
		logger.Error("failed to update upload session", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"chunk":           chunkNum,
		"received_chunks": len(chunksReceived),
		"total_chunks":    session.TotalChunks,
	})
}

// CompleteUpload finalizes the upload by assembling chunks and storing the file
func (h *UploadHandler) CompleteUpload(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	userID := user.ID

	uploadID := chi.URLParam(r, "id")
	if uploadID == "" {
		http.Error(w, "Missing upload ID", http.StatusBadRequest)
		return
	}

	// Get upload session
	var session models.UploadSession
	if err := h.db.Where("id = ? AND user_id = ?", uploadID, userID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			http.Error(w, "Upload session not found", http.StatusNotFound)
		} else {
			logger.Error("failed to get upload session", "error", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Check if all chunks received
	if session.ReceivedChunks != session.TotalChunks {
		http.Error(w, fmt.Sprintf("Missing chunks: %d/%d received", session.ReceivedChunks, session.TotalChunks), http.StatusBadRequest)
		return
	}

	// Parse chunks received
	var chunksReceived []int
	if err := json.Unmarshal(session.ChunksReceived, &chunksReceived); err != nil {
		logger.Error("failed to parse chunks received", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Sort chunks to ensure correct order
	sort.Ints(chunksReceived)

	// Verify chunk contiguity: ensure we have exactly chunks 0 through N-1
	// This catches duplicate chunks or gaps that could slip past the count check
	if len(chunksReceived) != session.TotalChunks {
		http.Error(w, fmt.Sprintf("Chunk count mismatch: expected %d, got %d unique chunks", session.TotalChunks, len(chunksReceived)), http.StatusBadRequest)
		return
	}
	for i, chunkNum := range chunksReceived {
		if chunkNum != i {
			http.Error(w, fmt.Sprintf("Missing chunk %d", i), http.StatusBadRequest)
			return
		}
	}

	// Claim the session, so that a repeated request cannot store the file twice.
	claim := h.db.Model(&models.UploadSession{}).
		Where("id = ? AND status = ? AND expires_at > ?", uploadID, "active", time.Now()).
		Update("status", "completing")
	if claim.Error != nil {
		logger.Error("failed to claim upload session", "error", claim.Error, "upload_id", uploadID)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	if claim.RowsAffected == 0 {
		http.Error(w, "Upload session is not active", http.StatusConflict)
		return
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		// Allow the client to try again
		if err := h.db.Model(&models.UploadSession{}).Where("id = ? AND status = ?", uploadID, "completing").
			Update("status", "active").Error; err != nil {
			logger.Error("failed to reactivate upload session", "error", err, "upload_id", uploadID)
		}
	}()

	// Create final file by assembling chunks
	finalPath := filepath.Join(session.TempDir, "complete")
	finalFile, err := os.Create(finalPath)
	if err != nil {
		logger.Error("failed to create final file", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	defer finalFile.Close() //nolint:errcheck

	// Calculate hash while assembling
	hasher := sha256.New()
	multiWriter := io.MultiWriter(finalFile, hasher)

	// Assemble chunks in order
	for _, chunkNum := range chunksReceived {
		chunkPath := filepath.Join(session.TempDir, fmt.Sprintf("chunk_%d", chunkNum))
		chunkFile, err := os.Open(chunkPath)
		if err != nil {
			logger.Error("failed to open chunk file", "error", err, "chunk", chunkNum)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		if _, err := io.Copy(multiWriter, chunkFile); err != nil {
			_ = chunkFile.Close()
			logger.Error("failed to copy chunk", "error", err, "chunk", chunkNum)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		_ = chunkFile.Close()
	}

	// Verify hash if provided
	calculatedHash := hex.EncodeToString(hasher.Sum(nil))
	if session.Hash != "" && session.Hash != calculatedHash {
		logger.Error("hash mismatch",
			"expected", session.Hash,
			"calculated", calculatedHash,
		)
		http.Error(w, "File integrity check failed", http.StatusBadRequest)
		return
	}

	// Get file size
	fileInfo, err := finalFile.Stat()
	if err != nil {
		logger.Error("failed to stat final file", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	if fileInfo.Size() != session.TotalSize {
		logger.Error("file size mismatch",
			"expected", session.TotalSize,
			"actual", fileInfo.Size(),
		)
		http.Error(w, "File size mismatch", http.StatusBadRequest)
		return
	}

	file := models.File{
		UserID:           userID,
		LogicalPath:      session.LogicalPath,
		OriginalFilename: session.Filename,
		FileSize:         session.TotalSize,
		MimeType:         session.MimeType,
		Hash:             calculatedHash,
		UploadStatus:     "completed",
		Tags:             session.Tags,
	}

	// createRecord adds the file record and its quota usage, or neither
	createRecord := func(tx *gorm.DB) error {
		if err := reserveQuota(tx, userID, file.FileSize); err != nil {
			return err
		}
		name, err := getUniqueFilename(tx, userID, file.LogicalPath, session.Filename)
		if err != nil {
			return err
		}
		file.Filename = name
		return tx.Create(&file).Error
	}

	// Reuse the stored copy if the user already has this content
	deduplicated := false
	txErr := h.db.Transaction(func(tx *gorm.DB) error {
		if err := lockUser(tx, userID); err != nil {
			return err
		}
		existing, err := findDuplicate(tx, h.cfg, userID, calculatedHash, 0)
		if err != nil || existing == nil {
			return err
		}
		deduplicated = true
		file.StoragePath = existing.StoragePath
		if existing.VideoVariantPath != "" && existing.TranscodeStatus == transcode.StatusCompleted {
			file.VideoVariantPath = existing.VideoVariantPath
			file.VideoVariantSize = existing.VideoVariantSize
			file.VideoVariantMime = existing.VideoVariantMime
			file.TranscodeStatus = existing.TranscodeStatus
		}
		return createRecord(tx)
	})

	if txErr == nil && !deduplicated {
		if _, err := finalFile.Seek(0, io.SeekStart); err != nil {
			logger.Error("failed to seek to beginning of file",
				"error", err,
				"upload_id", uploadID,
				"filename", session.Filename,
			)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		saveResult, err := h.storage.Save(r.Context(), finalFile, storage.SaveOptions{
			OriginalFilename: session.Filename,
			ContentType:      session.MimeType,
		})
		if err != nil {
			logger.Error("failed to upload to storage", "error", err)
			http.Error(w, "Failed to upload file", http.StatusInternalServerError)
			return
		}
		file.StoragePath = saveResult.Path

		if txErr = h.db.Transaction(createRecord); txErr != nil {
			// Use a background context so the delete finishes even if the user disconnects
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := h.storage.Delete(cleanupCtx, saveResult.Path); err != nil {
				logger.Error("failed to delete orphaned file after transaction failure", "error", err, "path", saveResult.Path)
			}
		}
	}

	if errors.Is(txErr, errQuotaExceeded) {
		http.Error(w, "Storage quota exceeded", http.StatusInsufficientStorage)
		return
	}
	if txErr != nil {
		logger.Error("failed to complete upload transaction", "error", txErr, "user_id", userID, "filename", session.Filename)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	completed = true
	metrics.RecordFileUpload(strconv.FormatUint(uint64(userID), 10))

	// Enqueue a transcode job for videos so they can be streamed in the browser.
	if h.cfg.TranscodeEnabled && transcode.IsVideoFile(file.MimeType, file.Filename) {
		if err := transcode.Enqueue(h.db, file.ID, userID); err != nil {
			logger.Error("failed to enqueue transcode job", "error", err, "file_id", file.ID)
		} else {
			logger.Info("queued transcode job for uploaded video", "file_id", file.ID, "filename", file.Filename)
		}
	}

	// Mark session as completed
	if err := h.db.Model(&session).Update("status", "completed").Error; err != nil {
		logger.Error("failed to mark upload session as completed", "error", err, "upload_id", uploadID)
	}

	// Clean up temp directory
	go func() {
		if err := os.RemoveAll(session.TempDir); err != nil {
			logger.Error("failed to clean up temp directory", "error", err, "dir", session.TempDir)
		}
	}()

	logger.Info("upload completed",
		"upload_id", uploadID,
		"file_id", file.ID,
		"filename", session.Filename,
		"size", session.TotalSize,
	)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"file_id":  file.ID,
		"filename": file.Filename,
		"size":     file.FileSize,
		"hash":     file.Hash,
	})
}

// CancelUpload cancels an upload session and cleans up chunks
func (h *UploadHandler) CancelUpload(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	userID := user.ID

	uploadID := chi.URLParam(r, "id")
	if uploadID == "" {
		http.Error(w, "Missing upload ID", http.StatusBadRequest)
		return
	}

	// Get upload session
	var session models.UploadSession
	if err := h.db.Where("id = ? AND user_id = ?", uploadID, userID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			http.Error(w, "Upload session not found", http.StatusNotFound)
		} else {
			logger.Error("failed to get upload session", "error", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Mark as canceled. A file that is being finalized needs its chunks, so that
	// can no longer be canceled.
	result := h.db.Model(&models.UploadSession{}).
		Where("id = ? AND status <> ?", uploadID, "completing").
		Update("status", "canceled")
	if result.Error != nil {
		logger.Error("failed to update session status", "error", result.Error, "upload_id", uploadID)
		http.Error(w, "Failed to cancel upload", http.StatusInternalServerError)
		return
	}
	if result.RowsAffected == 0 {
		http.Error(w, "Upload is already being completed", http.StatusConflict)
		return
	}

	// Clean up temp directory
	go func() {
		if err := os.RemoveAll(session.TempDir); err != nil {
			logger.Error("failed to clean up temp directory", "error", err, "dir", session.TempDir)
		}
	}()

	logger.Info("upload canceled", "upload_id", uploadID, "user_id", userID)

	w.WriteHeader(http.StatusNoContent)
}

// GetUploadStatus returns the status of an upload session
func (h *UploadHandler) GetUploadStatus(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	userID := user.ID

	uploadID := chi.URLParam(r, "id")
	if uploadID == "" {
		http.Error(w, "Missing upload ID", http.StatusBadRequest)
		return
	}

	// Get upload session
	var session models.UploadSession
	if err := h.db.Where("id = ? AND user_id = ?", uploadID, userID).First(&session).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			http.Error(w, "Upload session not found", http.StatusNotFound)
		} else {
			logger.Error("failed to get upload session", "error", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
		return
	}

	// Parse chunks received
	var chunksReceived []int
	if err := json.Unmarshal(session.ChunksReceived, &chunksReceived); err != nil {
		logger.Error("failed to parse chunks received", "error", err)
		chunksReceived = []int{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ChunkStatusResponse{
		UploadID:       session.ID,
		Status:         session.Status,
		ReceivedChunks: session.ReceivedChunks,
		TotalChunks:    session.TotalChunks,
		ChunksReceived: chunksReceived,
	})
}

// CleanupExpiredSessions removes expired upload sessions and their temp files
func (h *UploadHandler) CleanupExpiredSessions() error {
	var expiredSessions []models.UploadSession

	// Find sessions that are expired or have been inactive for too long
	err := h.db.Where("status IN ? AND expires_at < ?", []string{"active", "completing"}, time.Now()).
		Find(&expiredSessions).Error
	if err != nil {
		return fmt.Errorf("failed to query expired sessions: %w", err)
	}

	var updateErrors []string
	for _, session := range expiredSessions {
		// Mark as expired - track errors but continue processing other sessions
		if err := h.db.Model(&session).Update("status", "expired").Error; err != nil {
			logger.Error("failed to mark session as expired",
				"error", err,
				"upload_id", session.ID,
			)
			updateErrors = append(updateErrors, fmt.Sprintf("session %s: %v", session.ID, err))
			// Skip temp directory cleanup if we couldn't update the status,
			// so the session can be retried on the next cleanup run
			continue
		}

		// Clean up temp directory only after successfully marking as expired
		if session.TempDir != "" {
			if err := os.RemoveAll(session.TempDir); err != nil {
				logger.Error("failed to clean up temp directory",
					"error", err,
					"dir", session.TempDir,
					"upload_id", session.ID,
				)
			}
		}

		logger.Info("cleaned up expired upload session",
			"upload_id", session.ID,
			"user_id", session.UserID,
			"filename", session.Filename,
		)
	}

	// Report aggregate update errors if any occurred
	if len(updateErrors) > 0 {
		logger.Warn("some sessions failed to update during cleanup",
			"failed_count", len(updateErrors),
			"total_count", len(expiredSessions),
		)
	}

	// Delete old completed/canceled/expired sessions (older than configured retention period)
	retentionDays := h.cfg.UploadSessionRetentionDays
	if retentionDays < 0 {
		retentionDays = 7 // Default to 7 days if negative (not configured); 0 means delete immediately
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	result := h.db.Where("status IN ? AND updated_at < ?", []string{"completed", "canceled", "expired"}, cutoff).
		Delete(&models.UploadSession{})

	if result.Error != nil {
		return fmt.Errorf("failed to delete old sessions: %w", result.Error)
	}

	if result.RowsAffected > 0 {
		logger.Info("deleted old upload sessions", "count", result.RowsAffected)
	}

	return nil
}
