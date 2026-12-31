package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

// UploadHandler serves the JSON endpoints for resumable chunked uploads.
type UploadHandler struct {
	uploads *services.ChunkedUploadService
}

func NewUploadHandler(db *gorm.DB, cfg *config.Config, storage storage.StorageBackend) *UploadHandler {
	return &UploadHandler{uploads: services.NewChunkedUploadService(db, cfg, storage)}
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

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// uploadIDParam returns the "id" URL parameter. If it is missing it responds
// with an error and returns "".
func uploadIDParam(w http.ResponseWriter, r *http.Request) string {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "Missing upload ID", http.StatusBadRequest)
	}
	return id
}

// InitUpload initializes a new chunked upload session
func (h *UploadHandler) InitUpload(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}

	var req InitUploadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logger.Error("failed to decode init upload request", "error", err)
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	session, err := h.uploads.Start(user, services.NewChunkedUpload{
		NewFile: services.NewFile{
			Folder:   req.LogicalPath,
			Filename: req.Filename,
			MimeType: req.MimeType,
			Tags:     req.Tags,
		},
		TotalSize:   req.TotalSize,
		ChunkSize:   req.ChunkSize,
		TotalChunks: req.TotalChunks,
		Hash:        req.Hash,
	})
	if services.KindOf(err) == services.KindQuotaExceeded {
		http.Error(w, errorMessage(err, ""), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	writeJSON(w, InitUploadResponse{UploadID: session.ID, ChunksReceived: []int{}})
}

// UploadChunk handles uploading a single chunk
func (h *UploadHandler) UploadChunk(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	uploadID := uploadIDParam(w, r)
	if uploadID == "" {
		return
	}
	number := r.URL.Query().Get("chunk")
	if number == "" {
		http.Error(w, "Missing chunk number", http.StatusBadRequest)
		return
	}
	chunk, err := strconv.Atoi(number)
	if err != nil || chunk < 0 {
		http.Error(w, "Invalid chunk number", http.StatusBadRequest)
		return
	}

	session, err := h.uploads.SaveChunk(user.ID, uploadID, chunk, r.Body)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	writeJSON(w, map[string]any{
		"chunk":           chunk,
		"received_chunks": session.ReceivedChunks,
		"total_chunks":    session.TotalChunks,
	})
}

// CompleteUpload finalizes the upload by assembling chunks and storing the file
func (h *UploadHandler) CompleteUpload(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	uploadID := uploadIDParam(w, r)
	if uploadID == "" {
		return
	}

	file, err := h.uploads.Complete(r.Context(), user.ID, uploadID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	writeJSON(w, map[string]any{
		"file_id":  file.ID,
		"filename": file.Filename,
		"size":     file.FileSize,
		"hash":     file.Hash,
	})
}

// CancelUpload cancels an upload session and cleans up chunks
func (h *UploadHandler) CancelUpload(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	uploadID := uploadIDParam(w, r)
	if uploadID == "" {
		return
	}
	if err := h.uploads.Cancel(user.ID, uploadID); err != nil {
		writeError(w, err, "Failed to cancel upload")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetUploadStatus returns the status of an upload session
func (h *UploadHandler) GetUploadStatus(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}
	uploadID := uploadIDParam(w, r)
	if uploadID == "" {
		return
	}
	session, err := h.uploads.Get(user.ID, uploadID)
	if err != nil {
		writeError(w, err, "Internal server error")
		return
	}
	writeJSON(w, ChunkStatusResponse{
		UploadID:       session.ID,
		Status:         session.Status,
		ReceivedChunks: session.ReceivedChunks,
		TotalChunks:    session.TotalChunks,
		ChunksReceived: services.ReceivedChunks(session),
	})
}

// CleanupExpiredSessions removes expired upload sessions and their temp files
func (h *UploadHandler) CleanupExpiredSessions() error {
	return h.uploads.CleanupExpired()
}
