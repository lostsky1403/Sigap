package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// Appointment mutation options (P-19)
//
// The same domain-answer design as ListScheduleOptions, for the same reason:
// the appointment creation form must offer only facilities the operator can
// actually create appointments at. The read list is filtered by
// `appointment.read`, which an operator can hold at a facility without being
// able to change anything there; deriving editable facilities from it would
// offer exactly the wrong set, and the mutation would be refused with a 403
// after the operator had filled in the form.
//
// So the server answers a DOMAIN question instead of a security question:
//
//     "Which facilities, and which service units within them, may I offer as
//      choices when booking an appointment on a patient's behalf?"
//
// That answer is a list of ids and human-readable names. It carries no role,
// no permission name, no grant, no scope flag, and no user identity.
//
// ADVISORY ONLY. The POST endpoint re-derives its own authorization from the
// submitted facility. An actor whose grant is revoked between this call and
// a later POST still gets 403/404 from the mutation itself. Nothing here is
// a grant.
// ---------------------------------------------------------------------------

// appointmentOptionServiceUnit is one selectable service unit.
//
// FacilityID is the PARENT facility, returned only to preserve the nesting
// relationship the editor renders. It is always a facility that already appears
// in the enclosing facility list, so it discloses nothing new.
type appointmentOptionServiceUnit struct {
	ID         string `json:"id"`
	FacilityID string `json:"facility_id"`
	Name       string `json:"name"`
}

// appointmentOptionFacility is one selectable facility and its service units.
type appointmentOptionFacility struct {
	ID           string                         `json:"id"`
	Name         string                         `json:"name"`
	ServiceUnits []appointmentOptionServiceUnit `json:"service_units"`
}

// appointmentOptionsResponse is the response body.
//
// An empty (non-nil) Facilities slice is meaningful and deliberate: it means
// "you hold appointment.manage at no facility", which the UI renders as a
// capability refusal. It is NOT an authorization error, and returning 403 here
// would be wrong — the caller IS authenticated, and answering 403 would
// reintroduce the "403 is ambiguous" problem this design exists to avoid.
type appointmentOptionsResponse struct {
	Facilities []appointmentOptionFacility `json:"facilities"`
}

// ListAppointmentOptions handles GET /api/v1/admin/appointments/options.
//
// AUTHORIZATION MODEL, precisely:
//
//   - The route registry gates the request COARSELY on `appointment.read`.
//     This is the same gate the appointment LIST uses, so an operator who
//     cannot read appointments cannot discover their options either. It is
//     deliberately NOT `appointment.manage`: gating on manage here would 403
//     the mixed actor — one who manages only facility B but reads both —
//     and would answer a question about permissions with a status code.
//   - The FACILITY-LEVEL filter is the real control, and it is computed from
//     DB-resolved provenance by `AuthorizedFacilityIDsForPermission` with
//     `appointment.manage`. That helper intersects the actor's facility scope
//     with the facilities at which `appointment.manage` is actually granted,
//     so an actor who is an appointment reader at A and an appointment
//     manager at B sees B only.
//
// A flat `actor.HasPermission("appointment.manage")` would return the whole
// scope and reintroduce exactly the Cartesian widening this codebase spent
// Phase 3B0 removing. It is not used here.
func (h *AdminHandler) ListAppointmentOptions(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		h.logAppointmentAccess(r, actor, "appointment.options", "error", "nil pool", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// MANAGE provenance, not read provenance. This single argument is the whole
	// security property of this endpoint.
	manageSet, _ := h.listFacilityReadSet(r, actor, "appointment.manage")
	if manageSet.Err != nil || !manageSet.HasFacilities() {
		// Fail closed with an empty list, never with 403. A scope resolution
		// failure must not become a 500 that looks like a server fault, and it
		// must not become a 403 that the client would have to interpret.
		detail := "no facilities authorized for appointment.manage"
		status := "ok"
		if manageSet.Err != nil {
			detail = "scope resolution failed"
			status = "error"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"data":    appointmentOptionsResponse{Facilities: []appointmentOptionFacility{}},
		})
		h.logAppointmentAccess(r, actor, "appointment.options", status, detail, "")
		return
	}

	facilities, err := h.loadAppointmentOptionFacilities(ctx, manageSet)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil pilihan janji temu.")
		h.logAppointmentAccess(r, actor, "appointment.options", "error", err.Error(), "")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    appointmentOptionsResponse{Facilities: facilities},
	})
	h.logAppointmentAccess(r, actor, "appointment.options", "ok", fmt.Sprintf("count=%d", len(facilities)), "")
}

// loadAppointmentOptionFacilities reads the manageable facilities and their
// service units in a single query, so the two lists cannot be observed at
// different times and produce a service unit whose parent is missing.
func (h *AdminHandler) loadAppointmentOptionFacilities(
	ctx context.Context,
	manageSet auth.FacilityReadSet,
) ([]appointmentOptionFacility, error) {
	const q = `
		SELECT f.id::text, f.name, su.id::text, su.name
		FROM facilities f
		LEFT JOIN service_units su
		       ON su.facility_id = f.id
		      AND su.is_active = true
		WHERE f.is_active = true
		  AND ($1::boolean OR f.id = ANY($2))
		ORDER BY f.name ASC, su.name ASC`

	// A facility with no active service unit still belongs in the list: the
	// editor must be able to show the facility and explain that it has no
	// service yet, rather than silently omitting it. `su.is_active` therefore
	// lives in the JOIN's ON clause, NOT in WHERE — a WHERE predicate on the
	// null-able side of an outer join discards the unmatched rows and silently
	// degrades the LEFT JOIN to an INNER JOIN, which would drop exactly those
	// facilities. The facility row survives with NULL unit columns, and the
	// rebuild below turns it into an entry with an empty service_units list.
	rows, err := h.pool.Query(ctx, q, manageSet.Unrestricted, manageSet.IDs)
	if err != nil {
		return nil, fmt.Errorf("query appointment options: %w", err)
	}
	defer rows.Close()

	facilities := make([]appointmentOptionFacility, 0, len(manageSet.IDs))
	index := make(map[string]int, len(manageSet.IDs))

	for rows.Next() {
		var facilityID, facilityName string
		var unitID, unitName *string
		if err := rows.Scan(&facilityID, &facilityName, &unitID, &unitName); err != nil {
			return nil, fmt.Errorf("scan appointment options: %w", err)
		}

		pos, ok := index[facilityID]
		if !ok {
			pos = len(facilities)
			index[facilityID] = pos
			facilities = append(facilities, appointmentOptionFacility{
				ID:           facilityID,
				Name:         facilityName,
				ServiceUnits: []appointmentOptionServiceUnit{},
			})
		}
		// A NULL service unit row means the facility has none active.
		if unitID == nil || unitName == nil {
			continue
		}
		facilities[pos].ServiceUnits = append(facilities[pos].ServiceUnits, appointmentOptionServiceUnit{
			ID:         *unitID,
			FacilityID: facilityID,
			Name:       *unitName,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate appointment options: %w", err)
	}

	// Facilities only ever enter this slice from a row that passed the
	// is_active filter above, so there is nothing left to prune here.
	return facilities, nil
}
