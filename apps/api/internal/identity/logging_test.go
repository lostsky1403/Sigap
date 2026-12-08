package identity

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureLogs installs a slog text handler writing to a buffer as the
// default logger for the duration of the test and returns the buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestRequestLogger_RecordsMethodPathStatusDuration(t *testing.T) {
	buf := captureLogs(t)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("teapot"))
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events?limit=5", nil)
	req = req.WithContext(ContextWithRequestID(req.Context(), "req_test_123"))
	rec := httptest.NewRecorder()
	RequestLogger(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want 418", rec.Code)
	}
	line := buf.String()
	for _, want := range []string{
		"method=GET",
		"path=/api/v1/admin/audit-events",
		"status=418",
		"duration_ms=",
		"request_id=req_test_123",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q missing %q", line, want)
		}
	}
	// The query string is never logged: it can carry codes and phone
	// numbers, and the path alone identifies the endpoint.
	if strings.Contains(line, "limit=5") {
		t.Fatalf("log line leaks the query string: %q", line)
	}
}

func TestRequestLogger_DefaultStatus200(t *testing.T) {
	buf := captureLogs(t)

	// A handler that writes a body without WriteHeader answers 200;
	// the log must say 200, not 0.
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/public/facilities", nil)
	RequestLogger(next).ServeHTTP(httptest.NewRecorder(), req)

	if !strings.Contains(buf.String(), "status=200") {
		t.Fatalf("log line %q missing status=200", buf.String())
	}
}

func TestRequestLogger_LogsDeniedRequestsToo(t *testing.T) {
	buf := captureLogs(t)

	// The middleware sits outside auth/RBAC, so a request the router
	// denies before any handler still leaves a trace.
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events", nil)
	RequestLogger(next).ServeHTTP(httptest.NewRecorder(), req)

	if !strings.Contains(buf.String(), "status=403") {
		t.Fatalf("denied request left no log line: %q", buf.String())
	}
}

func TestRequestLogger_SkipsHealthProbes(t *testing.T) {
	buf := captureLogs(t)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	for _, path := range []string{"/health", "/readyz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		RequestLogger(next).ServeHTTP(httptest.NewRecorder(), req)
	}

	if buf.Len() != 0 {
		t.Fatalf("health probes must not be access-logged, got: %q", buf.String())
	}
}

func TestRequestLogger_FlushPassesThrough(t *testing.T) {
	// The SSE endpoint flushes after every event. If the recorder
	// swallowed Flush, the live-beds stream would buffer until the
	// handler returned — a silent regression this test pins.
	flushed := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: {}\n\n"))
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events/beds", nil)
	rec := httptest.NewRecorder()
	// httptest.ResponseRecorder records Flush via Flushed; wrap it so
	// we can observe the call through the middleware.
	wrapped := &flushObserver{ResponseWriter: rec, onFlush: func() { flushed = true }}
	RequestLogger(next).ServeHTTP(wrapped, req)

	if !flushed {
		t.Fatalf("Flush was not forwarded to the underlying writer")
	}
	if rec.Body.String() != "data: {}\n\n" {
		t.Fatalf("body = %q, want SSE payload", rec.Body.String())
	}
}

// flushObserver is a ResponseWriter that reports Flush calls.
type flushObserver struct {
	http.ResponseWriter
	onFlush func()
}

func (f *flushObserver) Flush() {
	f.onFlush()
	f.ResponseWriter.(http.Flusher).Flush()
}
