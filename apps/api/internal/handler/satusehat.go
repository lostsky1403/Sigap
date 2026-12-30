package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/satusehatsync"
)

// SatusehatHandler is the admin surface for the Fase 4 wiring:
//
//	PUT  /api/v1/admin/patients/{id}/external-identifiers
//	     record/replace a sealed NIK or Nomor IHS
//	     (patient.identifier.manage at the named facility)
//	GET  /api/v1/admin/patients/{id}/external-identifiers
//	     identifier statuses, never values (same permission)
//	GET  /api/v1/admin/satusehat/sync
//	     per-visit Encounter sync status (satusehat.sync.read,
//	     intersected with the facilities that grant it)
//
// Flag contract: the routes are registered whenever the DB is up,
// but while SIGAP_SATUSEHAT_ENABLED is off the service is nil and
// every route answers 503 with an honest message — the same posture
// as the seal checkpoint endpoints without a database. The route
// policies still run first (RequirePermission), so an actor without
// the permission gets 403 either way and learns nothing about the
// flag. Flag off also means the configuration file was never read,
// no sync row is enqueued, and no worker runs: zero behaviour change
// beyond these three honest 503s.
type SatusehatHandler struct {
	pool          *pgxpool.Pool
	audit         *audit.Service
	sync          *satusehatsync.Service // nil while the flag is off
	scopeResolver auth.FacilityScope
	grantResolver auth.FacilityGrantResolver
}

// NewSatusehatHandler constructs the handler. sync may be nil (flag
// off); pool may be nil in routing tests.
func NewSatusehatHandler(pool *pgxpool.Pool, sync *satusehatsync.Service) *SatusehatHandler {
	return &SatusehatHandler{pool: pool, sync: sync}
}

func (h *SatusehatHandler) WithAudit(a *audit.Service) *SatusehatHandler {
	h.audit = a
	return h
}

// WithFacilityScopeResolver mirrors AdminHandler: the DB-backed
// resolver also wires live grant provenance.
func (h *SatusehatHandler) WithFacilityScopeResolver(r auth.FacilityScope) *SatusehatHandler {
	h.scopeResolver = r
	if _, ok := r.(auth.DBFacilityScopeMarker); ok && h.pool != nil {
		h.grantResolver = auth.NewDBFacilityGrantResolver(h.pool)
	}
	return h
}

func (h *SatusehatHandler) enabled(w http.ResponseWriter) bool {
	if h.sync == nil {
		writeError(w, http.StatusServiceUnavailable,
			"Integrasi SATUSEHAT belum diaktifkan di server ini.")
		return false
	}
	if h.pool == nil {
		writeError(w, http.StatusServiceUnavailable,
			"Layanan sedang bermasalah. Coba lagi nanti.")
		return false
	}
	return true
}

// PatientsRouter dispatches the patient external-identifier routes.
func (h *SatusehatHandler) PatientsRouter(w http.ResponseWriter, r *http.Request) {
	patientID, ok := parsePatientIdentifierPath(r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, "Rute tidak ditemukan.")
		return
	}
	switch r.Method {
	case http.MethodPut:
		h.RecordExternalIdentifier(w, r, patientID)
	case http.MethodGet:
		h.ListExternalIdentifiers(w, r, patientID)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// SyncRouter dispatches the sync status routes.
func (h *SatusehatHandler) SyncRouter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/satusehat/sync" {
		writeError(w, http.StatusNotFound, "Rute tidak ditemukan.")
		return
	}
	h.ListSyncStatuses(w, r)
}

func parsePatientIdentifierPath(path string) (string, bool) {
	const prefix = "/api/v1/admin/patients/"
	const suffix = "/external-identifiers"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if _, err := uuid.Parse(id); err != nil {
		return "", false
	}
	return id, true
}

type recordIdentifierRequest struct {
	FacilityID string `json:"facility_id"`
	System     string `json:"system"`
	Value      string `json:"value"`
}

// RecordExternalIdentifier handles
// PUT /api/v1/admin/patients/{id}/external-identifiers.
//
// The facility_id anchors authorization: patient.identifier.manage
// must be held AT that facility (the CreateAppointment pattern), so a
// grant at facility B cannot record identifiers while acting for
// facility A. The value is sealed by the service and never echoed:
// the response carries system, verification status and source only.
func (h *SatusehatHandler) RecordExternalIdentifier(w http.ResponseWriter, r *http.Request, patientID string) {
	actor := identity.ActorFromContext(r.Context())
	if !h.enabled(w) {
		return
	}
	var req recordIdentifierRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}
	facilityID, err := uuid.Parse(strings.TrimSpace(req.FacilityID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "patient.identifier.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		return
	}

	status, err := h.sync.RecordIdentifier(ctx, satusehatsync.RecordIdentifierInput{
		PatientID:  patientID,
		FacilityID: facilityID.String(),
		System:     strings.TrimSpace(req.System),
		Value:      req.Value,
		ActorType:  string(actor.Type),
		ActorID:    actor.AuditUserID(),
		RequestID:  identity.RequestIDFromContext(r.Context()),
	})
	if err != nil {
		switch {
		case errors.Is(err, satusehatsync.ErrInvalidIdentifier):
			// The message names the shape problem only; it never
			// echoes the submitted value.
			writeError(w, http.StatusBadRequest, identifierValidationMessage(req.System))
		case errors.Is(err, satusehatsync.ErrIdentifierConflict):
			writeError(w, http.StatusConflict,
				"Nomor ini sudah tercatat untuk pasien lain. Periksa kembali nomor dan data pasiennya.")
		case errors.Is(err, satusehatsync.ErrPatientNotFound):
			writeError(w, http.StatusNotFound, "Pasien tidak ditemukan.")
		default:
			slog.Error("record external identifier failed", "err", err)
			writeError(w, http.StatusInternalServerError, "Gagal mencatat nomor identitas pasien.")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    status,
	})
}

func identifierValidationMessage(system string) string {
	switch strings.TrimSpace(system) {
	case "nik":
		return "NIK harus tepat 16 digit angka."
	case "ihs_number":
		return "Nomor IHS harus 6-32 karakter huruf/angka."
	default:
		return "Jenis nomor tidak dikenal. Gunakan nik atau ihs_number."
	}
}

// ListExternalIdentifiers handles
// GET /api/v1/admin/patients/{id}/external-identifiers?facility_id=…
// Statuses only; the sealed values are never decrypted on a read.
func (h *SatusehatHandler) ListExternalIdentifiers(w http.ResponseWriter, r *http.Request, patientID string) {
	actor := identity.ActorFromContext(r.Context())
	if !h.enabled(w) {
		return
	}
	facilityID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("facility_id")))
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "patient.identifier.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		return
	}
	statuses, err := h.sync.IdentifierStatuses(ctx, patientID)
	if err != nil {
		if errors.Is(err, satusehatsync.ErrPatientNotFound) {
			writeError(w, http.StatusNotFound, "Pasien tidak ditemukan.")
			return
		}
		slog.Error("list external identifiers failed", "err", err)
		writeError(w, http.StatusInternalServerError, "Gagal mengambil status nomor identitas pasien.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    statuses,
	})
}

// ListSyncStatuses handles GET /api/v1/admin/satusehat/sync with
// optional ?status= and ?facility_id= filters. The list is
// intersected with the facilities where satusehat.sync.read is
// actually granted (the ListAppointments read-set pattern), never
// scope alone.
func (h *SatusehatHandler) ListSyncStatuses(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if !h.enabled(w) {
		return
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	switch statusFilter {
	case "", satusehatsync.StatusPending, satusehatsync.StatusSent,
		satusehatsync.StatusAwaitingDiagnosis, satusehatsync.StatusFailed,
		satusehatsync.StatusSkipped:
	default:
		writeError(w, http.StatusBadRequest, "Filter status sinkronisasi tidak dikenal.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	live, err := auth.ActorWithLiveGrants(ctx, actor, h.grantResolver)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil status sinkronisasi.")
		return
	}
	scope := auth.FacilityScopeForActor(ctx, live, h.scopeResolver)
	readSet := auth.AuthorizedFacilityIDsForPermission(live, scope, "satusehat.sync.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []satusehatsync.SyncStatus{},
		})
		return
	}
	facilityIDs := make([]string, 0, len(readSet.IDs))
	for _, id := range readSet.IDs {
		facilityIDs = append(facilityIDs, id.String())
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("facility_id")); raw != "" {
		facilityID, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
			return
		}
		if !readSet.Unrestricted {
			allowed := false
			for _, id := range readSet.IDs {
				if id == facilityID {
					allowed = true
				}
			}
			if !allowed {
				writeJSON(w, http.StatusOK, map[string]any{
					"success": true,
					"data":    []satusehatsync.SyncStatus{},
				})
				return
			}
		}
		facilityIDs = []string{facilityID.String()}
		readSet.Unrestricted = false
	}
	rows, err := h.sync.ListSyncStatuses(ctx, facilityIDs, readSet.Unrestricted, statusFilter, 100)
	if err != nil {
		slog.Error("list satusehat sync statuses failed", "err", err)
		writeError(w, http.StatusInternalServerError, "Gagal mengambil status sinkronisasi.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    rows,
	})
}
