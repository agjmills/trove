package middleware

import (
	"net/http"
	"time"
)

// WriteTimeout fails a response once a single write has made no progress for d.
//
// Unlike http.Server.WriteTimeout, which caps the whole response, the deadline
// moves forward with every write. Large downloads can take as long as they need
// while stalled clients are still disconnected.
func WriteTimeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tw := &timeoutWriter{ResponseWriter: w, controller: http.NewResponseController(w), timeout: d}
			tw.extend()
			// The server flushes buffered output after the handler returns, and
			// the deadline also carries over to a kept-alive connection.
			defer tw.extend()
			next.ServeHTTP(tw, r)
		})
	}
}

type timeoutWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
}

func (tw *timeoutWriter) extend() {
	// Not every writer supports deadlines (e.g. httptest.ResponseRecorder).
	_ = tw.controller.SetWriteDeadline(time.Now().Add(tw.timeout))
}

func (tw *timeoutWriter) WriteHeader(code int) {
	tw.extend()
	tw.ResponseWriter.WriteHeader(code)
}

func (tw *timeoutWriter) Write(b []byte) (int, error) {
	tw.extend()
	return tw.ResponseWriter.Write(b)
}

// Flush implements http.Flusher to support SSE streaming.
func (tw *timeoutWriter) Flush() {
	tw.extend()
	_ = tw.controller.Flush()
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (tw *timeoutWriter) Unwrap() http.ResponseWriter {
	return tw.ResponseWriter
}
