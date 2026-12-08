// Package identity owns request identity: the server-generated request
// ID, the actor injected by the auth provider, and — since DEFECT 2 —
// the per-request access log, which lives here (not in router) because
// router already depends on identity and the logger needs the request
// ID from context.
package identity

import (
	"log/slog"
	"net/http"
	"time"
)

// statusRecorder captures the status code a handler writes so the
// request log can record it. Handlers that never call WriteHeader
// (the common case) answer 200, so that is the default.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Flush forwards to the wrapped writer when it supports flushing.
// The SSE endpoint relies on Flush to push events; a recorder that
// swallowed it would silently turn the live stream into a buffered
// trickle that only arrives when the handler returns.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the wrapped writer
// (Go 1.20+), so middleware below this one still sees the real
// ResponseWriter's optional interfaces.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// skipAccessLog holds the probe paths that are not access-logged.
// /health and /readyz are hit by the orchestrator every few seconds;
// logging each probe would drown the request log in liveness noise.
// Their failures still surface: readyz logs a warning per failed
// probe, and a dead API stops answering them at all.
var skipAccessLog = map[string]bool{
	"/health": true,
	"/readyz": true,
}

// RequestLogger logs one line per HTTP request: method, path, status,
// duration, and the server-generated request ID. That is the whole
// point — DEFECT 2's diagnosis found the API had logged 15 lines since
// boot, so a request that hung in the API left no trace at all.
//
// What is deliberately NOT logged: headers (they carry Authorization),
// the query string (it can carry codes and phone numbers), and the
// body. Method + path + status + duration is enough to see a hung or
// slow endpoint and to correlate with the audit log by request ID.
//
// Placement: inside RequestIDMiddleware (so a request ID exists in
// context) and outside everything else, so denied, unauthenticated
// and rate-limited requests are logged too — a 403 that never reaches
// a handler is still a request worth seeing.
func RequestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipAccessLog[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(r.Context()),
		)
	})
}
