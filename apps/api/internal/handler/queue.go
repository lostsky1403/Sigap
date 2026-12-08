package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/events"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/limiter"
	"github.com/sigap/sigap/apps/api/internal/router"
	"github.com/sigap/sigap/apps/api/internal/service"
)

// Handler wires the rate limiter and queue service for the generate endpoint.
// Rate limiting is now based on (phone + facility) per calendar day to protect
// against abuse even on shared/public WiFi (e.g. 1 nomor HP max 2 antrean/hari/faskes).
// This replaces the previous pure-IP limiter for the registration action.
type Handler struct {
	svc     service.QueueService
	limiter *limiter.RateLimiter
	audit   *audit.Service
}

// NewHandler creates a handler with the given dependencies.
func NewHandler(svc service.QueueService, rl *limiter.RateLimiter) *Handler {
	return &Handler{svc: svc, limiter: rl}
}

// WithAudit attaches an optional audit service. Call after NewHandler.
func (h *Handler) WithAudit(a *audit.Service) *Handler {
	h.audit = a
	return h
}

// Generate handles POST /api/v1/queues/generate
func (h *Handler) Generate(w http.ResponseWriter, r *http.Request) {
	// 1. Parse body first so we have the real identity (phone) + facility for rate limiting.
	var req GenerateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	// 2. Basic field presence check (before expensive rate limit or service call)
	if req.FacilityID == "" || req.Patient.Phone == "" {
		writeError(w, http.StatusBadRequest, "Data pasien tidak lengkap. Nomor telepon dan ID fasilitas wajib diisi.")
		return
	}

	// 2b. Canonicalise the phone FIRST (P-17), before anything keys on
	// it: the rate-limit key below and the patient upsert in the engine
	// must both see one identity per person, or "0812..." and
	// "+62 812..." would get separate daily buckets and separate
	// patient rows. An unnormalisable number is refused here with an
	// honest message, never passed on raw.
	phone, err := normalizePhone(req.Patient.Phone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 3. Per-hari per-(HP + faskes) rate limit (anti-calo / anti-spam).
	// Key includes calendar date so it naturally resets every day.
	// Limit is enforced by the limiter instance (created with NewDailyLimiter(2) in main).
	today := time.Now().UTC().Format("2006-01-02")
	identityKey := today + ":" + phone + ":" + req.FacilityID
	if !h.limiter.Allow(identityKey) {
		writeError(w, http.StatusTooManyRequests,
			"Nomor HP ini sudah mencapai batas maksimal 2 antrean per hari untuk fasilitas tersebut. Silakan coba lagi besok atau daftar di fasilitas lain.")
		return
	}

	// 4. Full validation (name is also required for a real registration)
	if req.Patient.FullName == "" {
		writeError(w, http.StatusBadRequest, "Data pasien tidak lengkap. Nama lengkap wajib diisi.")
		return
	}

	// 5. Call service (will later be the gRPC call to Rust engine).
	// The phone is already canonical (+62 form, step 2b), so the engine
	// upserts exactly one patient row for this person.
	result, err := h.svc.Generate(r.Context(), service.GenerateInput{
		FacilityID: req.FacilityID,
		Patient: service.PatientInput{
			FullName:    req.Patient.FullName,
			Phone:       phone,
			Gender:      req.Patient.Gender,
			DateOfBirth: req.Patient.DateOfBirth,
		},
	})
	if err != nil {
		if err == service.ErrValidation {
			writeError(w, http.StatusBadRequest, "Data pasien tidak lengkap. Nama lengkap, nomor telepon, dan ID fasilitas wajib diisi.")
			return
		}
		// An inactive-facility rejection is a state the walk-in citizen
		// can understand, not a server failure: answer 409 with an
		// honest message, like the two check-in handlers do (P-15).
		// Previously this fell through to the generic 500 below.
		if errors.Is(err, service.ErrFacilityInactive) {
			slog.Warn("queue generation refused: facility inactive",
				"facility_id", req.FacilityID, "err", err.Error())
			writeError(w, http.StatusConflict, "Fasilitas tidak aktif. Nomor antrean tidak dapat dibuat untuk fasilitas ini.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Terjadi kesalahan sistem. Silakan coba lagi atau hubungi petugas.")
		return
	}

	// 6. Success — consistent {success, data} shape
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    result,
	})

	// 7. Real-time: notify SSE subscribers that a queue state may have
	// changed. Marshal a typed struct instead of interpolating the client's
	// facilityId into a format string: a quote or newline in that field could
	// otherwise produce malformed JSON or inject an extra SSE frame. json.Marshal
	// escapes it, so the published payload is always one valid JSON object.
	frame, err := json.Marshal(struct {
		FacilityID string `json:"facility_id"`
		Action     string `json:"action"`
	}{FacilityID: req.FacilityID, Action: "queue_created"})
	if err == nil {
		events.Bus.Publish(string(frame))
	}

	// 8. Audit: log successful queue generation with privacy-safe metadata.
	// SanitizeMetadata ensures no patient PII leaks into the audit trail.
	actor := identity.ActorFromContext(r.Context())
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       "queue.generate",
		ResourceType: "queue",
		ResourceID:   result.TicketID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		FacilityID:   req.FacilityID,
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"facility_id": req.FacilityID,
			"status":      result.Status,
		}),
	})
}

// GenerateRequest is the JSON body expected by the endpoint.
type GenerateRequest struct {
	FacilityID string `json:"facilityId"`
	Patient    struct {
		FullName    string `json:"fullName"`
		Phone       string `json:"phone"`
		Gender      string `json:"gender,omitempty"`
		DateOfBirth string `json:"dateOfBirth,omitempty"`
	} `json:"patient"`
}

// clientIP extracts a usable client identifier for rate limiting.
// Uses the sanitized IP from TrustedProxy middleware context;
// falls back to RemoteAddr if the middleware has not run.
func clientIP(r *http.Request) string {
	return router.ClientIPFromContext(r)
}

// writeError writes the standard error envelope with Indonesian user message.
// It flushes the response immediately: handlers log an audit event after
// writing the response but before returning, and net/http buffers a small
// response until the handler returns. A slow audit insert (pool
// contention) must not delay the already-computed answer past the
// client's patience — the "menggantung" the browser test saw on
// deactivate/delete (DEFECT 3). The mutation has already committed by
// then; the audit write is best-effort and must not hold the response
// hostage. No handler writes to the response after calling this.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false,
		"error":   msg,
	})
	flushResponse(w)
}

// writeJSON is a small helper for success responses. It flushes for the
// same reason as writeError: see above.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
	flushResponse(w)
}

// flushResponse sends any buffered response bytes to the client. It is a
// no-op when the writer does not support flushing (e.g. a test recorder
// without a Flusher, or a middleware that does not forward it).
func flushResponse(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
