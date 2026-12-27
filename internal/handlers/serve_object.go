package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/storage"
)

// objectResponse describes how to serve a stored object.
type objectResponse struct {
	path        string
	contentType string
	disposition string // Content-Disposition header (empty = omit)
	version     string // identifies the content, for resuming with If-Range
	noRanges    bool   // always send the whole object
}

// contentDisposition builds a Content-Disposition header value, including a
// UTF-8 encoded filename for non-ASCII names.
func contentDisposition(kind, filename string) string {
	safe := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filename)
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, kind, safe, url.PathEscape(filename))
}

// serveObject streams an object from storage. It supports single HTTP ranges,
// so downloads can be resumed and media players can seek.
func serveObject(w http.ResponseWriter, r *http.Request, backend storage.StorageBackend, o objectResponse) {
	ctx := r.Context()

	info, err := backend.Stat(ctx, o.path)
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "File not found in storage", http.StatusNotFound)
		return
	}
	if err != nil {
		logger.Error("failed to stat stored file", "path", o.path, "error", err)
		http.Error(w, "Failed to access file", http.StatusInternalServerError)
		return
	}

	etag := ""
	if o.version != "" {
		etag = `"` + o.version + `"`
	}

	rangeHeader := r.Header.Get("Range")
	if ifRange := r.Header.Get("If-Range"); ifRange != "" && ifRange != etag {
		rangeHeader = "" // The client has part of different content: start over.
	}
	if o.noRanges {
		rangeHeader = ""
	} else {
		w.Header().Set("Accept-Ranges", "bytes")
	}

	start, end, ranged := parseRangeHeader(rangeHeader, info.Size)
	if ranged && start >= info.Size {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
		http.Error(w, "Requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	length := info.Size
	var reader io.ReadCloser
	if ranged {
		length = end - start + 1
		reader, err = backend.OpenRange(ctx, o.path, start, length)
	} else {
		reader, err = backend.Open(ctx, o.path)
	}
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "File not found in storage", http.StatusNotFound)
		return
	}
	if err != nil {
		logger.Error("failed to open stored file", "path", o.path, "error", err)
		http.Error(w, "Failed to open file", http.StatusInternalServerError)
		return
	}
	defer reader.Close() //nolint:errcheck

	w.Header().Set("Content-Type", o.contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if o.disposition != "" {
		w.Header().Set("Content-Disposition", o.disposition)
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if ranged {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size))
		w.WriteHeader(http.StatusPartialContent)
	}

	// Errors here are almost always the client disconnecting.
	if _, err := io.Copy(w, reader); err != nil {
		logger.Debug("error streaming file", "path", o.path, "error", err)
	}
}
