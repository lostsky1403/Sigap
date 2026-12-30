package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/events"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/notification"
	"github.com/sigap/sigap/apps/api/internal/satusehatsync"
	"github.com/sigap/sigap/apps/api/internal/service"
)

// AdminHandler handles administration endpoints gated by the RBAC permission
// system. All operations are logged via the audit service with privacy-safe
// metadata (no patient data, no PII).
type AdminHandler struct {
	pool          *pgxpool.Pool
	audit         *audit.Service
	scopeResolver auth.FacilityScope
	grantResolver auth.FacilityGrantResolver
	orgScope      auth.OrganizationScope
	queueSvc      service.QueueService
	// satusehatSync is non-nil only while SIGAP_SATUSEHAT_ENABLED is
	// on. Nil means completed visits enqueue nothing: flag off is
	// zero behaviour change, by construction.
	satusehatSync *satusehatsync.Service
}

// NewAdminHandler creates an admin handler backed by a pgx pool.
func NewAdminHandler(pool *pgxpool.Pool) *AdminHandler {
	return &AdminHandler{pool: pool}
}

// WithAudit attaches an optional audit service for access logging.
func (h *AdminHandler) WithAudit(a *audit.Service) *AdminHandler {
	h.audit = a
	return h
}

// WithQueueService attaches the queue engine service used to mint a queue
// ticket when a desk clerk checks a patient in at the counter. Mirrors
// BookingHandler.WithQueueService.
func (h *AdminHandler) WithQueueService(s service.QueueService) *AdminHandler {
	h.queueSvc = s
	return h
}

// WithSatusehatSync attaches the SATUSEHAT sync service so completed
// visits enqueue an Encounter sync row. main calls this only when
// SIGAP_SATUSEHAT_ENABLED is on; leaving it unset keeps the queue and
// appointment completion paths byte-for-byte as they were.
func (h *AdminHandler) WithSatusehatSync(s *satusehatsync.Service) *AdminHandler {
	h.satusehatSync = s
	return h
}

// enqueueSatusehatTicket / enqueueSatusehatAppointment are the
// completion hooks. Best-effort: the visit has already committed, so
// an enqueue failure is logged, never surfaced to the operator as a
// failed completion. A missing precondition is not an error here —
// the service records a skipped row naming the reason.
func (h *AdminHandler) enqueueSatusehatTicket(ctx context.Context, ticketID string) {
	if h.satusehatSync == nil {
		return
	}
	if err := h.satusehatSync.EnqueueCompletedTicket(ctx, ticketID); err != nil {
		slog.Warn("satusehat sync enqueue failed", "queue_ticket_id", ticketID, "err", err)
	}
}

func (h *AdminHandler) enqueueSatusehatAppointment(ctx context.Context, appointmentID string) {
	if h.satusehatSync == nil {
		return
	}
	if err := h.satusehatSync.EnqueueCompletedAppointment(ctx, appointmentID); err != nil {
		slog.Warn("satusehat sync enqueue failed", "appointment_id", appointmentID, "err", err)
	}
}

// WithFacilityScopeResolver attaches the facility scope resolver. When nil,
// non-dev requests fail closed; callers must wire the resolver in production.
func (h *AdminHandler) WithFacilityScopeResolver(r auth.FacilityScope) *AdminHandler {
	h.scopeResolver = r
	// Provenance must be as live as scope. When the scope resolver is the
	// production DB-backed one, wire the matching live grant resolver so
	// facility-scoped read authorization observes role grants and revocations
	// immediately instead of a stale authentication-time snapshot.
	if _, ok := r.(auth.DBFacilityScopeMarker); ok {
		h.grantResolver = auth.NewDBFacilityGrantResolver(h.pool)
		// The org axis is as live as the facility axis; wire it from the same
		// DB-backed marker so production (NewDBFacilityScope) gets org scope
		// without a second wiring step in main.go.
		if h.orgScope == nil {
			h.orgScope = auth.NewDBOrganizationScope(h.pool)
		}
	}
	return h
}

// WithOrganizationScopeResolver attaches the organization scope resolver used
// by the org directory/overview handlers. When nil, non-dev org reads fail
// closed.
func (h *AdminHandler) WithOrganizationScopeResolver(r auth.OrganizationScope) *AdminHandler {
	h.orgScope = r
	return h
}

// WithFacilityGrantResolver attaches a live facility grant resolver. When nil,
// read authorization falls back to the actor's authentication-time grants,
// which is correct but not immediate. Callers should wire it in production.
func (h *AdminHandler) WithFacilityGrantResolver(r auth.FacilityGrantResolver) *AdminHandler {
	h.grantResolver = r
	return h
}

// --- Facility response types ---

type facilityResponse struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Address       string `json:"address"`
	Kecamatan     string `json:"kecamatan"`
	KabupatenKota string `json:"kabupaten_kota"`
	Provinsi      string `json:"provinsi"`
	Phone         string `json:"phone"`
	TotalBeds     int    `json:"total_beds"`
	AvailableBeds int    `json:"available_beds"`
	IsActive      bool   `json:"is_active"`
	ShortCode     string `json:"short_code"`
	// Latitude/Longitude are nil when the facility has no coordinates (it
	// then cannot appear in /facilities/nearby). IsDemo marks demo/synthetic
	// rows: the public catalog and /facilities/nearby exclude them by
	// default, and operators onboard real facilities with is_demo = false.
	Latitude  *float64   `json:"latitude,omitempty"`
	Longitude *float64   `json:"longitude,omitempty"`
	IsDemo    bool       `json:"is_demo"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// BedsUpdatedAt is facilities.last_updated: the moment the bed counts
	// were last changed. It is the only honest freshness signal for the
	// numbers — updated_at moves on any edit (name, phone, ...), so it
	// cannot say when the beds themselves changed.
	BedsUpdatedAt *time.Time `json:"beds_updated_at,omitempty"`
}

// CreateFacilityRequest is the JSON body for facility creation.
type CreateFacilityRequest struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	Address       string   `json:"address"`
	Kecamatan     string   `json:"kecamatan"`
	KabupatenKota string   `json:"kabupaten_kota"`
	Provinsi      string   `json:"provinsi"`
	Phone         string   `json:"phone"`
	TotalBeds     int      `json:"total_beds"`
	AvailableBeds int      `json:"available_beds"`
	ShortCode     string   `json:"short_code"`
	Latitude      *float64 `json:"latitude,omitempty"`
	Longitude     *float64 `json:"longitude,omitempty"`
	IsDemo        *bool    `json:"is_demo,omitempty"`
}

// UpdateFacilityRequest is the JSON body for facility updates.
type UpdateFacilityRequest struct {
	Name          *string  `json:"name,omitempty"`
	Type          *string  `json:"type,omitempty"`
	Address       *string  `json:"address,omitempty"`
	Kecamatan     *string  `json:"kecamatan,omitempty"`
	KabupatenKota *string  `json:"kabupaten_kota,omitempty"`
	Provinsi      *string  `json:"provinsi,omitempty"`
	Phone         *string  `json:"phone,omitempty"`
	TotalBeds     *int     `json:"total_beds,omitempty"`
	AvailableBeds *int     `json:"available_beds,omitempty"`
	ShortCode     *string  `json:"short_code,omitempty"`
	Latitude      *float64 `json:"latitude,omitempty"`
	Longitude     *float64 `json:"longitude,omitempty"`
	IsDemo        *bool    `json:"is_demo,omitempty"`
}

// --- Facility handlers ---

// beginFacilityRead performs phase one of a facility-scoped detail read.
//
// It resolves the actor's scope, intersects it with LIVE permission provenance,
// and reports whether the actor is authorized for the permission at ANY
// facility. When it is not, the handler must return 404 immediately WITHOUT
// querying the resource. That ordering is deliberate and load-bearing:
//
//   - it preserves the fail-closed contract that an actor with no authorized
//     facility never reaches the resource row at all; and
//   - it keeps the existence of an out-of-provenance row unobservable, because
//     no lookup is issued for it.
//
// Phase two (see the call sites) resolves the stored facility_id and applies
// auth.AuthorizeFacilityRead at that exact facility, which is what stops a
// permission granted at one facility from authorizing a read at another.
//
// The returned actor carries the refreshed grants, so the phase-two decision
// uses the same live provenance rather than the request snapshot.
func (h *AdminHandler) beginFacilityRead(r *http.Request, actor identity.Actor, permission string) (identity.Actor, auth.FacilityScopeResult, auth.FacilityReadSet, bool) {
	live, err := auth.ActorWithLiveGrants(r.Context(), actor, h.grantResolver)
	if err != nil {
		scope := auth.FacilityScopeResult{Err: err}
		return actor, scope, auth.FacilityReadSet{Err: err}, false
	}
	scope := auth.FacilityScopeForActor(r.Context(), live, h.scopeResolver)
	readSet := auth.AuthorizedFacilityIDsForPermission(live, scope, permission)
	return live, scope, readSet, readSet.Err == nil && readSet.HasFacilities()
}

// listFacilityReadSet resolves the authorized facility set for a facility-scoped
// LIST read using live provenance, mirroring beginFacilityRead for lists.
//
// Lists must never filter on scope.IDs alone: that union is what leaked
// cross-facility rows whenever a permission was granted at one facility and the
// actor's scope spanned several.
func (h *AdminHandler) listFacilityReadSet(r *http.Request, actor identity.Actor, permission string) (auth.FacilityReadSet, error) {
	live, err := auth.ActorWithLiveGrants(r.Context(), actor, h.grantResolver)
	if err != nil {
		return auth.FacilityReadSet{Err: err}, err
	}
	scope := auth.FacilityScopeForActor(r.Context(), live, h.scopeResolver)
	return auth.AuthorizedFacilityIDsForPermission(live, scope, permission), nil
}

// ListFacilities handles GET /api/v1/admin/facilities.
//
// Two independent gates apply. The route-level facility.read check is COARSE:
// it only asks "does this actor hold facility.read anywhere?". This handler
// then narrows to the facilities where facility.read is actually GRANTED, so a
// facility.read granted at facility A cannot be used to enumerate facility B.
func (h *AdminHandler) ListFacilities(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	readSet, _ := h.listFacilityReadSet(r, actor, "facility.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for facility.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []facilityResponse{},
		})
		h.logAccess(r, actor, "facility.list", status, detail, "")
		return
	}

	var rows pgx.Rows
	var err error
	if readSet.Unrestricted {
		rows, err = h.pool.Query(ctx,
			`SELECT id, name, type, kecamatan, kabupaten_kota, provinsi,
				phone, total_beds, available_beds, is_active, short_code,
				latitude, longitude, is_demo, last_updated
			 FROM facilities ORDER BY name`)
	} else {
		rows, err = h.pool.Query(ctx,
			`SELECT id, name, type, kecamatan, kabupaten_kota, provinsi,
				phone, total_beds, available_beds, is_active, short_code,
				latitude, longitude, is_demo, last_updated
			 FROM facilities
			 WHERE id = ANY($1)
			 ORDER BY name`, readSet.IDs)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data fasilitas.")
		h.logAccess(r, actor, "facility.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	var results []facilityResponse
	for rows.Next() {
		var f facilityResponse
		if err := rows.Scan(&f.ID, &f.Name, &f.Type, &f.Kecamatan, &f.KabupatenKota,
			&f.Provinsi, &f.Phone, &f.TotalBeds, &f.AvailableBeds, &f.IsActive, &f.ShortCode,
			&f.Latitude, &f.Longitude, &f.IsDemo, &f.BedsUpdatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data fasilitas.")
			h.logAccess(r, actor, "facility.list", "error", err.Error(), "")
			return
		}
		results = append(results, f)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logAccess(r, actor, "facility.list", "ok", fmt.Sprintf("count=%d", len(results)), "")
}

// GetFacility handles GET /api/v1/admin/facilities/{id}.
//
// The route-level facility.read check is COARSE (it asks only whether the key
// exists anywhere). The resource decision below authorizes facility.read AT
// the target facility itself, so facility.read granted at facility A does not
// authorize reading facility B. An unauthorized or out-of-scope target returns
// 404 so existence is not leaked.
func (h *AdminHandler) GetFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractFacilityID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.get", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// A facility IS its own facility scope, so the stored target id is both
	// the lookup key and the facility the permission must be held at.
	target, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.get", "error", "invalid id", "")
		return
	}

	// A facility IS its own facility scope, so the target id is both the lookup
	// key and the facility the permission must be held at. Authorization runs
	// before any query, so an unauthorized target is never read from the DB.
	liveActor, scope, _, authorized := h.beginFacilityRead(r, actor, "facility.read")
	if !authorized {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.get", "not_found", "no facility.read facility authorized", id)
		return
	}
	if decision := auth.AuthorizeFacilityRead(liveActor, scope, "facility.read", &target); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.get", "not_found", decision.Reason, id)
		return
	}

	var f facilityResponse
	err = h.pool.QueryRow(ctx,
		`SELECT id, name, type, address, kecamatan, kabupaten_kota, provinsi,
			phone, total_beds, available_beds, is_active, short_code,
			latitude, longitude, is_demo, created_at, updated_at, last_updated
		 FROM facilities WHERE id = $1`, id).
		Scan(&f.ID, &f.Name, &f.Type, &f.Address, &f.Kecamatan, &f.KabupatenKota,
			&f.Provinsi, &f.Phone, &f.TotalBeds, &f.AvailableBeds, &f.IsActive,
			&f.ShortCode, &f.Latitude, &f.Longitude, &f.IsDemo, &f.CreatedAt, &f.UpdatedAt,
			&f.BedsUpdatedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
			h.logAccess(r, actor, "facility.get", "not_found", id, id)
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data fasilitas.")
		h.logAccess(r, actor, "facility.get", "error", err.Error(), id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    f,
	})
	h.logAccess(r, actor, "facility.get", "ok", id, id)
}

// CreateFacility handles POST /api/v1/admin/facilities.
// Requires facility.manage permission.
func (h *AdminHandler) CreateFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	var req CreateFacilityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logAccess(r, actor, "facility.created", "error", "invalid json", "")
		return
	}
	if err := validateCreateFacility(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logAccess(r, actor, "facility.created", "validation_error", err.Error(), "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || !scope.Unrestricted {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.created", "error", detail, "")
		return
	}

	// is_demo defaults to false (a real facility). An explicit NULL must
	// never reach the NOT NULL column, so dereference with a false default.
	isDemo := false
	if req.IsDemo != nil {
		isDemo = *req.IsDemo
	}

	var id string
	err := h.pool.QueryRow(ctx,
		`INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi,
			phone, total_beds, available_beds, short_code, latitude, longitude, is_demo)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		 RETURNING id`,
		req.Name, req.Type, req.Address, req.Kecamatan, req.KabupatenKota, req.Provinsi,
		req.Phone, req.TotalBeds, req.AvailableBeds, req.ShortCode,
		req.Latitude, req.Longitude, isDemo,
	).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membuat fasilitas.")
		h.logAccess(r, actor, "facility.created", "error", err.Error(), "")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	h.logAccess(r, actor, "facility.created", "ok", id, id)
}

// UpdateFacility handles PATCH /api/v1/admin/facilities/{id}.
// Requires facility.manage permission.
func (h *AdminHandler) UpdateFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractFacilityID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.updated", "error", "missing id", "")
		return
	}

	var req UpdateFacilityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logAccess(r, actor, "facility.updated", "error", "invalid json", id)
		return
	}
	if err := validateUpdateFacility(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logAccess(r, actor, "facility.updated", "validation_error", err.Error(), id)
		return
	}

	// Build dynamic SET clauses so nil fields are untouched.
	var setClauses []string
	var args []any
	argIdx := 1

	if req.Name != nil {
		setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
		args = append(args, *req.Name)
		argIdx++
	}
	if req.Type != nil {
		setClauses = append(setClauses, fmt.Sprintf("type = $%d", argIdx))
		args = append(args, *req.Type)
		argIdx++
	}
	if req.Address != nil {
		setClauses = append(setClauses, fmt.Sprintf("address = $%d", argIdx))
		args = append(args, *req.Address)
		argIdx++
	}
	if req.Kecamatan != nil {
		setClauses = append(setClauses, fmt.Sprintf("kecamatan = $%d", argIdx))
		args = append(args, *req.Kecamatan)
		argIdx++
	}
	if req.KabupatenKota != nil {
		setClauses = append(setClauses, fmt.Sprintf("kabupaten_kota = $%d", argIdx))
		args = append(args, *req.KabupatenKota)
		argIdx++
	}
	if req.Provinsi != nil {
		setClauses = append(setClauses, fmt.Sprintf("provinsi = $%d", argIdx))
		args = append(args, *req.Provinsi)
		argIdx++
	}
	if req.Phone != nil {
		setClauses = append(setClauses, fmt.Sprintf("phone = $%d", argIdx))
		args = append(args, *req.Phone)
		argIdx++
	}
	// bedsChanged tracks whether this PATCH touches the bed counts. Only
	// then does last_updated move: it stamps the beds, not the row, so a
	// name or phone edit must not make stale bed numbers look fresh.
	bedsChanged := false
	if req.TotalBeds != nil {
		setClauses = append(setClauses, fmt.Sprintf("total_beds = $%d", argIdx))
		args = append(args, *req.TotalBeds)
		argIdx++
		bedsChanged = true
	}
	if req.AvailableBeds != nil {
		setClauses = append(setClauses, fmt.Sprintf("available_beds = $%d", argIdx))
		args = append(args, *req.AvailableBeds)
		argIdx++
		bedsChanged = true
	}
	if req.ShortCode != nil {
		setClauses = append(setClauses, fmt.Sprintf("short_code = $%d", argIdx))
		args = append(args, *req.ShortCode)
		argIdx++
	}
	if req.Latitude != nil {
		setClauses = append(setClauses, fmt.Sprintf("latitude = $%d", argIdx))
		args = append(args, *req.Latitude)
		argIdx++
	}
	if req.Longitude != nil {
		setClauses = append(setClauses, fmt.Sprintf("longitude = $%d", argIdx))
		args = append(args, *req.Longitude)
		argIdx++
	}
	if req.IsDemo != nil {
		setClauses = append(setClauses, fmt.Sprintf("is_demo = $%d", argIdx))
		args = append(args, *req.IsDemo)
		argIdx++
	}

	if len(setClauses) == 0 {
		writeError(w, http.StatusBadRequest, "Tidak ada data yang diubah.")
		h.logAccess(r, actor, "facility.updated", "error", "no fields", id)
		return
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	if bedsChanged {
		setClauses = append(setClauses, "last_updated = NOW()")
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.updated", "error", detail, id)
		return
	}

	targetFacility, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.updated", "error", "invalid facility id", id)
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "facility.manage", targetFacility); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.updated", "not_found", decision.Reason, id)
		return
	}

	query := fmt.Sprintf("UPDATE facilities SET %s WHERE id = $%d", strings.Join(setClauses, ", "), argIdx)
	args = append(args, id)
	if !scope.Unrestricted {
		query += fmt.Sprintf(" AND id = ANY($%d)", argIdx+1)
		args = append(args, scope.IDs)
	}

	res, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui fasilitas.")
		h.logAccess(r, actor, "facility.updated", "error", err.Error(), id)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.updated", "not_found", id, id)
		return
	}

	// A bed change is broadcast so the admin facilities page — the one
	// surface that shows bed counts — updates without a manual refresh.
	// The payload is re-read from the row, so subscribers receive exactly
	// what the database holds (including the last_updated just written).
	// A publish failure must never turn a successful update into an error:
	// the row is already committed, so a missed broadcast is at worst a
	// stale screen until the next manual refresh.
	if bedsChanged {
		h.publishBedUpdated(ctx, id)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	h.logAccess(r, actor, "facility.updated", "ok", id, id)
}

// publishBedUpdated re-reads a facility's bed counts and stamp, then
// broadcasts them on the SSE hub. Silent on any failure: the update has
// already succeeded, and a re-read or broadcast error must not rewrite
// the response.
func (h *AdminHandler) publishBedUpdated(ctx context.Context, facilityID string) {
	var availableBeds, totalBeds int
	var lastUpdated time.Time
	if err := h.pool.QueryRow(ctx,
		`SELECT available_beds, total_beds, last_updated FROM facilities WHERE id = $1`,
		facilityID).Scan(&availableBeds, &totalBeds, &lastUpdated); err != nil {
		return
	}
	events.Bus.PublishBedUpdated(facilityID, availableBeds, totalBeds, lastUpdated)
}

// DeactivateFacility handles PATCH /api/v1/admin/facilities/{id}/deactivate.
// Requires facility.manage permission. Soft-delete: sets is_active=false.
func (h *AdminHandler) DeactivateFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractFacilityID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.deactivated", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deactivated", "error", detail, id)
		return
	}

	targetFacility, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.deactivated", "error", "invalid facility id", id)
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "facility.manage", targetFacility); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deactivated", "not_found", decision.Reason, id)
		return
	}

	query := `UPDATE facilities SET is_active = false, updated_at = NOW() WHERE id = $1`
	args := []any{id}
	if !scope.Unrestricted {
		query += " AND id = ANY($2)"
		args = append(args, scope.IDs)
	}

	res, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal menonaktifkan fasilitas.")
		h.logAccess(r, actor, "facility.deactivated", "error", err.Error(), id)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deactivated", "not_found", id, id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id, "is_active": "false"},
	})
	h.logAccess(r, actor, "facility.deactivated", "ok", id, id)
}

// ReactivateFacility handles PATCH /api/v1/admin/facilities/{id}/reactivate.
// Requires facility.manage permission. The reverse of DeactivateFacility:
// sets is_active=true.
//
// P-15: deactivation is no longer one-way. An operator who deactivated a
// facility by mistake — or a clinic that reopens — can undo it from the
// same table, instead of the row being stranded inactive forever. The
// reactivation itself is idempotent: reactivating an already-active
// facility answers 200 with the state as it stands, mirroring
// DeactivateFacility on an already-inactive one.
func (h *AdminHandler) ReactivateFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractFacilityID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.reactivated", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.reactivated", "error", detail, id)
		return
	}

	targetFacility, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.reactivated", "error", "invalid facility id", id)
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "facility.manage", targetFacility); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.reactivated", "not_found", decision.Reason, id)
		return
	}

	query := `UPDATE facilities SET is_active = true, updated_at = NOW() WHERE id = $1`
	args := []any{id}
	if !scope.Unrestricted {
		query += " AND id = ANY($2)"
		args = append(args, scope.IDs)
	}

	res, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengaktifkan kembali fasilitas.")
		h.logAccess(r, actor, "facility.reactivated", "error", err.Error(), id)
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.reactivated", "not_found", id, id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id, "is_active": "true"},
	})
	h.logAccess(r, actor, "facility.reactivated", "ok", id, id)
}

// facilityChildCounts is one count per table that references facilities
// AND blocks a delete. Only tables whose rows would be destroyed — or
// left meaningless — by the delete are counted:
//
//   - appointments, queue_tickets, practitioner_schedules, service_units,
//     practitioners, medical_records: patient history and the operational
//     records it hangs from. Their foreign keys are ON DELETE CASCADE
//     (appointments, schedules, units, practitioners) or
//     RESTRICT (queue_tickets, medical_records); counting them is what
//     stops the delete from silently destroying patient history or
//     failing on a RESTRICT key.
//   - user_roles, but only live grants (status='active' AND
//     deleted_at IS NULL — the same predicate facility-scope resolution
//     uses, migration 0009). A revoked or soft-deleted grant is a dead
//     assignment, not live staff access; cascade-deleting it loses
//     nothing. A live grant blocks because deleting would silently
//     revoke a staff member's access to the facility.
//
// Deliberately NOT counted, even though they reference facilities:
//
//   - audit_events: append-only history whose FK is ON DELETE SET NULL
//     (migration 0004). Deleting the facility detaches the rows; the
//     rows and their hash chain survive intact. Counting them made
//     DELETE refuse every facility that ever existed — every facility
//     carries its own facility.created row — and each refused attempt
//     logged one more audit row, so the count only grew (DEFECT 3).
//   - notification_outbox: delivery records whose FK is also ON DELETE
//     SET NULL (migration 0006). The rows survive the delete; the
//     facility link is context, not data that needs the facility.
//   - daily_queue_counters: derived sequence state (last_number per
//     day), written in the same transaction as the queue ticket it
//     counts (queue-engine). It carries no patient data and is
//     regenerable; the tickets themselves already block via
//     queue_tickets.
type facilityChildCounts struct {
	appointments, queueTickets, schedules, serviceUnits, practitioners,
	medicalRecords, roleGrants int
}

// describeBlockingChildren names, in Indonesian, the child data that blocks
// a facility delete. Empty means nothing blocks it.
func describeBlockingChildren(c facilityChildCounts) string {
	parts := []string{}
	add := func(n int, singular, plural string) {
		if n <= 0 {
			return
		}
		if n == 1 {
			parts = append(parts, fmt.Sprintf("1 %s", singular))
		} else {
			parts = append(parts, fmt.Sprintf("%d %s", n, plural))
		}
	}
	add(c.appointments, "janji temu", "janji temu")
	add(c.queueTickets, "tiket antrean", "tiket antrean")
	add(c.schedules, "jadwal", "jadwal")
	add(c.serviceUnits, "unit layanan", "unit layanan")
	add(c.practitioners, "praktisi", "praktisi")
	add(c.medicalRecords, "rekam medis", "rekam medis")
	add(c.roleGrants, "penugasan peran aktif", "penugasan peran aktif")
	if len(parts) == 0 {
		return ""
	}
	return "masih memiliki " + strings.Join(parts, ", ")
}

// DeleteFacility handles DELETE /api/v1/admin/facilities/{id}.
// Requires facility.manage permission. The delete is guarded, never
// cascading: a facility with live child data is refused with 409 and a
// message naming what blocks it, directing the operator to deactivate
// instead. Only a facility with no blocking children can be deleted —
// the "created by mistake" case. Audit history, notification records,
// daily counters and revoked role grants do NOT block: they survive the
// delete (ON DELETE SET NULL) or carry no record worth preserving; see
// facilityChildCounts.
//
// A raw DELETE would be unsafe here in two opposite ways at once: the
// ON DELETE RESTRICT keys (queue_tickets, medical_records) would fail
// the statement, while the ON DELETE CASCADE keys (appointments,
// practitioner_schedules, service_units, practitioners, live role
// grants) would silently destroy patient history. The guard below
// refuses before either can happen.
//
// The count and the delete run in one transaction with the facility row
// locked FOR UPDATE: without the lock, a booking created between the
// count and the delete would be silently cascade-deleted by those same
// foreign keys. The lock waits for any concurrent child insert to settle,
// and the counts then see its rows.
//
// The transaction is always ended BEFORE any audit logging or response
// write that follows it (DEFECT 3): logAccess inserts an audit_events
// row whose facility_id FK takes a FOR KEY SHARE lock on this same
// facility row, which conflicts with the FOR UPDATE lock the
// transaction holds. Logging while the transaction is still open
// therefore blocks until the request context is cancelled — and the
// transaction only ends when the handler returns, so the handler never
// returns. The stuck transaction also holds the row lock against every
// later DELETE/deactivate on the facility until its 10 s timeout.
func (h *AdminHandler) DeleteFacility(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractFacilityID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.deleted", "error", "missing id", "")
		return
	}

	targetFacility, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAccess(r, actor, "facility.deleted", "error", "invalid facility id", id)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deleted", "error", detail, id)
		return
	}
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "facility.manage", targetFacility); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deleted", "not_found", decision.Reason, id)
		return
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal menghapus fasilitas.")
		h.logAccess(r, actor, "facility.deleted", "error", err.Error(), id)
		return
	}
	defer tx.Rollback(ctx)

	// endTx releases the guard transaction — and with it the FOR UPDATE
	// row lock — before any audit logging or response write below. See
	// the doc comment: logging while the transaction is still open
	// self-blocks on the audit FK check. The deferred Rollback above
	// stays as a backstop for paths that return without calling endTx.
	endTx := func() { _ = tx.Rollback(ctx) }

	// Lock the facility row first: a concurrent child insert holds a
	// FOR KEY SHARE lock on it, so this waits for that transaction to
	// settle and the counts below see its rows.
	lockQuery := `SELECT id FROM facilities WHERE id = $1 FOR UPDATE`
	lockArgs := []any{id}
	if !scope.Unrestricted {
		lockQuery = `SELECT id FROM facilities WHERE id = $1 AND id = ANY($2) FOR UPDATE`
		lockArgs = append(lockArgs, scope.IDs)
	}
	var lockedID string
	if err := tx.QueryRow(ctx, lockQuery, lockArgs...).Scan(&lockedID); err != nil {
		endTx()
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
			h.logAccess(r, actor, "facility.deleted", "not_found", id, id)
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal menghapus fasilitas.")
		h.logAccess(r, actor, "facility.deleted", "error", err.Error(), id)
		return
	}

	var counts facilityChildCounts
	if err := tx.QueryRow(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM appointments WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM queue_tickets WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM practitioner_schedules WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM service_units WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM practitioners WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM medical_records WHERE facility_id = $1),
		  (SELECT COUNT(*) FROM user_roles WHERE facility_id = $1 AND status = 'active' AND deleted_at IS NULL)`,
		id).Scan(
		&counts.appointments, &counts.queueTickets, &counts.schedules,
		&counts.serviceUnits, &counts.practitioners, &counts.medicalRecords,
		&counts.roleGrants); err != nil {
		endTx()
		writeError(w, http.StatusInternalServerError, "Gagal menghapus fasilitas.")
		h.logAccess(r, actor, "facility.deleted", "error", err.Error(), id)
		return
	}
	if blocked := describeBlockingChildren(counts); blocked != "" {
		endTx()
		writeError(w, http.StatusConflict, "Fasilitas ini tidak dapat dihapus karena "+blocked+". Nonaktifkan saja bila faskes tidak lagi beroperasi.")
		h.logAccess(r, actor, "facility.deleted", "denied", blocked, id)
		return
	}

	tag, err := tx.Exec(ctx, `DELETE FROM facilities WHERE id = $1`, id)
	if err != nil {
		endTx()
		writeError(w, http.StatusInternalServerError, "Gagal menghapus fasilitas.")
		h.logAccess(r, actor, "facility.deleted", "error", err.Error(), id)
		return
	}
	if tag.RowsAffected() == 0 {
		endTx()
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		h.logAccess(r, actor, "facility.deleted", "not_found", id, id)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal menghapus fasilitas.")
		h.logAccess(r, actor, "facility.deleted", "error", err.Error(), id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	// The facility row is already gone, so the audit row cannot reference
	// it: facility_id is NULL and the id travels in the detail instead.
	// Passing the deleted id here would fail the FK and silently drop
	// the record of the delete itself.
	h.logAccess(r, actor, "facility.deleted", "ok", id, "")
}

// FacilitiesRouter dispatches facility admin requests by method and path suffix.
func (h *AdminHandler) FacilitiesRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path == "/api/v1/admin/facilities" {
			h.ListFacilities(w, r)
			return
		}
		h.GetFacility(w, r)
	case http.MethodPost:
		h.CreateFacility(w, r)
	case http.MethodPatch:
		if strings.HasSuffix(r.URL.Path, "/deactivate") {
			h.DeactivateFacility(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/reactivate") {
			h.ReactivateFacility(w, r)
			return
		}
		h.UpdateFacility(w, r)
	case http.MethodDelete:
		h.DeleteFacility(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// --- Validation helpers ---

var validFacilityTypes = map[string]bool{
	"rumah_sakit": true,
	"puskesmas":   true,
}

// shortCodeMaxLen bounds facilities.short_code.
//
// WHY THIS EXISTS. short_code is interpolated verbatim into the queue number
// that the Rust queue engine renders as "{short_code}-{NNNN}"
// (apps/queue-engine/src/engine/queue.rs), and that value reaches
// notification_outbox.body_template through the {queue_number} template
// variable. A short_code built from digits and phone separators can therefore
// produce a queue number that is indistinguishable from a phone number, and the
// notification insert is then rejected by the notification_outbox phone CHECK
// constraint — a silent, fire-and-forget failure on a normal booking.
//
// THE RULE IS THE RENDERED VALUE, NOT A DIGIT COUNT. An earlier revision capped
// the number of digits in the short_code at 2. That was safe but WRONG in the
// other direction: it rejected codes the database accepts, silently narrowing
// the product and breaking the E2E suite's own "E2E123456", whose rendered
// queue number "E2E123456-0001" is 11 characters and so does NOT match the
// second conjunct, which needs 12. Deriving a numeric bound by hand is what
// makes this class of rule wrong in one direction or the other.
//
// So validateShortCode renders the queue number the facility will actually
// produce and tests it against the SAME predicate the database enforces, via
// notification.ContainsRawPhoneDigits. The predicate is exact by construction:
// there is no bound to re-derive and no margin to get wrong.
//
// The prefix must be a letter so that a purely numeric short_code cannot exist.
const shortCodeMaxLen = 10

// queueNumberWorstCase is a worst-case counter suffix. The queue engine renders
// the counter with {:04} and caps it at DAILY_QUEUE_LIMIT = 300, so every
// counter is exactly four digits, and both conjuncts of the predicate depend
// only on how many digits are present, never on their values. Any four-digit
// counter is therefore an equally valid witness.
const queueNumberWorstCase = "-0300"

// validateShortCode enforces the facilities.short_code contract. It is applied
// on create and on update, so a facility can never be moved into an unsafe
// short_code after creation.
func validateShortCode(code string) error {
	if code == "" {
		return fmt.Errorf("Kode singkat wajib diisi.")
	}
	if len(code) > shortCodeMaxLen {
		return fmt.Errorf("Kode singkat maksimal %d karakter.", shortCodeMaxLen)
	}
	if !isASCILLetter(code[0]) {
		return fmt.Errorf("Kode singkat harus diawali huruf.")
	}
	for i := range len(code) {
		c := code[i]
		if isASCILLetter(c) || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return fmt.Errorf("Kode singkat hanya boleh berisi huruf, angka, atau tanda hubung.")
	}
	// The safety invariant, tested on the rendered value rather than re-derived.
	// See the block comment above: the database predicate is the contract, and
	// ContainsRawPhoneDigits is its Go expression.
	if notification.ContainsRawPhoneDigits(code + queueNumberWorstCase) {
		return fmt.Errorf("Kode singkat menghasilkan nomor antrean yang tidak aman; kurangi angka pada kode.")
	}
	return nil
}

// isASCILLetter reports whether c is an ASCII letter. Deliberately ASCII-only:
// a non-ASCII letter would still be safe for the digit rule, but restricting to
// ASCII keeps the rendered queue number predictable and the contract testable.
func isASCILLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func validateCreateFacility(req CreateFacilityRequest) error {
	if strings.TrimSpace(req.Name) == "" {
		return fmt.Errorf("Nama fasilitas wajib diisi.")
	}
	if !validFacilityTypes[req.Type] {
		return fmt.Errorf("Tipe fasilitas tidak valid (pilih: Rumah Sakit atau Puskesmas).")
	}
	if req.Address == "" || req.Kecamatan == "" || req.KabupatenKota == "" || req.Provinsi == "" {
		return fmt.Errorf("Alamat lengkap (jalan, kecamatan, kabupaten/kota, provinsi) wajib diisi.")
	}
	if req.TotalBeds < 0 {
		return fmt.Errorf("Total tempat tidur tidak boleh negatif.")
	}
	if req.AvailableBeds < 0 {
		return fmt.Errorf("Tempat tidur tersedia tidak boleh negatif.")
	}
	if req.AvailableBeds > req.TotalBeds {
		return fmt.Errorf("Tempat tidur tersedia tidak boleh melebihi total.")
	}
	if strings.TrimSpace(req.Phone) == "" {
		return fmt.Errorf("Nomor telepon wajib diisi.")
	}
	if strings.ContainsAny(req.Phone, "<>\"'&") {
		return fmt.Errorf("Nomor telepon mengandung karakter tidak valid.")
	}
	if err := validateShortCode(strings.TrimSpace(req.ShortCode)); err != nil {
		return err
	}
	if err := validateCoordinates(req.Latitude, req.Longitude); err != nil {
		return err
	}
	return nil
}

func validateUpdateFacility(req UpdateFacilityRequest) error {
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		return fmt.Errorf("Nama fasilitas tidak boleh kosong.")
	}
	if req.Type != nil && !validFacilityTypes[*req.Type] {
		return fmt.Errorf("Tipe fasilitas tidak valid (pilih: Rumah Sakit atau Puskesmas).")
	}
	if req.TotalBeds != nil && *req.TotalBeds < 0 {
		return fmt.Errorf("Total tempat tidur tidak boleh negatif.")
	}
	if req.AvailableBeds != nil && *req.AvailableBeds < 0 {
		return fmt.Errorf("Tempat tidur tersedia tidak boleh negatif.")
	}
	if req.TotalBeds != nil && req.AvailableBeds != nil && *req.AvailableBeds > *req.TotalBeds {
		return fmt.Errorf("Tempat tidur tersedia tidak boleh melebihi total.")
	}
	if req.Phone != nil && strings.ContainsAny(*req.Phone, "<>\"'&") {
		return fmt.Errorf("Nomor telepon mengandung karakter tidak valid.")
	}
	if req.ShortCode != nil {
		if err := validateShortCode(strings.TrimSpace(*req.ShortCode)); err != nil {
			return err
		}
	}
	if err := validateCoordinates(req.Latitude, req.Longitude); err != nil {
		return err
	}
	return nil
}

// validateCoordinates rejects out-of-range WGS84 coordinates. Both fields
// are optional; a lone latitude or longitude is accepted (the row simply
// stays out of /facilities/nearby until both are set).
func validateCoordinates(lat, lon *float64) error {
	if lat != nil && (*lat < -90 || *lat > 90) {
		return fmt.Errorf("Lintang harus di antara -90 dan 90.")
	}
	if lon != nil && (*lon < -180 || *lon > 180) {
		return fmt.Errorf("Bujur harus di antara -180 dan 180.")
	}
	return nil
}

// extractFacilityID parses the facility UUID from paths like:
//
//	/api/v1/admin/facilities/{id}
//	/api/v1/admin/facilities/{id}/deactivate
//	/api/v1/admin/facilities/{id}/reactivate
func extractFacilityID(path string) string {
	prefix := "/api/v1/admin/facilities/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	remainder = strings.TrimSuffix(remainder, "/deactivate")
	remainder = strings.TrimSuffix(remainder, "/reactivate")
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// --- Audit helpers ---

// logAccess records an audit event for admin endpoint access with privacy-safe metadata.
func (h *AdminHandler) logAccess(r *http.Request, actor identity.Actor, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "facility",
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}

// --- Queue admin types ---

type queueTicketResponse struct {
	ID              string     `json:"id"`
	FacilityID      string     `json:"facility_id"`
	QueueNumber     int        `json:"queue_number"`
	FormattedNumber string     `json:"formatted_number"`
	Status          string     `json:"status"`
	RegisteredAt    time.Time  `json:"registered_at"`
	CalledAt        *time.Time `json:"called_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

// --- Queue admin handlers ---

// serviceDayWIB is the single timezone the service day is defined in. Indonesia
// runs Asia/Jakarta (WIB) at UTC+7 with no daylight-saving transition, so a
// fixed-offset zone is exact and avoids a tzdata file dependency at boot. The
// facilities table carries no timezone column today; a future per-facility
// timezone column is the additive way to localise the day boundary per facility.
var serviceDayWIB = time.FixedZone("WIB", 7*60*60)

// serviceDayRange returns the half-open WIB service-day window [start, end)
// containing the given instant. It is the write-path analogue of resolveServiceDay
// (which resolves a date string): the allocator passes time.Now() so a freshly
// minted queue_number is counted against the WIB calendar day, matching the read
// path and closing the UTC-vs-WIB allocation divergence. No session-tz-dependent
// SQL cast is involved; the bounds are computed in Go and passed as parameters.
func serviceDayRange(instant time.Time) (start, end time.Time) {
	wib := instant.In(serviceDayWIB)
	start = time.Date(wib.Year(), wib.Month(), wib.Day(), 0, 0, 0, 0, serviceDayWIB)
	return start, start.AddDate(0, 0, 1)
}

// serviceDayDate returns the WIB calendar date (YYYY-MM-DD) of the service day
// containing the given instant — the same day serviceDayRange scopes the
// queue_number counter to. It is passed as a plain date string so no
// session-timezone cast is involved, and it keeps service_date identical to
// the day the number was counted for even when the wall clock has moved on:
// notably in tests with an injected clock, and at the midnight boundary when
// the database and application clocks disagree by a second. Without it the
// UNIQUE (facility_id, service_date, queue_number) backstop from migration
// 0015 would reject a ticket whose number belongs to a different logical day
// than the DEFAULT-derived service_date.
func serviceDayDate(instant time.Time) string {
	dayStart, _ := serviceDayRange(instant)
	return dayStart.Format("2006-01-02")
}

// resolveServiceDay turns the optional `date` query value into the WIB calendar
// day it names and its half-open [start, end) instant bounds. An empty value is
// replaced by TODAY in WIB — the live-board default that also scopes the admin
// overview. A malformed value returns an error; the caller reports it as a 400
// without ever touching the database. Filtering is WIB-only by design: the
// facilities table does not yet carry a per-facility timezone.
func resolveServiceDay(raw string) (start, end time.Time, err error) {
	var day time.Time
	if raw == "" {
		now := time.Now().In(serviceDayWIB)
		day = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, serviceDayWIB)
	} else {
		parsed, perr := time.ParseInLocation("2006-01-02", raw, serviceDayWIB)
		if perr != nil {
			return time.Time{}, time.Time{}, perr
		}
		day = parsed
	}
	return day, day.AddDate(0, 0, 1), nil
}

// ListQueueTickets handles GET /api/v1/admin/queues?facility_id=...&date=YYYY-MM-DD.
//
// The route-level queue.read check is COARSE. The list is restricted to the
// facilities where queue.read is GRANTED, so a queue.read held at one facility
// cannot be used to read another facility's tickets.
//
// Service-day scope: `date` selects the facility-local calendar day to read,
// expressed as a WIB (Asia/Jakarta) day. When `date` is omitted the board
// defaults to TODAY in WIB, so a caller reading the live board never sees
// all-time history by accident — and the admin overview (Ringkasan), which
// consumes this same endpoint without a `date`, inherits the same today scope.
// An explicit past date is read-only history. The list is never filtered by
// status, so unresolved prior-day tickets remain visible under the requested
// day (see design/service-day-queue-policy.md).
func (h *AdminHandler) ListQueueTickets(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	readSet, _ := h.listFacilityReadSet(r, actor, "queue.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for queue.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []queueTicketResponse{},
		})
		h.logQueueAccess(r, actor, "queue.list", status, detail, "")
		return
	}

	dayStart, dayEnd, derr := resolveServiceDay(r.URL.Query().Get("date"))
	if derr != nil {
		writeError(w, http.StatusBadRequest, "Format tanggal tidak valid. Gunakan format tahun-bulan-tanggal, contoh 2026-12-14.")
		h.logQueueAccess(r, actor, "queue.list", "validation_error", "invalid date", "")
		return
	}

	query := `SELECT id, facility_id, queue_number, formatted_number, status,
			registered_at, called_at, completed_at FROM queue_tickets
		WHERE registered_at >= $1 AND registered_at < $2`
	args := []any{dayStart, dayEnd}
	if !readSet.Unrestricted {
		query += " AND facility_id = ANY($3)"
		args = append(args, readSet.IDs)
	}
	query += " ORDER BY registered_at DESC, id DESC"

	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data antrean.")
		h.logQueueAccess(r, actor, "queue.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	var results []queueTicketResponse
	for rows.Next() {
		var t queueTicketResponse
		if err := rows.Scan(&t.ID, &t.FacilityID, &t.QueueNumber, &t.FormattedNumber,
			&t.Status, &t.RegisteredAt, &t.CalledAt, &t.CompletedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data antrean.")
			h.logQueueAccess(r, actor, "queue.list", "error", err.Error(), "")
			return
		}
		results = append(results, t)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logQueueAccess(r, actor, "queue.list", "ok", fmt.Sprintf("count=%d", len(results)), "")
}

// GetQueueTicket handles GET /api/v1/admin/queues/{id}.
//
// Detail read semantics: the stored facility_id is resolved FIRST, then
// queue.read is authorized AT that facility. A ticket at a facility where the
// actor has no queue.read provenance returns 404 even when the facility is in
// scope, and even when the actor holds queue.read flatly from another facility.
// The unauthorized row is never materialized.
func (h *AdminHandler) GetQueueTicket(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractQueueTicketID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID antrean tidak valid.")
		h.logQueueAccess(r, actor, "queue.read", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
		h.logQueueAccess(r, actor, "queue.read", "not_found", "invalid id", "")
		return
	}

	liveActor, scope, _, authorized := h.beginFacilityRead(r, actor, "queue.read")
	if !authorized {
		writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
		h.logQueueAccess(r, actor, "queue.read", "not_found", "no queue.read facility authorized", "")
		return
	}

	var ticketFacilityID *uuid.UUID
	if err := h.pool.QueryRow(ctx,
		`SELECT facility_id FROM queue_tickets WHERE id = $1`, id).Scan(&ticketFacilityID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
			h.logQueueAccess(r, actor, "queue.read", "not_found", id, "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data antrean.")
		h.logQueueAccess(r, actor, "queue.read", "error", err.Error(), "")
		return
	}

	if decision := auth.AuthorizeFacilityRead(liveActor, scope, "queue.read", ticketFacilityID); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
		h.logQueueAccess(r, actor, "queue.read", "forbidden", decision.Reason, facilityIDString(ticketFacilityID))
		return
	}

	var t queueTicketResponse
	err := h.pool.QueryRow(ctx,
		`SELECT id, facility_id, queue_number, formatted_number, status,
			registered_at, called_at, completed_at
		 FROM queue_tickets WHERE id = $1`, id).
		Scan(&t.ID, &t.FacilityID, &t.QueueNumber, &t.FormattedNumber, &t.Status,
			&t.RegisteredAt, &t.CalledAt, &t.CompletedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
			h.logQueueAccess(r, actor, "queue.read", "not_found", id, facilityIDString(ticketFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data antrean.")
		h.logQueueAccess(r, actor, "queue.read", "error", err.Error(), facilityIDString(ticketFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    t,
	})
	h.logQueueAccess(r, actor, "queue.read", "ok", id, facilityIDString(ticketFacilityID))
}

// UpdateQueueStatus handles PATCH /api/v1/admin/queues/{id}/status.
// Requires queue.manage permission.
func (h *AdminHandler) UpdateQueueStatus(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractQueueTicketID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID antrean tidak valid.")
		h.logQueueAccess(r, actor, "queue.status_updated", "error", "missing id", "")
		return
	}

	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logQueueAccess(r, actor, "queue.status_updated", "error", "invalid json", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
		h.logQueueAccess(r, actor, "queue.status_updated", "error", detail, "")
		return
	}

	// The target facility is resolved from the stored ticket, never from the
	// request, so the permission check below is anchored to the row actually
	// being mutated. Only a globally unrestricted actor may skip this lookup,
	// preserving the single-statement path for the global super admin.
	var ticketFacilityID *uuid.UUID
	if !scope.Unrestricted {
		var ticketFacility uuid.UUID
		err := h.pool.QueryRow(ctx,
			`SELECT facility_id FROM queue_tickets WHERE id = $1 AND facility_id = ANY($2)`,
			id, scope.IDs).Scan(&ticketFacility)
		if err != nil {
			if err == pgx.ErrNoRows {
				writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
				h.logQueueAccess(r, actor, "queue.status_updated", "not_found", id, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal mengambil data antrean.")
			h.logQueueAccess(r, actor, "queue.status_updated", "error", err.Error(), "")
			return
		}
		ticketFacilityID = &ticketFacility
	}

	if ticketFacilityID != nil {
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "queue.manage", *ticketFacilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
			h.logQueueAccess(r, actor, "queue.status_updated", "not_found", decision.Reason, facilityIDString(ticketFacilityID))
			return
		}
	}

	var currentStatus string
	var statusFacility uuid.UUID
	selectQuery := `SELECT status, facility_id FROM queue_tickets WHERE id = $1`
	selectArgs := []any{id}
	if !scope.Unrestricted {
		selectQuery = `SELECT status, facility_id FROM queue_tickets WHERE id = $1 AND facility_id = ANY($2)`
		selectArgs = []any{id, scope.IDs}
	}
	err := h.pool.QueryRow(ctx, selectQuery, selectArgs...).Scan(&currentStatus, &statusFacility)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Antrean tidak ditemukan.")
			h.logQueueAccess(r, actor, "queue.status_updated", "not_found", id, facilityIDString(ticketFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil status antrean.")
		h.logQueueAccess(r, actor, "queue.status_updated", "error", err.Error(), facilityIDString(ticketFacilityID))
		return
	}

	if !isValidQueueTransition(currentStatus, req.Status) {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("Transisi status tidak valid: %s → %s.", currentStatus, req.Status))
		h.logQueueAccess(r, actor, "queue.status_updated", "validation_error",
			fmt.Sprintf("%s → %s", currentStatus, req.Status), facilityIDString(&statusFacility))
		return
	}

	var setClauses []string
	var args []any
	argIdx := 1

	setClauses = append(setClauses, fmt.Sprintf("status = $%d", argIdx))
	args = append(args, req.Status)
	argIdx++

	if req.Status == "called" {
		setClauses = append(setClauses, fmt.Sprintf("called_at = $%d", argIdx))
		args = append(args, time.Now().UTC())
		argIdx++
	}
	if req.Status == "completed" || req.Status == "cancelled" {
		setClauses = append(setClauses, fmt.Sprintf("completed_at = $%d", argIdx))
		args = append(args, time.Now().UTC())
		argIdx++
	}

	query := fmt.Sprintf(`UPDATE queue_tickets SET %s WHERE id = $%d`, strings.Join(setClauses, ", "), argIdx)
	args = append(args, id)
	if !scope.Unrestricted {
		query = fmt.Sprintf(`UPDATE queue_tickets SET %s WHERE id = $%d AND facility_id = ANY($%d)`, strings.Join(setClauses, ", "), argIdx, argIdx+1)
		args = append(args, scope.IDs)
	}

	_, err = h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui status antrean.")
		h.logQueueAccess(r, actor, "queue.status_updated", "error", err.Error(), facilityIDString(&statusFacility))
		return
	}

	if req.Status == "completed" {
		// Kunjungan selesai: in_service -> completed is the one point
		// walk-ins and checked-in appointments both pass through.
		h.enqueueSatusehatTicket(ctx, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"id":         id,
			"status":     req.Status,
			"updated_at": time.Now().UTC(),
		},
	})
	h.logQueueAccess(r, actor, "queue.status_updated", "ok",
		fmt.Sprintf("%s → %s", currentStatus, req.Status), facilityIDString(&statusFacility))
}

// QueuesRouter dispatches queue admin requests.
func (h *AdminHandler) QueuesRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path == "/api/v1/admin/queues" {
			h.ListQueueTickets(w, r)
			return
		}
		h.GetQueueTicket(w, r)
	case http.MethodPatch:
		h.UpdateQueueStatus(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// isValidQueueTransition validates state-machine transitions.
var validQueueTransitions = map[string][]string{
	"waiting":    {"called", "cancelled"},
	"called":     {"in_service", "cancelled", "skipped"},
	"in_service": {"completed"},
	"completed":  {},
	"cancelled":  {},
	"skipped":    {},
}

func isValidQueueTransition(from, to string) bool {
	allowed, ok := validQueueTransitions[from]
	if !ok {
		return false
	}
	for _, a := range allowed {
		if a == to {
			return true
		}
	}
	return false
}

// extractQueueTicketID parses the queue ticket UUID from paths like:
//
//	/api/v1/admin/queues/{id}
//	/api/v1/admin/queues/{id}/status
func extractQueueTicketID(path string) string {
	prefix := "/api/v1/admin/queues/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	remainder = strings.TrimSuffix(remainder, "/status")
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// logQueueAccess records an audit event for queue admin endpoint access.
func (h *AdminHandler) logQueueAccess(r *http.Request, actor identity.Actor, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "queue",
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}

// --- Service unit response types ---

type serviceUnitResponse struct {
	ID          string     `json:"id"`
	FacilityID  string     `json:"facility_id"`
	Name        string     `json:"name"`
	Code        *string    `json:"code,omitempty"`
	Description *string    `json:"description,omitempty"`
	IsActive    bool       `json:"is_active"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

// CreateServiceUnitRequest is the JSON body for service unit creation.
type CreateServiceUnitRequest struct {
	Name        string `json:"name"`
	FacilityID  string `json:"facility_id"`
	Code        string `json:"code,omitempty"`
	Description string `json:"description,omitempty"`
}

// UpdateServiceUnitRequest is the JSON body for service unit updates.
type UpdateServiceUnitRequest struct {
	Name        *string `json:"name,omitempty"`
	FacilityID  *string `json:"facility_id,omitempty"`
	Code        *string `json:"code,omitempty"`
	Description *string `json:"description,omitempty"`
	IsActive    *bool   `json:"is_active,omitempty"`
}

// --- Service unit handlers ---

// ListServiceUnits handles GET /api/v1/admin/service-units.
//
// The route-level schedule.read check is COARSE. The list is restricted to the
// facilities where schedule.read is GRANTED, not merely in scope.
func (h *AdminHandler) ListServiceUnits(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logServiceUnitAccess(r, actor, "service_unit.list", "error", "nil pool", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	readSet, _ := h.listFacilityReadSet(r, actor, "schedule.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for schedule.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []serviceUnitResponse{},
		})
		h.logServiceUnitAccess(r, actor, "service_unit.list", status, detail, "")
		return
	}

	query := `SELECT id, facility_id, name, code, description, is_active
		 FROM service_units`
	args := []any{}
	if !readSet.Unrestricted {
		query += " WHERE facility_id = ANY($1)"
		args = append(args, readSet.IDs)
	}
	query += " ORDER BY name"

	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data unit layanan.")
		h.logServiceUnitAccess(r, actor, "service_unit.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	var results []serviceUnitResponse
	for rows.Next() {
		var u serviceUnitResponse
		if err := rows.Scan(&u.ID, &u.FacilityID, &u.Name, &u.Code, &u.Description, &u.IsActive); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data unit layanan.")
			h.logServiceUnitAccess(r, actor, "service_unit.list", "error", err.Error(), "")
			return
		}
		results = append(results, u)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logServiceUnitAccess(r, actor, "service_unit.list", "ok", fmt.Sprintf("count=%d", len(results)), "")
}

// GetServiceUnit handles GET /api/v1/admin/service-units/{id}.
//
// Detail read semantics: the stored facility_id is resolved first, then
// schedule.read is authorized AT that facility. An out-of-provenance unit
// returns 404 and is never materialized.
func (h *AdminHandler) GetServiceUnit(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "error", "nil pool", "")
		return
	}
	id := extractServiceUnitID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID unit layanan tidak valid.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "not_found", "invalid id", "")
		return
	}

	liveActor, scope, _, authorized := h.beginFacilityRead(r, actor, "schedule.read")
	if !authorized {
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "not_found", "no schedule.read facility authorized", "")
		return
	}

	var unitFacilityID *uuid.UUID
	if err := h.pool.QueryRow(ctx,
		`SELECT facility_id FROM service_units WHERE id = $1`, id).Scan(&unitFacilityID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
			h.logServiceUnitAccess(r, actor, "service_unit.get", "not_found", id, "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data unit layanan.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "error", err.Error(), "")
		return
	}

	if decision := auth.AuthorizeFacilityRead(liveActor, scope, "schedule.read", unitFacilityID); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "forbidden", decision.Reason, facilityIDString(unitFacilityID))
		return
	}

	var u serviceUnitResponse
	err := h.pool.QueryRow(ctx,
		`SELECT id, facility_id, name, code, description, is_active, created_at, updated_at
		 FROM service_units WHERE id = $1`, id).
		Scan(&u.ID, &u.FacilityID, &u.Name, &u.Code, &u.Description, &u.IsActive,
			&u.CreatedAt, &u.UpdatedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
			h.logServiceUnitAccess(r, actor, "service_unit.get", "not_found", id, facilityIDString(unitFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data unit layanan.")
		h.logServiceUnitAccess(r, actor, "service_unit.get", "error", err.Error(), facilityIDString(unitFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    u,
	})
	h.logServiceUnitAccess(r, actor, "service_unit.get", "ok", id, facilityIDString(unitFacilityID))
}

// CreateServiceUnit handles POST /api/v1/admin/service-units.
// Requires the schedule.manage permission.
func (h *AdminHandler) CreateServiceUnit(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "error", "nil pool", "")
		return
	}

	var req CreateServiceUnitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "error", "invalid json", "")
		return
	}
	if err := validateCreateServiceUnit(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logServiceUnitAccess(r, actor, "service_unit.created", "validation_error", err.Error(), "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "error", detail, req.FacilityID)
		return
	}
	facilityID, ferr := uuid.Parse(req.FacilityID)
	if ferr != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "error", "invalid facility_id", "")
		return
	}
	if !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "forbidden", "facility_id outside scope", req.FacilityID)
		return
	}
	// Scope alone is not enough: the mutation permission must be held at the
	// supplied target facility, not merely at some other facility in scope.
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "forbidden", decision.Reason, req.FacilityID)
		return
	}

	var id string
	err := h.pool.QueryRow(ctx,
		`INSERT INTO service_units (facility_id, name, code, description)
		 VALUES ($1,$2,$3,$4)
		 RETURNING id`,
		req.FacilityID, req.Name, req.Code, req.Description,
	).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membuat unit layanan.")
		h.logServiceUnitAccess(r, actor, "service_unit.created", "error", err.Error(), req.FacilityID)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	h.logServiceUnitAccess(r, actor, "service_unit.created", "ok", id, req.FacilityID)
}

// UpdateServiceUnit handles PATCH /api/v1/admin/service-units/{id}.
// Requires the schedule.manage permission.
func (h *AdminHandler) UpdateServiceUnit(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", "nil pool", "")
		return
	}
	id := extractServiceUnitID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID unit layanan tidak valid.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", "missing id", "")
		return
	}

	var req UpdateServiceUnitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", "invalid json", "")
		return
	}
	if err := validateUpdateServiceUnit(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "validation_error", err.Error(), "")
		return
	}

	var setClauses []string
	var args []any
	argIdx := 1

	if req.Name != nil {
		setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
		args = append(args, *req.Name)
		argIdx++
	}
	if req.FacilityID != nil {
		setClauses = append(setClauses, fmt.Sprintf("facility_id = $%d", argIdx))
		args = append(args, *req.FacilityID)
		argIdx++
	}
	if req.Code != nil {
		setClauses = append(setClauses, fmt.Sprintf("code = $%d", argIdx))
		args = append(args, *req.Code)
		argIdx++
	}
	if req.Description != nil {
		setClauses = append(setClauses, fmt.Sprintf("description = $%d", argIdx))
		args = append(args, *req.Description)
		argIdx++
	}
	if req.IsActive != nil {
		setClauses = append(setClauses, fmt.Sprintf("is_active = $%d", argIdx))
		args = append(args, *req.IsActive)
		argIdx++
	}

	if len(setClauses) == 0 {
		writeError(w, http.StatusBadRequest, "Tidak ada data yang diubah.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", "no fields", "")
		return
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	query := fmt.Sprintf("UPDATE service_units SET %s WHERE id = $%d", strings.Join(setClauses, ", "), argIdx)
	args = append(args, id)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", detail, "")
		return
	}

	// Resolve the stored facility so the permission check is anchored to the
	// row being mutated rather than to any client-supplied facility_id.
	var storedFacilityID *uuid.UUID
	if !scope.Unrestricted {
		var stored uuid.UUID
		err := h.pool.QueryRow(ctx,
			`SELECT facility_id FROM service_units WHERE id = $1 AND facility_id = ANY($2)`,
			id, scope.IDs).Scan(&stored)
		if err != nil {
			if err == pgx.ErrNoRows {
				writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
				h.logServiceUnitAccess(r, actor, "service_unit.updated", "not_found", id, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal mengambil unit layanan.")
			h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", err.Error(), "")
			return
		}
		storedFacilityID = &stored
	}

	if storedFacilityID != nil {
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", *storedFacilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
			h.logServiceUnitAccess(r, actor, "service_unit.updated", "not_found", decision.Reason, facilityIDString(storedFacilityID))
			return
		}
	}
	// Best-effort stored-facility resolve for unrestricted actors, so the
	// audit events below still carry a facility. Audit-only: the
	// authorization path above is unchanged (unrestricted actors are never
	// checked against a stored facility).
	if scope.Unrestricted && storedFacilityID == nil {
		var stored uuid.UUID
		if err := h.pool.QueryRow(ctx, `SELECT facility_id FROM service_units WHERE id = $1`, id).Scan(&stored); err == nil {
			storedFacilityID = &stored
		}
	}

	if req.FacilityID != nil {
		facilityID, ferr := uuid.Parse(*req.FacilityID)
		if ferr != nil {
			writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
			h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", "invalid facility_id", facilityIDString(storedFacilityID))
			return
		}
		if !auth.FacilityScopeResultAllows(scope, facilityID) {
			writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
			h.logServiceUnitAccess(r, actor, "service_unit.updated", "not_found", id, facilityIDString(storedFacilityID))
			return
		}
		// A supplied facility_id is a re-parenting target, so it needs the
		// mutation permission in its own right, not merely facility scope.
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", facilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
			h.logServiceUnitAccess(r, actor, "service_unit.updated", "not_found", decision.Reason, facilityIDString(storedFacilityID))
			return
		}
	}

	if !scope.Unrestricted {
		query += fmt.Sprintf(" AND facility_id = ANY($%d)", argIdx+1)
		args = append(args, scope.IDs)
	}

	res, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui unit layanan.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "error", err.Error(), facilityIDString(storedFacilityID))
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		h.logServiceUnitAccess(r, actor, "service_unit.updated", "not_found", id, facilityIDString(storedFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	// The audit event names the facility the row now belongs to: the
	// re-parenting target when facility_id was supplied, otherwise the
	// stored facility.
	okFacilityID := facilityIDString(storedFacilityID)
	if req.FacilityID != nil {
		okFacilityID = *req.FacilityID
	}
	h.logServiceUnitAccess(r, actor, "service_unit.updated", "ok", id, okFacilityID)
}

// ServiceUnitsRouter dispatches service unit admin requests by method and path suffix.
func (h *AdminHandler) ServiceUnitsRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path == "/api/v1/admin/service-units" {
			h.ListServiceUnits(w, r)
			return
		}
		h.GetServiceUnit(w, r)
	case http.MethodPost:
		h.CreateServiceUnit(w, r)
	case http.MethodPatch:
		h.UpdateServiceUnit(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// extractServiceUnitID parses the service unit UUID from paths like:
//
//	/api/v1/admin/service-units/{id}
func extractServiceUnitID(path string) string {
	prefix := "/api/v1/admin/service-units/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// logServiceUnitAccess records an audit event for service unit admin endpoint access.
func (h *AdminHandler) logServiceUnitAccess(r *http.Request, actor identity.Actor, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "service_unit",
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}

func validateCreateServiceUnit(req CreateServiceUnitRequest) error {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) < 1 || len(name) > 100 {
		return fmt.Errorf("Nama unit layanan wajib diisi (1–100 karakter).")
	}
	if _, err := uuid.Parse(req.FacilityID); err != nil {
		return fmt.Errorf("ID fasilitas tidak valid.")
	}
	if req.Code != "" && len(req.Code) > 20 {
		return fmt.Errorf("Kode unit layanan maksimal 20 karakter.")
	}
	return nil
}

func validateUpdateServiceUnit(req UpdateServiceUnitRequest) error {
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 100 {
			return fmt.Errorf("Nama unit layanan tidak boleh kosong dan maksimal 100 karakter.")
		}
	}
	if req.FacilityID != nil {
		if _, err := uuid.Parse(*req.FacilityID); err != nil {
			return fmt.Errorf("ID fasilitas tidak valid.")
		}
	}
	if req.Code != nil && *req.Code != "" && len(*req.Code) > 20 {
		return fmt.Errorf("Kode unit layanan maksimal 20 karakter.")
	}
	return nil
}

// --- Schedule response types ---

type scheduleResponse struct {
	ID              string     `json:"id"`
	FacilityID      string     `json:"facility_id"`
	PractitionerID  string     `json:"practitioner_id,omitempty"`
	ServiceUnitID   string     `json:"service_unit_id"`
	ScheduleDate    string     `json:"schedule_date"`
	StartTime       string     `json:"start_time"`
	EndTime         string     `json:"end_time"`
	SlotMinutes     int        `json:"slot_minutes"`
	CapacityPerSlot int        `json:"capacity_per_slot"`
	IsActive        bool       `json:"is_active"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

// CreateScheduleRequest is the JSON body for practitioner schedule creation.
type CreateScheduleRequest struct {
	FacilityID      string `json:"facility_id"`
	PractitionerID  string `json:"practitioner_id,omitempty"`
	ServiceUnitID   string `json:"service_unit_id"`
	ScheduleDate    string `json:"schedule_date"` // YYYY-MM-DD
	StartTime       string `json:"start_time"`    // HH:MM or HH:MM:SS
	EndTime         string `json:"end_time"`      // HH:MM or HH:MM:SS
	SlotMinutes     int    `json:"slot_minutes"`
	CapacityPerSlot int    `json:"capacity_per_slot"`
}

// UpdateScheduleRequest is the JSON body for practitioner schedule updates.
type UpdateScheduleRequest struct {
	FacilityID      *string `json:"facility_id,omitempty"`
	PractitionerID  *string `json:"practitioner_id,omitempty"`
	ServiceUnitID   *string `json:"service_unit_id,omitempty"`
	ScheduleDate    *string `json:"schedule_date,omitempty"`
	StartTime       *string `json:"start_time,omitempty"`
	EndTime         *string `json:"end_time,omitempty"`
	SlotMinutes     *int    `json:"slot_minutes,omitempty"`
	CapacityPerSlot *int    `json:"capacity_per_slot,omitempty"`
	IsActive        *bool   `json:"is_active,omitempty"`
}

// --- Schedule handlers ---

// ListSchedules handles GET /api/v1/admin/schedules.
//
// The route-level schedule.read check is COARSE. The list is restricted to the
// facilities where schedule.read is GRANTED, not merely in scope.
func (h *AdminHandler) ListSchedules(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logScheduleAccess(r, actor, "schedule.list", "error", "nil pool", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	readSet, _ := h.listFacilityReadSet(r, actor, "schedule.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for schedule.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []scheduleResponse{},
		})
		h.logScheduleAccess(r, actor, "schedule.list", status, detail, "")
		return
	}

	// COALESCE(practitioner_id, '00000000-0000-0000-0000-000000000000'::uuid)
	// is LOAD-BEARING, and fixes a real bug that Phase 3B5 §6 exposed.
	//
	// practitioner_schedules.practitioner_id is NULLABLE, and this handler scans
	// it into a Go `string`. pgx cannot scan a NULL uuid into a string — it
	// returns "cannot scan NULL into *string" — so ONE schedule row with no
	// practitioner made the ENTIRE list fail with 500 "Gagal membaca data
	// jadwal." Not just that row: the whole table, for every caller.
	//
	// Why it survived until now: every seeded schedule had a practitioner, so the
	// null path was never executed. §6 requires CREATE and UPDATE to OMIT
	// practitioner_id entirely, which leaves the column NULL by design, and the
	// very first such schedule made the admin schedule list unusable.
	//
	// WHY THE ZERO UUID AND NOT ''. An empty string is not a valid uuid in
	// PostgreSQL — `''::uuid` raises "invalid input syntax for type uuid" — so
	// the obvious COALESCE target would turn a scan error into a query error and
	// fix nothing. The all-zero uuid is the canonical "absent" value, is accepted
	// by the cast, and is what the Go side already treats as empty: every uuid
	// comparison here uses uuid.Nil, which is exactly this value.
	//
	// COALESCE to a uuid rather than a nullable Go type because the JSON contract
	// is `omitempty` on a string — NULL and the zero uuid are absent from the
	// wire identically, so no consumer changes.
	//
	// NOTE this changes no authorization path. FacilityScopeResult,
	// FacilityGrant provenance, stored-facility checks, and global super_admin
	// resolution are untouched — this is a read-shape fix only.
	query := `SELECT id, facility_id,
		    COALESCE(practitioner_id, '00000000-0000-0000-0000-000000000000'::uuid),
		    service_unit_id,
		    schedule_date::text, start_time::text, end_time::text,
		    slot_minutes, capacity_per_slot, is_active,
		    created_at, updated_at
	 FROM practitioner_schedules`
	args := []any{}
	if !readSet.Unrestricted {
		query += " WHERE facility_id = ANY($1)"
		args = append(args, readSet.IDs)
	}
	query += " ORDER BY schedule_date DESC, start_time ASC"

	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data jadwal.")
		h.logScheduleAccess(r, actor, "schedule.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	var results []scheduleResponse
	for rows.Next() {
		var s scheduleResponse
		if err := rows.Scan(&s.ID, &s.FacilityID, &s.PractitionerID, &s.ServiceUnitID,
			&s.ScheduleDate, &s.StartTime, &s.EndTime, &s.SlotMinutes,
			&s.CapacityPerSlot, &s.IsActive, &s.CreatedAt, &s.UpdatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data jadwal.")
			h.logScheduleAccess(r, actor, "schedule.list", "error", err.Error(), "")
			return
		}
		results = append(results, s)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logScheduleAccess(r, actor, "schedule.list", "ok", fmt.Sprintf("count=%d", len(results)), "")
}

// GetSchedule handles GET /api/v1/admin/schedules/{id}.
//
// Detail read semantics: the stored facility_id is resolved first, then
// schedule.read is authorized AT that facility. A schedule at a facility where
// the actor has no schedule.read provenance returns 404.
func (h *AdminHandler) GetSchedule(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logScheduleAccess(r, actor, "schedule.get", "error", "nil pool", "")
		return
	}
	id := extractScheduleID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID jadwal tidak valid.")
		h.logScheduleAccess(r, actor, "schedule.get", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.get", "not_found", "invalid id", "")
		return
	}

	liveActor, scope, _, authorized := h.beginFacilityRead(r, actor, "schedule.read")
	if !authorized {
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.get", "not_found", "no schedule.read facility authorized", "")
		return
	}

	var scheduleFacilityID *uuid.UUID
	if err := h.pool.QueryRow(ctx,
		`SELECT facility_id FROM practitioner_schedules WHERE id = $1`, id).Scan(&scheduleFacilityID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
			h.logScheduleAccess(r, actor, "schedule.get", "not_found", id, "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data jadwal.")
		h.logScheduleAccess(r, actor, "schedule.get", "error", err.Error(), "")
		return
	}

	if decision := auth.AuthorizeFacilityRead(liveActor, scope, "schedule.read", scheduleFacilityID); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.get", "forbidden", decision.Reason, facilityIDString(scheduleFacilityID))
		return
	}

	var s scheduleResponse
	err := h.pool.QueryRow(ctx,
		// Same COALESCE, same reason as ListSchedules: a NULL practitioner_id
		// cannot be scanned into a Go string, and would make a single-detail read
		// of a practitioner-less schedule fail 500 as well.
		`SELECT id, facility_id, COALESCE(practitioner_id, '00000000-0000-0000-0000-000000000000'::uuid), service_unit_id,
		    schedule_date::text, start_time::text, end_time::text,
		    slot_minutes, capacity_per_slot, is_active,
		    created_at, updated_at
		 FROM practitioner_schedules WHERE id = $1`, id).
		Scan(&s.ID, &s.FacilityID, &s.PractitionerID, &s.ServiceUnitID,
			&s.ScheduleDate, &s.StartTime, &s.EndTime, &s.SlotMinutes,
			&s.CapacityPerSlot, &s.IsActive, &s.CreatedAt, &s.UpdatedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
			h.logScheduleAccess(r, actor, "schedule.get", "not_found", id, facilityIDString(scheduleFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data jadwal.")
		h.logScheduleAccess(r, actor, "schedule.get", "error", err.Error(), facilityIDString(scheduleFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    s,
	})
	h.logScheduleAccess(r, actor, "schedule.get", "ok", id, facilityIDString(scheduleFacilityID))
}

// CreateSchedule handles POST /api/v1/admin/schedules.
// Requires the schedule.manage permission.
func (h *AdminHandler) CreateSchedule(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logScheduleAccess(r, actor, "schedule.created", "error", "nil pool", "")
		return
	}

	var req CreateScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logScheduleAccess(r, actor, "schedule.created", "error", "invalid json", "")
		return
	}
	if err := validateCreateSchedule(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logScheduleAccess(r, actor, "schedule.created", "validation_error", err.Error(), "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.created", "error", detail, req.FacilityID)
		return
	}
	facilityID, ferr := uuid.Parse(req.FacilityID)
	if ferr != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logScheduleAccess(r, actor, "schedule.created", "error", "invalid facility_id", "")
		return
	}
	if !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		h.logScheduleAccess(r, actor, "schedule.created", "forbidden", "facility_id outside scope", req.FacilityID)
		return
	}
	// Scope alone is not enough: the mutation permission must be held at the
	// supplied target facility, not merely at some other facility in scope.
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		h.logScheduleAccess(r, actor, "schedule.created", "forbidden", decision.Reason, req.FacilityID)
		return
	}
	// P-12: a linked practitioner must exist, be active, and belong to
	// this schedule's own facility. A practitioner from another facility
	// is refused here, not at read time — otherwise a schedule would be
	// created naming a person its own facility cannot see.
	if req.PractitionerID != "" {
		if err := h.validatePractitionerForFacility(ctx, req.PractitionerID, facilityID); err != nil {
			if errors.Is(err, errPractitionerNotLinked) {
				writeError(w, http.StatusBadRequest, err.Error())
				h.logScheduleAccess(r, actor, "schedule.created", "validation_error", err.Error(), req.FacilityID)
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal membuat jadwal.")
			h.logScheduleAccess(r, actor, "schedule.created", "error", err.Error(), req.FacilityID)
			return
		}
	}

	var id string
	err := h.pool.QueryRow(ctx,
		`INSERT INTO practitioner_schedules (facility_id, practitioner_id, service_unit_id,
		    schedule_date, start_time, end_time, slot_minutes, capacity_per_slot)
		 VALUES ($1, NULLIF($2, '')::uuid, $3, $4::date, $5::time, $6::time, $7, $8)
		 RETURNING id`,
		req.FacilityID, req.PractitionerID, req.ServiceUnitID,
		req.ScheduleDate, req.StartTime, req.EndTime, req.SlotMinutes, req.CapacityPerSlot,
	).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membuat jadwal.")
		h.logScheduleAccess(r, actor, "schedule.created", "error", err.Error(), req.FacilityID)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	// The audit event for a link carries the practitioner, so one event
	// answers both "schedule created" and "schedule linked to X".
	detail := id
	if req.PractitionerID != "" {
		detail = id + " practitioner_id=" + req.PractitionerID
	}
	h.logScheduleAccess(r, actor, "schedule.created", "ok", detail, req.FacilityID)
}

// UpdateSchedule handles PATCH /api/v1/admin/schedules/{id}.
// Requires the schedule.manage permission.
func (h *AdminHandler) UpdateSchedule(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", "nil pool", "")
		return
	}
	id := extractScheduleID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID jadwal tidak valid.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", "missing id", "")
		return
	}

	var req UpdateScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", "invalid json", "")
		return
	}
	if err := validateUpdateSchedule(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logScheduleAccess(r, actor, "schedule.updated", "validation_error", err.Error(), "")
		return
	}

	var setClauses []string
	var args []any
	argIdx := 1

	if req.FacilityID != nil {
		setClauses = append(setClauses, fmt.Sprintf("facility_id = $%d", argIdx))
		args = append(args, *req.FacilityID)
		argIdx++
	}
	if req.PractitionerID != nil {
		if *req.PractitionerID == "" {
			setClauses = append(setClauses, fmt.Sprintf("practitioner_id = NULL"))
		} else {
			setClauses = append(setClauses, fmt.Sprintf("practitioner_id = $%d", argIdx))
			args = append(args, *req.PractitionerID)
			argIdx++
		}
	}
	if req.ServiceUnitID != nil {
		setClauses = append(setClauses, fmt.Sprintf("service_unit_id = $%d", argIdx))
		args = append(args, *req.ServiceUnitID)
		argIdx++
	}
	if req.ScheduleDate != nil {
		setClauses = append(setClauses, fmt.Sprintf("schedule_date = $%d::date", argIdx))
		args = append(args, *req.ScheduleDate)
		argIdx++
	}
	if req.StartTime != nil {
		setClauses = append(setClauses, fmt.Sprintf("start_time = $%d::time", argIdx))
		args = append(args, *req.StartTime)
		argIdx++
	}
	if req.EndTime != nil {
		setClauses = append(setClauses, fmt.Sprintf("end_time = $%d::time", argIdx))
		args = append(args, *req.EndTime)
		argIdx++
	}
	if req.SlotMinutes != nil {
		setClauses = append(setClauses, fmt.Sprintf("slot_minutes = $%d", argIdx))
		args = append(args, *req.SlotMinutes)
		argIdx++
	}
	if req.CapacityPerSlot != nil {
		setClauses = append(setClauses, fmt.Sprintf("capacity_per_slot = $%d", argIdx))
		args = append(args, *req.CapacityPerSlot)
		argIdx++
	}
	if req.IsActive != nil {
		setClauses = append(setClauses, fmt.Sprintf("is_active = $%d", argIdx))
		args = append(args, *req.IsActive)
		argIdx++
	}

	if len(setClauses) == 0 {
		writeError(w, http.StatusBadRequest, "Tidak ada data yang diubah.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", "no fields", "")
		return
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	query := fmt.Sprintf("UPDATE practitioner_schedules SET %s WHERE id = $%d", strings.Join(setClauses, ", "), argIdx)
	args = append(args, id)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", detail, "")
		return
	}

	// Resolve the stored facility so the permission check is anchored to the
	// row being mutated rather than to any client-supplied facility_id.
	var storedFacilityID *uuid.UUID
	if !scope.Unrestricted {
		var stored uuid.UUID
		err := h.pool.QueryRow(ctx,
			`SELECT facility_id FROM practitioner_schedules WHERE id = $1 AND facility_id = ANY($2)`,
			id, scope.IDs).Scan(&stored)
		if err != nil {
			if err == pgx.ErrNoRows {
				writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
				h.logScheduleAccess(r, actor, "schedule.updated", "not_found", id, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal mengambil jadwal.")
			h.logScheduleAccess(r, actor, "schedule.updated", "error", err.Error(), "")
			return
		}
		storedFacilityID = &stored
	}

	if storedFacilityID != nil {
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", *storedFacilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
			h.logScheduleAccess(r, actor, "schedule.updated", "not_found", decision.Reason, facilityIDString(storedFacilityID))
			return
		}
	}
	// Best-effort stored-facility resolve for unrestricted actors, so the
	// audit events below still carry a facility. Audit-only: the
	// authorization path above is unchanged (unrestricted actors are never
	// checked against a stored facility).
	if scope.Unrestricted && storedFacilityID == nil {
		var stored uuid.UUID
		if err := h.pool.QueryRow(ctx, `SELECT facility_id FROM practitioner_schedules WHERE id = $1`, id).Scan(&stored); err == nil {
			storedFacilityID = &stored
		}
	}

	if req.FacilityID != nil {
		facilityID, ferr := uuid.Parse(*req.FacilityID)
		if ferr != nil {
			writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
			h.logScheduleAccess(r, actor, "schedule.updated", "error", "invalid facility_id", facilityIDString(storedFacilityID))
			return
		}
		if !auth.FacilityScopeResultAllows(scope, facilityID) {
			writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
			h.logScheduleAccess(r, actor, "schedule.updated", "not_found", id, facilityIDString(storedFacilityID))
			return
		}
		// A supplied facility_id is a re-parenting target, so it needs the
		// mutation permission in its own right, not merely facility scope.
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "schedule.manage", facilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
			h.logScheduleAccess(r, actor, "schedule.updated", "not_found", decision.Reason, facilityIDString(storedFacilityID))
			return
		}
	}

	// P-12: a linked practitioner must exist, be active, and belong to
	// the schedule's EFFECTIVE facility — the re-parenting target when
	// facility_id is supplied, otherwise the stored facility. The
	// effective facility is resolved first so a link can never be
	// validated against the old facility while the row moves to a new
	// one.
	if req.PractitionerID != nil && *req.PractitionerID != "" {
		var effectiveFacilityID uuid.UUID
		if req.FacilityID != nil {
			effectiveFacilityID, _ = uuid.Parse(*req.FacilityID)
		} else if storedFacilityID != nil {
			effectiveFacilityID = *storedFacilityID
		} else {
			var stored uuid.UUID
			err := h.pool.QueryRow(ctx,
				`SELECT facility_id FROM practitioner_schedules WHERE id = $1`, id).Scan(&stored)
			if err != nil {
				if err == pgx.ErrNoRows {
					writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
					h.logScheduleAccess(r, actor, "schedule.updated", "not_found", id, facilityIDString(storedFacilityID))
					return
				}
				writeError(w, http.StatusInternalServerError, "Gagal mengambil jadwal.")
				h.logScheduleAccess(r, actor, "schedule.updated", "error", err.Error(), facilityIDString(storedFacilityID))
				return
			}
			effectiveFacilityID = stored
		}
		if err := h.validatePractitionerForFacility(ctx, *req.PractitionerID, effectiveFacilityID); err != nil {
			if errors.Is(err, errPractitionerNotLinked) {
				writeError(w, http.StatusBadRequest, err.Error())
				h.logScheduleAccess(r, actor, "schedule.updated", "validation_error", err.Error(), facilityIDString(&effectiveFacilityID))
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal memperbarui jadwal.")
			h.logScheduleAccess(r, actor, "schedule.updated", "error", err.Error(), facilityIDString(&effectiveFacilityID))
			return
		}
	}

	if !scope.Unrestricted {
		query += fmt.Sprintf(" AND facility_id = ANY($%d)", argIdx+1)
		args = append(args, scope.IDs)
	}

	res, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui jadwal.")
		h.logScheduleAccess(r, actor, "schedule.updated", "error", err.Error(), facilityIDString(storedFacilityID))
		return
	}
	if res.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Jadwal tidak ditemukan.")
		h.logScheduleAccess(r, actor, "schedule.updated", "not_found", id, facilityIDString(storedFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]string{"id": id},
	})
	// The audit event for a link change names it, so one event answers
	// both "schedule updated" and "schedule linked to / unlinked from X".
	detail := id
	if req.PractitionerID != nil {
		if *req.PractitionerID == "" {
			detail = id + " practitioner_unlinked"
		} else {
			detail = id + " practitioner_id=" + *req.PractitionerID
		}
	}
	// The audit event names the facility the row now belongs to: the
	// re-parenting target when facility_id was supplied, otherwise the
	// stored facility.
	okFacilityID := facilityIDString(storedFacilityID)
	if req.FacilityID != nil {
		okFacilityID = *req.FacilityID
	}
	h.logScheduleAccess(r, actor, "schedule.updated", "ok", detail, okFacilityID)
}

// SchedulesRouter dispatches practitioner schedule admin requests by method and path suffix.
func (h *AdminHandler) SchedulesRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		switch r.URL.Path {
		case "/api/v1/admin/schedules":
			h.ListSchedules(w, r)
			return
		case "/api/v1/admin/schedules/options":
			// Matched BEFORE the {id} branch. The sub-path is a literal, so
			// without this ordering "options" would be parsed as a schedule id
			// and every request would 404 on a valid UUID failure.
			h.ListScheduleOptions(w, r)
			return
		}
		h.GetSchedule(w, r)
	case http.MethodPost:
		h.CreateSchedule(w, r)
	case http.MethodPatch:
		h.UpdateSchedule(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// extractScheduleID parses the schedule UUID from paths like:
//
//	/api/v1/admin/schedules/{id}
func extractScheduleID(path string) string {
	prefix := "/api/v1/admin/schedules/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// logScheduleAccess records an audit event for schedule admin endpoint access.
func (h *AdminHandler) logScheduleAccess(r *http.Request, actor identity.Actor, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "schedule",
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}

func validateCreateSchedule(req CreateScheduleRequest) error {
	if _, err := uuid.Parse(req.FacilityID); err != nil {
		return fmt.Errorf("ID fasilitas tidak valid.")
	}
	if req.PractitionerID != "" {
		if _, err := uuid.Parse(req.PractitionerID); err != nil {
			return fmt.Errorf("ID praktisi tidak valid.")
		}
	}
	if _, err := uuid.Parse(req.ServiceUnitID); err != nil {
		return fmt.Errorf("ID unit layanan tidak valid.")
	}
	if req.ScheduleDate == "" {
		return fmt.Errorf("Tanggal jadwal wajib diisi.")
	}
	if _, err := time.Parse("2006-01-02", req.ScheduleDate); err != nil {
		return fmt.Errorf("Format tanggal jadwal tidak valid. Gunakan format tahun-bulan-tanggal, contoh 2026-12-14.")
	}
	if req.StartTime == "" || req.EndTime == "" {
		return fmt.Errorf("Jam mulai dan jam selesai wajib diisi (HH:MM).")
	}
	var startDuration, endDuration time.Duration
	var startErr, endErr error
	for _, layout := range []string{"15:04", "15:04:05"} {
		var st, et time.Time
		st, startErr = time.Parse(layout, req.StartTime)
		et, endErr = time.Parse(layout, req.EndTime)
		if startErr == nil && endErr == nil {
			// strict round-trip check: reject "8:00" when "08:00" expected
			if st.Format(layout) != req.StartTime || et.Format(layout) != req.EndTime {
				startErr = fmt.Errorf("invalid time format")
				endErr = fmt.Errorf("invalid time format")
				continue
			}
			startDuration = time.Duration(st.Hour())*time.Hour + time.Duration(st.Minute())*time.Minute
			endDuration = time.Duration(et.Hour())*time.Hour + time.Duration(et.Minute())*time.Minute
			break
		}
	}
	if startErr != nil || endErr != nil {
		return fmt.Errorf("Format jam tidak valid (pilih HH:MM atau HH:MM:SS).")
	}
	if endDuration <= startDuration {
		return fmt.Errorf("Jam selesai harus setelah jam mulai.")
	}
	if req.SlotMinutes <= 0 {
		return fmt.Errorf("Durasi slot harus lebih dari 0 menit.")
	}
	if req.SlotMinutes < 5 || req.SlotMinutes > 180 {
		return fmt.Errorf("Durasi slot harus antara 5–180 menit.")
	}
	totalMinutes := int(endDuration-startDuration) / int(time.Minute)
	if totalMinutes%req.SlotMinutes != 0 {
		return fmt.Errorf("Durasi slot harus membagi habis rentang waktu (%d menit).", totalMinutes)
	}
	if req.CapacityPerSlot <= 0 {
		return fmt.Errorf("Kapasitas per slot harus lebih dari 0.")
	}
	if req.CapacityPerSlot > 100 {
		return fmt.Errorf("Kapasitas per slot maksimal 100.")
	}
	return nil
}

func validateUpdateSchedule(req UpdateScheduleRequest) error {
	if req.FacilityID != nil {
		if _, err := uuid.Parse(*req.FacilityID); err != nil {
			return fmt.Errorf("ID fasilitas tidak valid.")
		}
	}
	if req.PractitionerID != nil {
		if *req.PractitionerID != "" {
			if _, err := uuid.Parse(*req.PractitionerID); err != nil {
				return fmt.Errorf("ID praktisi tidak valid.")
			}
		}
	}
	if req.ServiceUnitID != nil {
		if _, err := uuid.Parse(*req.ServiceUnitID); err != nil {
			return fmt.Errorf("ID unit layanan tidak valid.")
		}
	}
	if req.ScheduleDate != nil {
		if *req.ScheduleDate == "" {
			return fmt.Errorf("Tanggal jadwal tidak boleh kosong.")
		}
		if _, err := time.Parse("2006-01-02", *req.ScheduleDate); err != nil {
			return fmt.Errorf("Format tanggal jadwal tidak valid. Gunakan format tahun-bulan-tanggal, contoh 2026-12-14.")
		}
	}
	if req.StartTime != nil {
		if *req.StartTime == "" {
			return fmt.Errorf("Jam mulai tidak boleh kosong.")
		}
		var ok bool
		for _, layout := range []string{"15:04", "15:04:05"} {
			if t, err := time.Parse(layout, *req.StartTime); err == nil {
				if t.Format(layout) == *req.StartTime {
					ok = true
					break
				}
			}
		}
		if !ok {
			return fmt.Errorf("Format jam mulai tidak valid (pilih HH:MM atau HH:MM:SS).")
		}
	}
	if req.EndTime != nil {
		if *req.EndTime == "" {
			return fmt.Errorf("Jam selesai tidak boleh kosong.")
		}
		var ok bool
		for _, layout := range []string{"15:04", "15:04:05"} {
			if t, err := time.Parse(layout, *req.EndTime); err == nil {
				if t.Format(layout) == *req.EndTime {
					ok = true
					break
				}
			}
		}
		if !ok {
			return fmt.Errorf("Format jam selesai tidak valid (pilih HH:MM atau HH:MM:SS).")
		}
	}
	if req.StartTime != nil && req.EndTime != nil {
		var startDuration, endDuration time.Duration
		for _, layout := range []string{"15:04", "15:04:05"} {
			st, serr := time.Parse(layout, *req.StartTime)
			et, eerr := time.Parse(layout, *req.EndTime)
			if serr == nil && eerr == nil {
				startDuration = time.Duration(st.Hour())*time.Hour + time.Duration(st.Minute())*time.Minute
				endDuration = time.Duration(et.Hour())*time.Hour + time.Duration(et.Minute())*time.Minute
				break
			}
		}
		if endDuration <= startDuration {
			return fmt.Errorf("Jam selesai harus setelah jam mulai.")
		}
	}
	if req.SlotMinutes != nil {
		if *req.SlotMinutes <= 0 {
			return fmt.Errorf("Durasi slot harus lebih dari 0 menit.")
		}
		if *req.SlotMinutes < 5 || *req.SlotMinutes > 180 {
			return fmt.Errorf("Durasi slot harus antara 5–180 menit.")
		}
	}
	if req.CapacityPerSlot != nil {
		if *req.CapacityPerSlot <= 0 {
			return fmt.Errorf("Kapasitas per slot harus lebih dari 0.")
		}
		if *req.CapacityPerSlot > 100 {
			return fmt.Errorf("Kapasitas per slot maksimal 100.")
		}
	}
	return nil
}

// --- Appointment response types ---

type appointmentResponse struct {
	ID                     string     `json:"id"`
	FacilityID             string     `json:"facility_id"`
	ServiceUnitID          string     `json:"service_unit_id"`
	PractitionerID         *string    `json:"practitioner_id,omitempty"`
	PractitionerScheduleID *string    `json:"practitioner_schedule_id,omitempty"`
	AppointmentTime        *time.Time `json:"appointment_time,omitempty"`
	Status                 string     `json:"status"`
	PatientDisplayName     string     `json:"patient_display_name"`
	CheckinCode            string     `json:"checkin_code,omitempty"`
	QueueTicketID          *string    `json:"queue_ticket_id,omitempty"`
	Notes                  *string    `json:"notes,omitempty"`
	CreatedAt              *time.Time `json:"created_at,omitempty"`
	UpdatedAt              *time.Time `json:"updated_at,omitempty"`
}

// UpdateAppointmentStatusRequest is the JSON body for updating an appointment status.
type UpdateAppointmentStatusRequest struct {
	Status string `json:"status"`
}

// validAppointmentTransitions defines the allowed status changes.
var validAppointmentTransitions = map[string][]string{
	"scheduled":  {"checked_in", "cancelled", "no_show"},
	"checked_in": {"queued", "cancelled", "no_show"},
	"queued":     {"completed", "cancelled", "no_show"},
	"completed":  {},
	"cancelled":  {},
	"no_show":    {},
}

func isValidAppointmentTransition(from, to string) bool {
	allowed, ok := validAppointmentTransitions[from]
	if !ok {
		return false
	}
	for _, s := range allowed {
		if s == to {
			return true
		}
	}
	return false
}

// --- Appointment admin handlers ---

// CreateAppointment handles POST /api/v1/admin/appointments (P-19).
//
// An operator books an appointment ON BEHALF of a patient — the walk-in /
// phone case: the patient is at the desk or on the phone and cannot book
// for themselves. This is the endpoint the `appointment.manage` description
// ("Create, update, and cancel appointments; perform digital check-in")
// always claimed existed; before P-19 there was no POST here at all, so
// "Create" was the one word of that description no route could back.
//
// The creation itself runs through createAppointmentRecord, the ONE path the
// citizen booking endpoint uses: same schedule validation (P-03), same
// atomic slot capacity (P-16), same canonical phone + first-name-wins
// upsert semantics at check-in (P-17), same consent row in the same
// transaction (P-18). The differences are the ones this handler owns:
//
//   - Authorization: scope + appointment.manage at the TARGET facility, the
//     same two gates CreateSchedule applies. A reader at facility A who
//     manages only B is refused here; the options endpoint exists so the UI
//     never offers A in the first place, and this is the backstop for a
//     direct POST.
//   - No rate limit: the citizen limiter caps anonymous bookings per phone
//     per day, and an operator booking for patients who called in is not
//     that abuse. The per-patient-per-facility-per-day unique index still
//     applies, so one patient still cannot hold two active bookings for
//     the same facility-day.
//   - No booking confirmation notification: the operator hands the 6-char
//     check-in code to the patient directly (in person or by phone), the
//     same way a walk-in ticket is handed over. The response carries the
//     code for exactly that handover, and the admin handler holds no
//     notification service to fire one with.
//   - patient_account_id stays NULL: the appointment is claimed later by
//     the citizen with code + phone (P-14), exactly like an anonymous
//     citizen booking.
//
// Consent is required, not assumed: the operator takes it in person or on
// the phone and the UI carries an explicit checkbox, so consent_given must
// be true and the consent row is written in the same transaction.
func (h *AdminHandler) CreateAppointment(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logAppointmentAccess(r, actor, "appointment.created", "error", "nil pool", "")
		return
	}

	var req BookAppointmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logAppointmentAccess(r, actor, "appointment.created", "error", "invalid json", "")
		return
	}
	if err := validateBookAppointment(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logAppointmentAccess(r, actor, "appointment.created", "validation_error", err.Error(), "")
		return
	}

	// Normalize phone (canonical +62 form, P-17). validateBookAppointment
	// already ran the same function, so this cannot fail in practice;
	// fail closed anyway rather than storing a raw number.
	phone, err := normalizePhone(req.PatientPhone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logAppointmentAccess(r, actor, "appointment.created", "validation_error", err.Error(), "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
		h.logAppointmentAccess(r, actor, "appointment.created", "error", detail, req.FacilityID)
		return
	}
	facilityID, ferr := uuid.Parse(req.FacilityID)
	if ferr != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logAppointmentAccess(r, actor, "appointment.created", "error", "invalid facility_id", "")
		return
	}
	if !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		h.logAppointmentAccess(r, actor, "appointment.created", "forbidden", "facility_id outside scope", req.FacilityID)
		return
	}
	// Scope alone is not enough: the mutation permission must be held at the
	// supplied target facility, not merely at some other facility in scope.
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "appointment.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		h.logAppointmentAccess(r, actor, "appointment.created", "forbidden", decision.Reason, req.FacilityID)
		return
	}

	result, createErr := createAppointmentRecord(ctx, h.pool, req, phone, nil)
	if createErr != nil {
		msg := createErr.Message
		if createErr.Kind == appointmentCreateDuplicatePatientDay {
			// The shared core words this failure for the citizen
			// ("Anda sudah..."); the operator is booking for someone
			// else, so the subject is the patient.
			msg = "Pasien sudah memiliki janji temu di fasilitas ini pada hari tersebut."
		}
		writeError(w, createErr.Status, msg)
		h.logAppointmentAccess(r, actor, "appointment.created", "error", msg, req.FacilityID)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": BookAppointmentResponse{
			ID:              result.ID,
			CheckinCode:     result.CheckinCode,
			Status:          "scheduled",
			AppointmentTime: result.AppointmentTime.Format(time.RFC3339),
		},
	})
	h.logAppointmentAccess(r, actor, "appointment.created", "ok",
		fmt.Sprintf("facility=%s service_unit=%s schedule=%s", req.FacilityID, req.ServiceUnitID, req.PractitionerScheduleID), req.FacilityID)
	h.logAdminConsentEvent(r, actor, "consent.granted", result.ConsentID, result.ID, result.ConsentTextVersion, result.ConsentTextHash, req.FacilityID)
}

// ListAppointments handles GET /api/v1/admin/appointments.
//
// The route-level appointment.read check is COARSE. The list is restricted to
// the facilities where appointment.read is GRANTED, not merely in scope.
func (h *AdminHandler) ListAppointments(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logAppointmentAccess(r, actor, "appointment.list", "error", "nil pool", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	readSet, _ := h.listFacilityReadSet(r, actor, "appointment.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for appointment.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []appointmentResponse{},
		})
		h.logAppointmentAccess(r, actor, "appointment.list", status, detail, "")
		return
	}

	// COALESCE on both nullable uuid columns, for the same reason as
	// ListSchedules: pgx cannot scan NULL into a Go string, so ONE appointment
	// without a practitioner or without a linked schedule would fail the whole
	// list with 500. The seeded appointment happens to have both set, which is
	// why this was latent; it is the same class of bug, fixed in the same pass.
	query := `SELECT id, facility_id, service_unit_id,
		    COALESCE(practitioner_id, '00000000-0000-0000-0000-000000000000'::uuid),
		    COALESCE(practitioner_schedule_id, '00000000-0000-0000-0000-000000000000'::uuid),
		    appointment_time, status, patient_display_name, patient_display_name_enc,
		    checkin_code, checkin_code_enc, queue_ticket_id,
		    created_at, updated_at
	 FROM appointments`
	args := []any{}
	if !readSet.Unrestricted {
		query += " WHERE facility_id = ANY($1)"
		args = append(args, readSet.IDs)
	}
	query += " ORDER BY appointment_time DESC, updated_at DESC, id DESC"

	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	var results []appointmentResponse
	for rows.Next() {
		var a appointmentResponse
		var namePlain, nameEnc, codePlain, codeEnc *string
		if err := rows.Scan(&a.ID, &a.FacilityID, &a.ServiceUnitID, &a.PractitionerID,
			&a.PractitionerScheduleID, &a.AppointmentTime, &a.Status, &namePlain, &nameEnc,
			&codePlain, &codeEnc, &a.QueueTicketID, &a.CreatedAt, &a.UpdatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data janji temu.")
			h.logAppointmentAccess(r, actor, "appointment.list", "error", err.Error(), "")
			return
		}
		// Sealed fields are opened here, for the authorised operator
		// only. A decrypt failure fails the whole list closed: serving
		// a partial list with silently blank names would hide a key
		// problem behind plausible-looking data.
		name, err := decField("appointments", "patient_display_name", nameEnc, namePlain)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data janji temu.")
			h.logAppointmentAccess(r, actor, "appointment.list", "error", err.Error(), "")
			return
		}
		a.PatientDisplayName = name
		code, err := decField("appointments", "checkin_code", codeEnc, codePlain)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data janji temu.")
			h.logAppointmentAccess(r, actor, "appointment.list", "error", err.Error(), "")
			return
		}
		a.CheckinCode = code
		results = append(results, a)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logAppointmentAccess(r, actor, "appointment.list", "ok", fmt.Sprintf("count=%d", len(results)), "")
}

// UpdateAppointmentStatus handles PATCH /api/v1/admin/appointments/{id}/status.
// Requires the appointment.manage permission.
func (h *AdminHandler) UpdateAppointmentStatus(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "nil pool", "")
		return
	}
	id := extractAppointmentID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID janji temu tidak valid.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "missing id", "")
		return
	}

	var req UpdateAppointmentStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "invalid json", "")
		return
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		writeError(w, http.StatusBadRequest, "Status wajib diisi.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "empty status", "")
		return
	}
	var validStatuses = map[string]bool{
		"scheduled": true, "checked_in": true, "queued": true,
		"completed": true, "cancelled": true, "no_show": true,
	}
	if !validStatuses[status] {
		writeError(w, http.StatusBadRequest, "Status janji temu tidak valid.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "invalid status", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	scope := auth.FacilityScopeForActor(ctx, actor, h.scopeResolver)
	if scope.Err != nil || (!scope.Unrestricted && len(scope.IDs) == 0) {
		detail := "no facilities in scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", detail, "")
		return
	}

	// The appointment facility is resolved from the stored row and the
	// permission check is anchored to it, so appointment.manage granted at
	// another facility cannot drive a transition here.
	if !scope.Unrestricted {
		var appointmentFacility uuid.UUID
		err := h.pool.QueryRow(ctx,
			`SELECT facility_id FROM appointments WHERE id = $1 AND facility_id = ANY($2)`,
			id, scope.IDs).Scan(&appointmentFacility)
		if err != nil {
			if err == pgx.ErrNoRows {
				writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
				h.logAppointmentAccess(r, actor, "appointment.status_updated", "not_found", id, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal mengambil janji temu.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", err.Error(), "")
			return
		}
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "appointment.manage", appointmentFacility); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "not_found", decision.Reason, facilityIDString(&appointmentFacility))
			return
		}
	}

	var current string
	var apptFacility, patientName, patientPhone string
	var namePlain, nameEnc, phonePlain, phoneEnc *string
	selectQuery := `SELECT status, facility_id, patient_display_name, patient_display_name_enc, patient_phone, patient_phone_enc FROM appointments WHERE id = $1`
	selectArgs := []any{id}
	if !scope.Unrestricted {
		selectQuery = `SELECT status, facility_id, patient_display_name, patient_display_name_enc, patient_phone, patient_phone_enc FROM appointments WHERE id = $1 AND facility_id = ANY($2)`
		selectArgs = []any{id, scope.IDs}
	}
	if err := h.pool.QueryRow(ctx, selectQuery, selectArgs...).Scan(&current, &apptFacility, &namePlain, &nameEnc, &phonePlain, &phoneEnc); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "not_found", id, "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal membaca status janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", err.Error(), "")
		return
	}
	// Open the sealed name/phone before any transition: counter
	// check-in hands them to the queue engine, and a decrypt failure
	// must fail closed BEFORE the status flips, not after.
	patientName, err := decField("appointments", "patient_display_name", nameEnc, namePlain)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membaca status janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", err.Error(), apptFacility)
		return
	}
	patientPhone, err = decField("appointments", "patient_phone", phoneEnc, phonePlain)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membaca status janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", err.Error(), apptFacility)
		return
	}
	if !isValidAppointmentTransition(current, status) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Transisi status '%s' → '%s' tidak diizinkan.", current, status))
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", fmt.Sprintf("invalid transition %s->%s", current, status), apptFacility)
		return
	}

	setClause := "status = $1"
	if status == "checked_in" {
		setClause += ", checkin_at = NOW()"
	}
	if status == "completed" {
		setClause += ", completed_at = NOW()"
	}
	if status == "cancelled" {
		setClause += ", cancelled_at = NOW()"
	}

	// Guarded on the status the caller READ, not just on existence. Two
	// concurrent check-ins both read 'scheduled', both pass the in-memory
	// transition check above, and — without this predicate — both UPDATE and
	// both mint a queue ticket, leaving a phantom patient on the board with a
	// burnt number. The public check-in closes the same race with an optimistic
	// guard (AUDIT-1004 in booking.go); the second writer's UPDATE then matches
	// zero rows, and that is reported as a conflict below, not as not-found.
	updateQuery := fmt.Sprintf("UPDATE appointments SET %s, updated_at = NOW() WHERE id = $2 AND status = $3", setClause)
	updateArgs := []any{status, id, current}
	if !scope.Unrestricted {
		updateQuery = fmt.Sprintf("UPDATE appointments SET %s, updated_at = NOW() WHERE id = $3 AND facility_id = ANY($2) AND status = $4", setClause)
		updateArgs = []any{status, scope.IDs, id, current}
	}
	res, err := h.pool.Exec(ctx, updateQuery, updateArgs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui status janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", err.Error(), apptFacility)
		return
	}
	if res.RowsAffected() == 0 {
		// The SELECT above proved the row exists and is in scope, so zero rows
		// here is not "not found" — it is a concurrent request that already
		// moved the status out from under this one. A conflict, not a not-found:
		// "tidak ditemukan" would tell the operator the appointment vanished.
		writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
		h.logAppointmentAccess(r, actor, "appointment.status_updated", "conflict", id, apptFacility)
		return
	}

	// --- Mint a queue ticket for counter check-in (N4) ---
	// The public POST /check-in path already mints a queue number when a
	// citizen checks in digitally; mirror that here so a desk clerk who checks
	// a patient in at the counter does not strand the appointment at checked_in
	// with no queue number — a state with no exit, because a retry can no
	// longer match the scheduled->checked_in transition, so a number could
	// never be minted. On any failure we release the appointment back to
	// scheduled and audit, so a retry can claim it and mint a number.
	var ticketID, formattedNumber string
	if status == "checked_in" && current == "scheduled" {
		if h.queueSvc == nil {
			slog.Error("queue service not configured", "appointment_id", id)
			if _, rbErr := h.rollbackAdminCheckIn(ctx, id); rbErr != nil {
				slog.Error("admin check-in rollback failed",
					"appointment_id", id, "err", rbErr.Error())
			}
			writeError(w, http.StatusInternalServerError, "Layanan antrean tidak tersedia.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "queue service nil", apptFacility)
			return
		}

		genRes, genErr := h.queueSvc.Generate(ctx, service.GenerateInput{
			FacilityID: apptFacility,
			Patient: service.PatientInput{
				FullName: patientName,
				Phone:    patientPhone,
			},
			// Counter check-in of a pre-existing appointment: the guarded
			// transition above already verified the appointment is
			// scheduled and in scope, so the engine must still mint a
			// number even if the facility was deactivated after the
			// appointment was made (P-15).
			CheckInExistingAppointment: true,
		})
		if genErr != nil {
			slog.Error("admin check-in queue generation failed",
				"appointment_id", id, "facility_id", apptFacility, "err", genErr.Error())
			rows, rbErr := h.rollbackAdminCheckIn(ctx, id)
			if rbErr != nil {
				slog.Error("admin check-in rollback failed",
					"appointment_id", id, "err", rbErr.Error())
			} else if rows == 0 {
				slog.Warn("admin rollback guard: appointment no longer in checked_in state",
					"appointment_id", id)
				writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
				h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "rollback guard conflict", apptFacility)
				return
			}

			// An inactive-facility rejection is a state the operator can
			// understand, not a server failure: answer 409 with an honest
			// message, and never paper it over with the dev fallback
			// below. (Unreachable for this call today — the flag above
			// means the engine does not reject check-ins of existing
			// appointments — but the mapping must exist so a future caller
			// without the flag is never answered with a generic 500.)
			if errors.Is(genErr, service.ErrFacilityInactive) {
				writeError(w, http.StatusConflict, "Fasilitas tidak aktif. Nomor antrean tidak dapat dibuat untuk fasilitas ini.")
				h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "facility inactive", apptFacility)
				return
			}

			// dev fallback mirrors the booking path's SIGAP_ENGINE_FALLBACK=dev:
			// re-acquire the scheduled->checked_in transition and mint the ticket
			// locally (the in-memory FakeQueueService answers without touching any
			// database, so the API must persist the row itself).
			if os.Getenv("SIGAP_ENGINE_FALLBACK") == "dev" {
				slog.Warn("SIGAP_ENGINE_FALLBACK=dev: retrying queue generation with FakeQueueService",
					"appointment_id", id)
				ct, acqErr := h.pool.Exec(ctx,
					`UPDATE appointments SET status = 'checked_in', checkin_at = NOW(), updated_at = NOW() WHERE id = $1 AND status = 'scheduled' AND queue_ticket_id IS NULL`,
					id)
				if acqErr != nil {
					slog.Error("admin fallback re-acquire failed",
						"appointment_id", id, "err", acqErr.Error())
					writeError(w, http.StatusInternalServerError, "Gagal memperbarui status check-in.")
					h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "fallback re-acquire failed", apptFacility)
					return
				}
				if ct.RowsAffected() == 0 {
					slog.Warn("admin fallback guard: appointment no longer in scheduled state",
						"appointment_id", id)
					writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
					h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "fallback guard conflict", apptFacility)
					return
				}

				genRes, genErr = service.NewFakeQueueService().Generate(ctx, service.GenerateInput{
					FacilityID: apptFacility,
					Patient: service.PatientInput{
						FullName: patientName,
						Phone:    patientPhone,
					},
				})
				if genErr != nil {
					slog.Error("admin fallback queue generation failed",
						"appointment_id", id, "err", genErr.Error())
					if _, rbErr := h.rollbackAdminCheckIn(ctx, id); rbErr != nil {
						slog.Error("admin check-in rollback failed",
							"appointment_id", id, "err", rbErr.Error())
					}
					writeError(w, http.StatusInternalServerError, "Gagal mengambil nomor antrean.")
					h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "fallback generate failed", apptFacility)
					return
				}

				// No engine issued this ticket, so this process mints the id and
				// stores the row itself (mirrors booking's recordQueueTicket).
				genRes.TicketID = uuid.New().String()
				if err := h.recordAdminQueueTicket(ctx, time.Now(), genRes.TicketID, apptFacility, patientName, patientPhone, genRes.FormattedNumber); err != nil {
					slog.Error("admin fallback ticket insert failed",
						"appointment_id", id, "queue_ticket_id", genRes.TicketID, "err", err.Error())
					if _, rbErr := h.rollbackAdminCheckIn(ctx, id); rbErr != nil {
						slog.Error("admin check-in rollback failed",
							"appointment_id", id, "err", rbErr.Error())
					}
					writeError(w, http.StatusInternalServerError, "Gagal membuat tiket antrean.")
					h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "fallback insert failed", apptFacility)
					return
				}
			} else {
				writeError(w, http.StatusInternalServerError, "Gagal mengambil nomor antrean.")
				h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "queue generate failed", apptFacility)
				return
			}
		}

		// The engine commits queue_tickets against its own DATABASE_URL; when
		// that is not this database the row is invisible here and the foreign
		// key would reject the attach below. Report it rather than fabricate a
		// local row (mirrors booking's verifyQueueTicketVisible reasoning).
		if err := h.verifyAdminQueueTicket(ctx, genRes.TicketID); err != nil {
			slog.Error("queue ticket is not visible in this database; check that the queue engine and the API share one DATABASE_URL",
				"appointment_id", id, "queue_ticket_id", genRes.TicketID, "err", err.Error())
			if _, rbErr := h.rollbackAdminCheckIn(ctx, id); rbErr != nil {
				slog.Error("admin check-in rollback failed",
					"appointment_id", id, "err", rbErr.Error())
			}
			writeError(w, http.StatusServiceUnavailable, "Layanan antrean tidak sinkron. Coba lagi sebentar lagi.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "ticket not visible", apptFacility)
			return
		}

		// Attach the ticket atomically. The guarded predicate makes a duplicate
		// request a no-op: only the request that owns the checked_in row can
		// attach, and once queue_ticket_id is set the transition can no longer
		// be repeated from scheduled.
		ct, attachErr := h.pool.Exec(ctx,
			`UPDATE appointments SET queue_ticket_id = $1, updated_at = NOW() WHERE id = $2 AND status = 'checked_in' AND queue_ticket_id IS NULL`,
			genRes.TicketID, id)
		if attachErr != nil {
			slog.Error("admin check-in ticket attach failed",
				"appointment_id", id, "queue_ticket_id", genRes.TicketID, "err", attachErr.Error())
			if _, rbErr := h.rollbackAdminCheckIn(ctx, id); rbErr != nil {
				slog.Error("admin check-in rollback failed",
					"appointment_id", id, "err", rbErr.Error())
			}
			writeError(w, http.StatusInternalServerError, "Gagal menyelesaikan check-in.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "ticket attach failed", apptFacility)
			return
		}
		if ct.RowsAffected() == 0 {
			slog.Warn("admin check-in attach guard: appointment already has a queue ticket",
				"appointment_id", id)
			writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
			h.logAppointmentAccess(r, actor, "appointment.status_updated", "error", "attach guard conflict", apptFacility)
			return
		}

		ticketID = genRes.TicketID
		formattedNumber = genRes.FormattedNumber
	}

	data := map[string]any{
		"id":         id,
		"status":     status,
		"updated_at": time.Now().UTC(),
	}
	if ticketID != "" {
		data["queue_ticket_id"] = ticketID
		data["formatted_number"] = formattedNumber
	}
	if status == "completed" {
		// Converges on the queue-ticket row when the appointment has
		// a ticket, so completing both records syncs once.
		h.enqueueSatusehatAppointment(ctx, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    data,
	})
	h.logAppointmentAccess(r, actor, "appointment.status_updated", "ok", fmt.Sprintf("%s->%s", current, status), apptFacility)
}

// rollbackAdminCheckIn releases an appointment the admin transition claimed but
// could not attach a queue ticket to. Identical to the public check-in
// rollback: the guard keeps the release idempotent and stops it from undoing a
// concurrent request that already completed. The release runs on a context
// detached from the request (the failure that brought us here is often a
// timeout).
func (h *AdminHandler) rollbackAdminCheckIn(ctx context.Context, id string) (int64, error) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	ct, err := h.pool.Exec(rbCtx,
		`UPDATE appointments SET status = 'scheduled', checkin_at = NULL, updated_at = NOW() WHERE id = $1 AND status = 'checked_in' AND queue_ticket_id IS NULL`, id)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

// verifyAdminQueueTicket confirms the ticket the queue service issued actually
// exists in THIS database before the appointment may reference it. Mirrors
// booking's verifyQueueTicketVisible: a non-UUID id is rejected as a named
// error, and an absent UUID means the engine committed elsewhere — reported,
// never repaired.
func (h *AdminHandler) verifyAdminQueueTicket(ctx context.Context, ticketID string) error {
	if _, err := uuid.Parse(ticketID); err != nil {
		return fmt.Errorf("queue service returned a non-UUID ticket id %q: %w", ticketID, err)
	}

	var exists bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM queue_tickets WHERE id = $1)`, ticketID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("look up queue ticket: %w", err)
	}
	if !exists {
		return fmt.Errorf("queue ticket %s was issued but is not in this database", ticketID)
	}
	return nil
}

// recordAdminQueueTicket inserts a queue ticket this process minted itself.
// Mirrors booking's recordQueueTicket: it exists for exactly one caller — the
// SIGAP_ENGINE_FALLBACK=dev path, where the in-memory FakeQueueService answers
// without touching any database, so the API must persist the ticket.
func (h *AdminHandler) recordAdminQueueTicket(ctx context.Context, now time.Time, ticketID, facilityID, patientName, patientPhone, formattedNumber string) error {
	patientID, err := upsertPatientByPhone(ctx, h.pool, patientName, patientPhone)
	if err != nil {
		return err
	}
	dayStart, dayEnd := serviceDayRange(now)
	_, err = h.pool.Exec(ctx,
		`INSERT INTO queue_tickets (id, facility_id, patient_id, queue_number, formatted_number, status, registered_at, service_date)
		 SELECT $1::uuid, $2::uuid, $3::uuid,
		        (SELECT COALESCE(MAX(qt.queue_number), 0) + 1 FROM queue_tickets qt
		         WHERE qt.facility_id = $2::uuid AND qt.registered_at >= $5 AND qt.registered_at < $6),
		        $4, 'waiting', $7, $8
		 ON CONFLICT (id) DO NOTHING`,
		ticketID, facilityID, patientID, formattedNumber, dayStart, dayEnd, now, serviceDayDate(now))
	return err
}

// AppointmentsRouter dispatches appointment admin requests by method and path suffix.
func (h *AdminHandler) AppointmentsRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Matched BEFORE the list: "options" is a literal sub-path, so
		// without this ordering it would fall through to the list and the
		// form would never learn which facilities it may offer.
		if r.URL.Path == "/api/v1/admin/appointments/options" {
			h.ListAppointmentOptions(w, r)
			return
		}
		h.ListAppointments(w, r)
	case http.MethodPost:
		h.CreateAppointment(w, r)
	case http.MethodPatch:
		h.UpdateAppointmentStatus(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// extractAppointmentID parses the appointment UUID from paths like:
//
//	/api/v1/admin/appointments/{id}/status
func extractAppointmentID(path string) string {
	prefix := "/api/v1/admin/appointments/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	remainder = strings.TrimSuffix(remainder, "/status")
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// logAdminConsentEvent records the consent grant for an operator-created
// appointment as its own resource, mirroring BookingHandler.logConsentEvent
// but with the admin actor — the audit reader can filter
// resource_type=consent and see every grant regardless of which path
// created the appointment.
func (h *AdminHandler) logAdminConsentEvent(r *http.Request, actor identity.Actor, action, consentID, appointmentID, textVersion, textHash, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "consent",
		ResourceID:   consentID,
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status":         "ok",
			"appointment_id": appointmentID,
			"text_version":   textVersion,
			"text_hash":      textHash,
		}),
	})
}

// logAppointmentAccess records an audit event for appointment admin endpoint access.
func (h *AdminHandler) logAppointmentAccess(r *http.Request, actor identity.Actor, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "appointment",
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}
