package middleware

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWriteTimeoutAllowsSlowButSteadyResponses(t *testing.T) {
	const timeout = 200 * time.Millisecond
	handler := WriteTimeout(timeout)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 8 {
			time.Sleep(timeout / 2)
			_, _ = io.WriteString(w, "x")
			w.(http.Flusher).Flush()
		}
	}))
	server := httptest.NewServer(LoggingMiddleware(handler))
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if body, err := io.ReadAll(resp.Body); err != nil || len(body) != 8 {
		t.Errorf("read %d bytes, err = %v; want 8 bytes", len(body), err)
	}
}

func TestWriteTimeoutDisconnectsStalledClients(t *testing.T) {
	result := make(chan error, 1)
	server := httptest.NewServer(WriteTimeout(200 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1<<20)
		for range 200 {
			if _, err := w.Write(buf); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	})))
	defer server.Close()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	// Never read the response
	select {
	case err := <-result:
		if err == nil {
			t.Error("the whole response was accepted by a client that does not read")
		}
	case <-time.After(10 * time.Second):
		t.Error("a stalled client was not disconnected")
	}
}
