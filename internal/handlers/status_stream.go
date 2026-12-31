package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/services"
)

// FileStatusEvent represents a file status update for SSE
type FileStatusEvent struct {
	ID              uint   `json:"id"`
	UploadStatus    string `json:"upload_status"`
	TranscodeStatus string `json:"transcode_status"`
	ErrorMessage    string `json:"error_message,omitempty"`
	Filename        string `json:"filename"`
}

// StatusStream provides Server-Sent Events for file upload status updates.
// Clients connect to this endpoint to receive real-time updates when files
// transition between pending, uploading, completed, and failed states.
func (h *FileHandler) StatusStream(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	// Set CORS headers only for validated origins from allowlist.
	// If allowlist is empty, no CORS headers are sent (same-origin only).
	if origin := r.Header.Get("Origin"); origin != "" {
		if h.isAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		// For untrusted origins, no CORS headers are set - browser will block the request
	}

	w.WriteHeader(http.StatusOK) // Explicitly write the status to ensure headers are sent

	// Get flusher for streaming
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	// Flush headers immediately so client knows connection is established
	flusher.Flush()

	// Send initial connection event
	_, _ = fmt.Fprintf(w, "event: connected\ndata: {}\n\n")
	flusher.Flush()

	// Track last known state to detect changes
	lastState := make(map[uint]string)

	// Adaptive polling: start with 1s, back off to 5s if no activity detected
	pollInterval := 1 * time.Second
	maxPollInterval := 5 * time.Second
	idleCount := 0
	idleThreshold := 5 // Back off after 5 consecutive idle polls

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// Context for cleanup
	ctx := r.Context()

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.stop:
			return
		case <-ticker.C:
			// Query for files that are not completed (pending, uploading, failed)
			// or whose video transcoding is still in progress.
			files, err := h.files.Unfinished(user.ID)
			if err != nil {
				log.Printf("SSE: failed to query files: %v", err)
				continue
			}

			// Also check for recently completed files (completed in last 5 seconds),
			// including recently completed transcodes.
			recentlyCompleted, err := h.files.CompletedSince(user.ID, time.Now().Add(-5*time.Second))
			if err != nil {
				log.Printf("SSE: failed to query recently completed files: %v", err)
			}
			files = append(files, recentlyCompleted...)

			// Build current state and detect changes
			currentState := make(map[uint]string)
			hasChanges := false
			stateKey := func(f models.File) string {
				return f.UploadStatus + "|" + f.TranscodeStatus
			}
			for _, file := range files {
				currentState[file.ID] = stateKey(file)

				// Check if state changed or is new
				if oldStatus, exists := lastState[file.ID]; !exists || oldStatus != stateKey(file) {
					hasChanges = true
					// For failed uploads, sanitize error messages to avoid exposing
					// internal details (e.g., S3 connection errors) to the user.
					// Only whitelisted safe messages are shown; others are replaced
					// with a generic message. Detailed errors are logged server-side.
					errorMsg := file.ErrorMessage
					if file.UploadStatus == "failed" && errorMsg != "" {
						safeMessages := []string{
							services.UploadQueueFullMessage,
							services.UploadInterruptedMessage,
							"Storage quota exceeded",
							"File too large",
							"Invalid file type",
							"File name too long",
						}
						isSafe := false
						for _, safe := range safeMessages {
							if strings.HasPrefix(errorMsg, safe) {
								isSafe = true
								break
							}
						}
						if !isSafe {
							errorMsg = "Upload failed. Check server logs for details."
						}
					}
					event := FileStatusEvent{
						ID:              file.ID,
						UploadStatus:    file.UploadStatus,
						TranscodeStatus: file.TranscodeStatus,
						ErrorMessage:    errorMsg,
						Filename:        file.OriginalFilename,
					}

					data, err := json.Marshal(event)
					if err != nil {
						log.Printf("SSE: failed to marshal event: %v", err)
						continue
					}

					_, _ = fmt.Fprintf(w, "event: status\ndata: %s\n\n", data)
					flusher.Flush()
				}
			}

			// Check for files that were previously tracked but are no longer in our query results.
			// This happens when a file transitions to "completed" after the 5-second window.
			// We need to fetch these files individually to send the completion event.
			for id, oldState := range lastState {
				if _, exists := currentState[id]; !exists {
					// File was previously tracked but not in current results.
					// Check if it finished uploading or transcoding (not deleted).
					if !strings.HasPrefix(oldState, "completed|") {
						if file, err := h.files.Get(user.ID, id); err == nil {
							// File exists, send its current status
							event := FileStatusEvent{
								ID:              file.ID,
								UploadStatus:    file.UploadStatus,
								TranscodeStatus: file.TranscodeStatus,
								ErrorMessage:    "",
								Filename:        file.OriginalFilename,
							}
							data, err := json.Marshal(event)
							if err == nil {
								_, _ = fmt.Fprintf(w, "event: status\ndata: %s\n\n", data)
								flusher.Flush()
							}
						}
					}
					delete(lastState, id)
				}
			}

			// Update last known state
			lastState = currentState

			// Adaptive polling: back off when idle, speed up when active
			if len(currentState) == 0 && !hasChanges {
				idleCount++
				if idleCount > idleThreshold && pollInterval != maxPollInterval {
					pollInterval = maxPollInterval
					ticker.Reset(pollInterval)
				}
			} else {
				// Activity detected: reset to fast polling
				if pollInterval != 1*time.Second {
					pollInterval = 1 * time.Second
					ticker.Reset(pollInterval)
				}
				idleCount = 0
			}
		}
	}
}

// isAllowedOrigin checks if the given origin is in the configured CORS allowlist.
// Returns false if the allowlist is empty or the origin is not found.
func (h *FileHandler) isAllowedOrigin(origin string) bool {
	for _, allowed := range h.cfg.CORSAllowedOrigins {
		if origin == allowed {
			return true
		}
	}
	return false
}
