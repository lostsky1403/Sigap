package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// P-12: practitioner catalog (F-16).
//
// The practitioners TABLE exists since migration 0005 and the schedule
// handlers already accept practitioner_id, but until this file there was
// no practitioner API at all: no list, no create, no way for an operator
// to see or correct who a schedule names. A schedule whose practitioner
// is a typed-in UUID is a record the system cannot reason about, so this
// catalog is the precondition for linking schedules to people.
//
// The permission keys these handlers require (practitioner.read,
// practitioner.manage) are codified by migration 0019, granted mirroring
// the schedule pair: read to super_admin, facility_admin, operator,
// viewer; manage to super_admin and facility_admin. Before 0019 a
// route-level practitioner.read check would have failed closed for every
// actor — the RBAC resolver joins the permissions table, and a key with
// no row can never be granted (the same shape of failure migration 0018
// fixed for user/org keys).
//
// NO DELETE in v1, by design. `practitioner_schedules.practitioner_id`
// and `appointments.practitioner_id` are ON DELETE SET NULL, so a hard
// delete would silently unlink every schedule and appointment that names
// the person — destroying the "who practiced" fact the catalog exists to
// preserve — while leaving no trace of who was there. Deactivation via
// PATCH `is_active: false` is the safe path: the row stays, existing
// links keep resolving to a name, and the editor refuses the person for
// NEW links (see validatePractitionerForFacility). This mirrors the
// no-DELETE pattern for schedules and organizations.
//
// NO SENSITIVE PII. The table comment says so and this file enforces it
// by shape: the only fields are display_name (the name as it appears on
// a schedule), role (gelar/spesialisasi, free text), facility, and
// is_active. There is no field for NIK, STR number, address, or personal
// phone, and none may be added here without a new decision.
//
// AUDIT. One event per mutation (create/update), logged AFTER the write
// succeeds and outside any transaction holding a lock on the row — the
// P-11 self-revoke deadlock (a transaction holding FOR UPDATE while the
// audit insert waited on an FK share lock) does not apply here because
// these handlers use single statements, no explicit transaction, and the
// audit call happens after the response is written.

// --- Response types ---

// practitionerResponse is one catalog row. `role` is a pointer so a NULL
// role drops the key, matching the service-unit code/description shape.
type practitionerResponse struct {
	ID          string     `json:"id"`
	FacilityID  string     `json:"facility_id"`
	DisplayName string     `json:"display_name"`
	Role        *string    `json:"role,omitempty"`
	IsActive    bool       `json:"is_active"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

// createPractitionerRequest is the POST /admin/practitioners body.
// facility_id travels in the BODY, not the path, mirroring
// CreateServiceUnit: the handler checks practitioner.manage AT that
// specific facility, which is the real authorization step.
type createPractitionerRequest struct {
	FacilityID  string `json:"facility_id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role,omitempty"`
}

// updatePractitionerRequest is the PATCH /admin/practitioners/{id} body.
// Pointer fields mean "untouched" when absent, mirroring
// UpdateFacilityRequest. `Role` is a **string: nil means untouched, a
// pointer to "" clears the role. facility_id is deliberately NOT
// updatable: moving a practitioner between facilities would silently
// re-parent every schedule that names them.
type updatePractitionerRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	Role        *string `json:"role,omitempty"`
	IsActive    *bool   `json:"is_active,omitempty"`
}

// extractPractitionerID parses the practitioner UUID from paths like
// /api/v1/admin/practitioners/{id}.
func extractPractitionerID(path string) string {
	prefix := "/api/v1/admin/practitioners/"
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

// logPractitionerAccess records an audit event for a practitioner
// endpoint access. ResourceType is "practitioner" and the resource id is
// the practitioner row. facilityID is the single facility the event
// belongs to, or "" (NULL) when no single facility is known.
func (h *AdminHandler) logPractitionerAccess(r *http.Request, actor identity.Actor, action, status, detail, practitionerID, facilityID string) {
	if h.audit == nil {
		return
	}
	md := audit.SanitizeMetadata(map[string]any{
		"status": status,
		"detail": detail,
	})
	if practitionerID != "" {
		md["practitioner_id"] = practitionerID
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "practitioner",
		ResourceID:   practitionerID,
		FacilityID:   facilityID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata:     md,
	})
}

func validateCreatePractitioner(req createPractitionerRequest) error {
	if _, err := uuid.Parse(req.FacilityID); err != nil {
		return fmt.Errorf("ID fasilitas tidak valid.")
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" || len(name) > 100 {
		return fmt.Errorf("Nama praktisi wajib diisi (1–100 karakter).")
	}
	if len(req.Role) > 100 {
		return fmt.Errorf("Gelar/spesialisasi maksimal 100 karakter.")
	}
	return nil
}

func validateUpdatePractitioner(req updatePractitionerRequest) error {
	if req.DisplayName != nil {
		name := strings.TrimSpace(*req.DisplayName)
		if name == "" || len(name) > 100 {
			return fmt.Errorf("Nama praktisi tidak boleh kosong dan maksimal 100 karakter.")
		}
	}
	if req.Role != nil && len(*req.Role) > 100 {
		return fmt.Errorf("Gelar/spesialisasi maksimal 100 karakter.")
	}
	return nil
}

// errPractitionerNotLinked is the sentinel for a practitioner that
// cannot be linked to a schedule: unknown id, inactive, or from another
// facility. Handlers map it to 400; any other error from the check is a
// database failure and maps to 500.
var errPractitionerNotLinked = errors.New("Praktisi tidak ditemukan, tidak aktif, atau bukan dari fasilitas jadwal ini.")

// validatePractitionerForFacility is the link guard shared by the schedule
// create/update handlers: the practitioner must exist, be active, and
// belong to the schedule's own facility. A practitioner from another
// facility, an inactive one, or an unknown id is all the same 400 — the
// message names no row, so it leaks nothing about which of the three
// failed.
func (h *AdminHandler) validatePractitionerForFacility(ctx context.Context, practitionerID string, facilityID uuid.UUID) error {
	var ok bool
	err := h.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM practitioners
		 WHERE id = $1 AND facility_id = $2 AND is_active = true)`,
		practitionerID, facilityID,
	).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return errPractitionerNotLinked
	}
	return nil
}

// ListPractitioners handles GET /api/v1/admin/practitioners.
//
// The route-level practitioner.read check is COARSE. The list is
// restricted to the facilities where practitioner.read is GRANTED, not
// merely in scope — the same rule as ListSchedules.
//
// An optional ?facility_id= narrows to one facility; an unparsable or
// out-of-scope value narrows to nothing (200 + []), never an error, so
// the filter cannot be used to probe whether a facility exists.
//
// The list carries BOTH active and inactive practitioners. That is
// deliberate: the schedule and appointment tables resolve names through
// this list, and a deactivated practitioner still names the schedules
// they practiced. Filtering to active-only here would render those rows
// as "-" — a name the system knows, hidden. The schedule editor filters
// to active practitioners client-side instead.
func (h *AdminHandler) ListPractitioners(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Single-facility audit attribution: the ?facility_id= value when it
	// parses as a UUID, zero otherwise (multi-facility list or an invalid
	// filter). facilityIDString renders a zero UUID as "" (NULL).
	var listFilter uuid.UUID
	filterPresent := false
	if v := strings.TrimSpace(r.URL.Query().Get("facility_id")); v != "" {
		filterPresent = true
		if parsed, err := uuid.Parse(v); err == nil {
			listFilter = parsed
		}
	}

	// The read set is resolved BEFORE any pool access, mirroring
	// ListFacilities: an actor with no authorized facility is answered
	// 200 + [] without ever touching the database.
	readSet, _ := h.listFacilityReadSet(r, actor, "practitioner.read")
	if readSet.Err != nil || !readSet.HasFacilities() {
		detail := "no facilities authorized for practitioner.read"
		status := "ok"
		if readSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    []practitionerResponse{},
		})
		h.logPractitionerAccess(r, actor, "practitioner.list", status, detail, "", facilityIDString(&listFilter))
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logPractitionerAccess(r, actor, "practitioner.list", "error", "nil pool", "", facilityIDString(&listFilter))
		return
	}

	query := `SELECT id, facility_id, display_name, role, is_active,
		 created_at, updated_at
	 FROM practitioners`
	args := []any{}
	var conditions []string
	if !readSet.Unrestricted {
		conditions = append(conditions, "facility_id = ANY($1)")
		args = append(args, readSet.IDs)
	}
	if listFilter != uuid.Nil {
		conditions = append(conditions, fmt.Sprintf("facility_id = $%d", len(args)+1))
		args = append(args, listFilter)
	} else if filterPresent {
		// Unparsable filter narrows to nothing, same as an
		// out-of-scope one: 200 + [], never a probing error.
		conditions = append(conditions, "false")
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY display_name"

	rows, err := h.pool.Query(ctx, query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.list", "error", err.Error(), "", facilityIDString(&listFilter))
		return
	}
	defer rows.Close()

	var results []practitionerResponse
	for rows.Next() {
		var p practitionerResponse
		if err := rows.Scan(&p.ID, &p.FacilityID, &p.DisplayName, &p.Role,
			&p.IsActive, &p.CreatedAt, &p.UpdatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data praktisi.")
			h.logPractitionerAccess(r, actor, "practitioner.list", "error", err.Error(), "", facilityIDString(&listFilter))
			return
		}
		results = append(results, p)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
	h.logPractitionerAccess(r, actor, "practitioner.list", "ok", fmt.Sprintf("count=%d", len(results)), "", facilityIDString(&listFilter))
}

// GetPractitioner handles GET /api/v1/admin/practitioners/{id}.
//
// Detail read semantics: the stored facility_id is resolved first, then
// practitioner.read is authorized AT that facility. A practitioner at a
// facility where the actor has no practitioner.read provenance returns
// 404.
func (h *AdminHandler) GetPractitioner(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractPractitionerID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID praktisi tidak valid.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "error", "missing id", "", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "not_found", "invalid id", id, "")
		return
	}

	// Authorization is resolved BEFORE any pool access, mirroring the
	// list: an actor with no authorized facility is answered 404 without
	// ever touching the database.
	liveActor, scope, _, authorized := h.beginFacilityRead(r, actor, "practitioner.read")
	if !authorized {
		writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "not_found", "no practitioner.read facility authorized", id, "")
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "error", "nil pool", id, "")
		return
	}

	var practitionerFacilityID *uuid.UUID
	if err := h.pool.QueryRow(ctx,
		`SELECT facility_id FROM practitioners WHERE id = $1`, id).Scan(&practitionerFacilityID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
			h.logPractitionerAccess(r, actor, "practitioner.get", "not_found", id, id, "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "error", err.Error(), id, "")
		return
	}

	if decision := auth.AuthorizeFacilityRead(liveActor, scope, "practitioner.read", practitionerFacilityID); !decision.Allowed {
		writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "forbidden", decision.Reason, id, facilityIDString(practitionerFacilityID))
		return
	}

	var p practitionerResponse
	err := h.pool.QueryRow(ctx,
		`SELECT id, facility_id, display_name, role, is_active, created_at, updated_at
		 FROM practitioners WHERE id = $1`, id).
		Scan(&p.ID, &p.FacilityID, &p.DisplayName, &p.Role,
			&p.IsActive, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
			h.logPractitionerAccess(r, actor, "practitioner.get", "not_found", id, id, facilityIDString(practitionerFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.get", "error", err.Error(), id, facilityIDString(practitionerFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    p,
	})
	h.logPractitionerAccess(r, actor, "practitioner.get", "ok", id, id, facilityIDString(practitionerFacilityID))
}

// CreatePractitioner handles POST /api/v1/admin/practitioners.
// Requires practitioner.manage AT the supplied facility.
func (h *AdminHandler) CreatePractitioner(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	var req createPractitionerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "error", "invalid json", "", "")
		return
	}
	if err := validateCreatePractitioner(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logPractitionerAccess(r, actor, "practitioner.created", "validation_error", err.Error(), "", "")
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
		writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "error", detail, "", "")
		return
	}
	facilityID, ferr := uuid.Parse(req.FacilityID)
	if ferr != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "error", "invalid facility_id", "", "")
		return
	}
	if !auth.FacilityScopeResultAllows(scope, facilityID) {
		writeError(w, http.StatusForbidden, "Akses ditolak: fasilitas ini di luar lingkup yang diizinkan.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "forbidden", "facility_id outside scope", "", req.FacilityID)
		return
	}
	// Scope alone is not enough: the mutation permission must be held at
	// the supplied target facility, not merely at some other facility in
	// scope.
	if decision := auth.AuthorizeFacilityMutation(actor, scope, "practitioner.manage", facilityID); !decision.Allowed {
		writeError(w, http.StatusForbidden, "Akses ditolak: izin tidak berlaku untuk fasilitas tujuan.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "forbidden", decision.Reason, "", req.FacilityID)
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "error", "nil pool", "", req.FacilityID)
		return
	}

	var p practitionerResponse
	err := h.pool.QueryRow(ctx,
		`INSERT INTO practitioners (facility_id, display_name, role)
		 VALUES ($1, $2, NULLIF($3, ''))
		 RETURNING id, facility_id, display_name, role, is_active, created_at, updated_at`,
		req.FacilityID, strings.TrimSpace(req.DisplayName), req.Role,
	).Scan(&p.ID, &p.FacilityID, &p.DisplayName, &p.Role,
		&p.IsActive, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membuat praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.created", "error", err.Error(), "", req.FacilityID)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data":    p,
	})
	// Audit AFTER the write, outside any transaction: this handler holds
	// no row lock, so the insert cannot deadlock against the audit
	// insert the way the P-11 role-update transaction did.
	h.logPractitionerAccess(r, actor, "practitioner.created", "ok", p.ID, p.ID, p.FacilityID)
}

// UpdatePractitioner handles PATCH /api/v1/admin/practitioners/{id}.
// Requires practitioner.manage AT the practitioner's stored facility.
func (h *AdminHandler) UpdatePractitioner(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractPractitionerID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID praktisi tidak valid.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", "missing id", "", "")
		return
	}

	var req updatePractitionerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", "invalid json", id, "")
		return
	}
	if err := validateUpdatePractitioner(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.logPractitionerAccess(r, actor, "practitioner.updated", "validation_error", err.Error(), id, "")
		return
	}

	var setClauses []string
	var args []any
	argIdx := 1
	if req.DisplayName != nil {
		setClauses = append(setClauses, fmt.Sprintf("display_name = $%d", argIdx))
		args = append(args, strings.TrimSpace(*req.DisplayName))
		argIdx++
	}
	if req.Role != nil {
		if *req.Role == "" {
			setClauses = append(setClauses, "role = NULL")
		} else {
			setClauses = append(setClauses, fmt.Sprintf("role = $%d", argIdx))
			args = append(args, *req.Role)
			argIdx++
		}
	}
	if req.IsActive != nil {
		setClauses = append(setClauses, fmt.Sprintf("is_active = $%d", argIdx))
		args = append(args, *req.IsActive)
		argIdx++
	}
	if len(setClauses) == 0 {
		writeError(w, http.StatusBadRequest, "Tidak ada data yang diubah.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", "no fields", id, "")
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
		writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", detail, id, "")
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", "nil pool", id, "")
		return
	}

	// Resolve the stored facility so the permission check is anchored to
	// the row being mutated rather than to any client-supplied facility.
	var storedFacilityID *uuid.UUID
	if !scope.Unrestricted {
		var stored uuid.UUID
		err := h.pool.QueryRow(ctx,
			`SELECT facility_id FROM practitioners WHERE id = $1 AND facility_id = ANY($2)`,
			id, scope.IDs).Scan(&stored)
		if err != nil {
			if err == pgx.ErrNoRows {
				writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
				h.logPractitionerAccess(r, actor, "practitioner.updated", "not_found", id, id, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "Gagal mengambil praktisi.")
			h.logPractitionerAccess(r, actor, "practitioner.updated", "error", err.Error(), id, "")
			return
		}
		storedFacilityID = &stored
	}

	if storedFacilityID != nil {
		if decision := auth.AuthorizeFacilityMutation(actor, scope, "practitioner.manage", *storedFacilityID); !decision.Allowed {
			writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
			h.logPractitionerAccess(r, actor, "practitioner.updated", "not_found", decision.Reason, id, facilityIDString(storedFacilityID))
			return
		}
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	// Build the WHERE clause BEFORE the RETURNING list: appending the
	// scope filter after RETURNING would splice it into the returned
	// column list ("updated_at AND facility_id = ANY(...)") and Postgres
	// rejects the timestamp as an AND operand (42804). This bit P-12's
	// TestPractitioners_ScheduleLink: a facility-scoped deactivate 500'd
	// while the unrestricted (super_admin) path stayed green.
	where := fmt.Sprintf("id = $%d", argIdx)
	args = append(args, id)
	if !scope.Unrestricted {
		where += fmt.Sprintf(" AND facility_id = ANY($%d)", argIdx+1)
		args = append(args, scope.IDs)
	}
	query := fmt.Sprintf("UPDATE practitioners SET %s WHERE %s RETURNING id, facility_id, display_name, role, is_active, created_at, updated_at",
		strings.Join(setClauses, ", "), where)

	var p practitionerResponse
	err := h.pool.QueryRow(ctx, query, args...).Scan(
		&p.ID, &p.FacilityID, &p.DisplayName, &p.Role,
		&p.IsActive, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Praktisi tidak ditemukan.")
			h.logPractitionerAccess(r, actor, "practitioner.updated", "not_found", id, id, facilityIDString(storedFacilityID))
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.updated", "error", err.Error(), id, facilityIDString(storedFacilityID))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": p})
	// Audit AFTER the write, outside any transaction (see CreatePractitioner).
	h.logPractitionerAccess(r, actor, "practitioner.updated", "ok", p.ID, p.ID, p.FacilityID)
}

// --- Practitioner mutation options (P-12) ---

// practitionerOptionFacility is one selectable facility for the
// practitioner editor: an id and a name, nothing else. The editor needs
// to know WHERE a practitioner may be created, not why.
type practitionerOptionFacility struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// practitionerOptionsResponse is the response body. An empty (non-nil)
// Facilities slice means "you hold practitioner.manage at no facility",
// which the UI renders as a capability refusal — never a 403.
type practitionerOptionsResponse struct {
	Facilities []practitionerOptionFacility `json:"facilities"`
}

// ListPractitionerOptions handles GET /api/v1/admin/practitioners/options.
//
// The same domain-answer design as ListScheduleOptions: the route
// registry gates coarsely on practitioner.read, and the FACILITY-LEVEL
// filter is the real control, computed from DB-resolved
// practitioner.manage provenance. A reader who manages nowhere gets an
// empty list, not a 403. ADVISORY ONLY: the mutation endpoints re-derive
// authorization from the submitted facility on every call.
func (h *AdminHandler) ListPractitionerOptions(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// The manage set is resolved BEFORE any pool access, mirroring the
	// list: an actor who manages nowhere is answered 200 + [] without
	// ever touching the database.
	manageSet, _ := h.listFacilityReadSet(r, actor, "practitioner.manage")
	if manageSet.Err != nil || !manageSet.HasFacilities() {
		detail := "no facilities authorized for practitioner.manage"
		status := "ok"
		if manageSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    practitionerOptionsResponse{Facilities: []practitionerOptionFacility{}},
		})
		h.logPractitionerAccess(r, actor, "practitioner.options", status, detail, "", "")
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logPractitionerAccess(r, actor, "practitioner.options", "error", "nil pool", "", "")
		return
	}

	rows, err := h.pool.Query(ctx,
		`SELECT id::text, name FROM facilities
		 WHERE is_active = true
		   AND ($1::boolean OR id = ANY($2))
		 ORDER BY name ASC`,
		manageSet.Unrestricted, manageSet.IDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil pilihan praktisi.")
		h.logPractitionerAccess(r, actor, "practitioner.options", "error", err.Error(), "", "")
		return
	}
	defer rows.Close()

	facilities := []practitionerOptionFacility{}
	for rows.Next() {
		var f practitionerOptionFacility
		if err := rows.Scan(&f.ID, &f.Name); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca pilihan praktisi.")
			h.logPractitionerAccess(r, actor, "practitioner.options", "error", err.Error(), "", "")
			return
		}
		facilities = append(facilities, f)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    practitionerOptionsResponse{Facilities: facilities},
	})
	h.logPractitionerAccess(r, actor, "practitioner.options", "ok", fmt.Sprintf("count=%d", len(facilities)), "", "")
}

// PractitionersRouter dispatches practitioner catalog requests by method
// and path suffix, mirroring ServiceUnitsRouter. One dispatcher for both
// the bare and the prefixed path, which is the arrangement that cannot
// shadow (see registerAdminRoutes). There is deliberately no DELETE:
// deactivation via PATCH is_active=false is the only removal path in v1.
func (h *AdminHandler) PractitionersRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		switch r.URL.Path {
		case "/api/v1/admin/practitioners":
			h.ListPractitioners(w, r)
			return
		case "/api/v1/admin/practitioners/options":
			// Matched BEFORE the {id} branch. The sub-path is a literal,
			// so without this ordering "options" would be parsed as a
			// practitioner id and every request would 400 on a valid UUID
			// failure.
			h.ListPractitionerOptions(w, r)
			return
		}
		h.GetPractitioner(w, r)
	case http.MethodPost:
		h.CreatePractitioner(w, r)
	case http.MethodPatch:
		h.UpdatePractitioner(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak diizinkan.")
	}
}
