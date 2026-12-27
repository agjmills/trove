package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/transcode"
)

// Stream serves the web-optimized video variant with HTTP Range support so
// HTML5 players can seek. The original file remains available via /download.
func (h *FileHandler) Stream(w http.ResponseWriter, r *http.Request) {
	user := auth.GetUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	fileID := chi.URLParam(r, "id")
	if fileID == "" {
		http.Error(w, "File ID is required", http.StatusBadRequest)
		return
	}

	var file models.File
	if err := h.db.Where("id = ? AND user_id = ?", fileID, user.ID).First(&file).Error; err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	// The variant is only streamable once transcoding completed.
	if file.VideoVariantPath == "" || file.TranscodeStatus != transcode.StatusCompleted {
		http.Error(w, "Video variant is not ready yet", http.StatusNotFound)
		return
	}

	// The variant of an already optimized video is the original upload, whose
	// type was chosen by the uploader. Never serve it as anything but a video.
	contentType := file.VideoVariantMime
	if !strings.HasPrefix(contentType, "video/") {
		contentType = "video/mp4"
	}

	serveObject(w, r, h.storage, objectResponse{
		path:        file.VideoVariantPath,
		contentType: contentType,
		version:     file.VideoVariantPath,
	})
}

// parseRangeHeader parses a single-range "Range" header of the form
// "bytes=start-end", "bytes=start-" or "bytes=-suffix".
// It returns the inclusive start/end offsets and false if no valid range was
// provided (multi-range or malformed headers fall back to a full response).
func parseRangeHeader(header string, size int64) (start, end int64, ok bool) {
	if header == "" || !strings.HasPrefix(header, "bytes=") || size <= 0 {
		return 0, 0, false
	}

	spec := strings.TrimPrefix(header, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, false // multi-range requests are served as full content
	}

	end = size - 1

	if dash := strings.Index(spec, "-"); dash >= 0 {
		startStr, endStr := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])

		switch {
		case startStr == "" && endStr == "":
			return 0, 0, false
		case startStr == "":
			// Suffix range: last N bytes.
			suffix, err := strconv.ParseInt(endStr, 10, 64)
			if err != nil || suffix <= 0 {
				return 0, 0, false
			}
			if suffix > size {
				suffix = size
			}
			start = size - suffix
		default:
			var err error
			start, err = strconv.ParseInt(startStr, 10, 64)
			if err != nil || start < 0 {
				return 0, 0, false
			}
			if endStr != "" {
				end, err = strconv.ParseInt(endStr, 10, 64)
				if err != nil || end < start {
					return 0, 0, false
				}
			}
			if end >= size {
				end = size - 1
			}
		}
	} else {
		return 0, 0, false
	}

	return start, end, true
}
