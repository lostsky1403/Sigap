package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// P-12: practitioner catalog + schedule linking.
// DB-backed, via the same throwaway test_scope schema as the P-11 suite
// (newScopeTestPool applies the full 0001..0019 chain, so the 0019
// practitioner grants are real rows, not a hand-built list).
// ---------------------------------------------------------------------------

// dispatchP12 routes a request to the P-12 routers the way the mux does:
// practitioners and schedules. The actor is attached to the context
// directly, bypassing the middleware chain.
func dispatchP12(h *AdminHandler, method, path, body string, actor identity.Actor) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if body != "" {
		req.Body = nopCloser{Reader: stringReader(body)}
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	switch {
	case strings.HasPrefix(path, "/api/v1/admin/practitioners"):
		h.PractitionersRouter(rec, req)
	case strings.HasPrefix(path, "/api/v1/admin/schedules"):
		h.SchedulesRouter(rec, req)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec
}

func p12Handler(pool *pgxpool.Pool, withAudit bool) *AdminHandler {
	h := NewAdminHandler(pool)
	if withAudit {
		h = h.WithAudit(audit.NewService(pool))
	}
	return h.WithFacilityScopeResolver(auth.NewDBFacilityScope(pool))
}

func decodeP12Practitioner(t *testing.T, body []byte) practitionerResponse {
	t.Helper()
	var resp struct {
		Data practitionerResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode practitioner: %v: %s", err, body)
	}
	return resp.Data
}

func decodeP12Practitioners(t *testing.T, body []byte) []practitionerResponse {
	t.Helper()
	var resp struct {
		Data []practitionerResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode practitioners: %v: %s", err, body)
	}
	if resp.Data == nil {
		return []practitionerResponse{}
	}
	return resp.Data
}

func p12SeedPractitioner(t *testing.T, pool *pgxpool.Pool, facilityID, name string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO practitioners (id, facility_id, display_name, role, is_active)
		 VALUES ($1, $2, $3, 'dokter_umum', true)`,
		id, facilityID, name); err != nil {
		t.Fatalf("seed practitioner %s: %v", name, err)
	}
	return id
}

// p12FacilityAdmin seeds a user as facility_admin AT one facility and
// returns the actor resolved through the real RBAC resolver, so the
// practitioner.manage grant comes from the migration 0019 rows.
func p12FacilityAdmin(t *testing.T, pool *pgxpool.Pool, subject, facilityID string) identity.Actor {
	t.Helper()
	id := p11SeedUser(t, pool, subject)
	seedNamedRoleAtFacility(t, pool, id, "facility_admin", facilityID)
	return dbScopedActor(t, pool, id)
}

func p12AuditCount(t *testing.T, pool *pgxpool.Pool, action, resourceID string) int {
	t.Helper()
	var n int
	// Count only successful mutations: the handler also audits error
	// paths (validation, "no fields", not found) with the same resource
	// id, by design for forensics. Same precedent as P-11
	// (admin_users_test.go filters metadata->>'status').
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = $1 AND resource_id = $2
		  AND metadata ->> 'status' = 'ok'`,
		action, resourceID).Scan(&n); err != nil {
		t.Fatalf("query audit %s: %v", action, err)
	}
	return n
}

func TestPractitioners_CRUD(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	_, admin := p11SuperAdmin(t, pool, "p12-admin-crud")
	facilityID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityID, "Fasilitas P12"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}

	h := p12Handler(pool, true)

	// Empty catalog is a successful empty list, not an error.
	rec := dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty list status=%d: %s", rec.Code, rec.Body.String())
	}
	if got := decodeP12Practitioners(t, rec.Body.Bytes()); len(got) != 0 {
		t.Fatalf("empty list len=%d want 0", len(got))
	}

	// Validation: empty name and bad facility are both 400.
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/practitioners",
		`{"facility_id":"`+facilityID+`","display_name":"  "}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name status=%d want 400", rec.Code)
	}
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/practitioners",
		`{"facility_id":"not-a-uuid","display_name":"Dr. A"}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad facility status=%d want 400", rec.Code)
	}

	// Create.
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/practitioners",
		`{"facility_id":"`+facilityID+`","display_name":"Dr. Siti","role":"dokter_umum"}`, admin)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d: %s", rec.Code, rec.Body.String())
	}
	created := decodeP12Practitioner(t, rec.Body.Bytes())
	if created.DisplayName != "Dr. Siti" || created.Role == nil || *created.Role != "dokter_umum" || !created.IsActive {
		t.Fatalf("created practitioner=%+v", created)
	}

	// Get + list resolve the row.
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/"+created.ID, "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d: %s", rec.Code, rec.Body.String())
	}
	if got := decodeP12Practitioner(t, rec.Body.Bytes()); got.ID != created.ID {
		t.Fatalf("get id=%s want %s", got.ID, created.ID)
	}
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners?facility_id="+facilityID, "", admin)
	if rows := decodeP12Practitioners(t, rec.Body.Bytes()); len(rows) != 1 {
		t.Fatalf("filtered list len=%d want 1", len(rows))
	}

	// Update: rename + clear role + deactivate. Role "" clears to NULL.
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/practitioners/"+created.ID,
		`{"display_name":"Dr. Siti Rahma","role":"","is_active":false}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d: %s", rec.Code, rec.Body.String())
	}
	updated := decodeP12Practitioner(t, rec.Body.Bytes())
	if updated.DisplayName != "Dr. Siti Rahma" || updated.Role != nil || updated.IsActive {
		t.Fatalf("updated practitioner=%+v", updated)
	}

	// Update with no fields is 400; unknown id is 404.
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/practitioners/"+created.ID, `{}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty update status=%d want 400", rec.Code)
	}
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/"+uuid.NewString(), "", admin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown get status=%d want 404", rec.Code)
	}

	// No DELETE in v1: the method is refused, and the row survives.
	rec = dispatchP12(h, http.MethodDelete, "/api/v1/admin/practitioners/"+created.ID, "", admin)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete status=%d want 405", rec.Code)
	}
	var stillThere int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM practitioners WHERE id = $1`, created.ID).Scan(&stillThere); err != nil || stillThere != 1 {
		t.Fatalf("practitioner row after DELETE attempt: count=%d err=%v", stillThere, err)
	}

	// Audit: exactly one successful event per mutation.
	if n := p12AuditCount(t, pool, "practitioner.created", created.ID); n != 1 {
		t.Fatalf("created audit events=%d want 1", n)
	}
	if n := p12AuditCount(t, pool, "practitioner.updated", created.ID); n != 1 {
		t.Fatalf("updated audit events=%d want 1", n)
	}
}

func TestPractitioners_Scope(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA := uuid.NewString()
	facB := uuid.NewString()
	for _, f := range []struct{ id, name string }{{facA, "Fasilitas A"}, {facB, "Fasilitas B"}} {
		if err := seedFacilityByName(ctx, pool, f.id, f.name); err != nil {
			t.Fatalf("seed facility %s: %v", f.name, err)
		}
	}
	pracA := p12SeedPractitioner(t, pool, facA, "Dr. A")
	pracB := p12SeedPractitioner(t, pool, facB, "Dr. B")

	h := p12Handler(pool, false)
	adminA := p12FacilityAdmin(t, pool, "p12-admin-a", facA)

	// List shows only facility A's practitioners.
	rec := dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners", "", adminA)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped list status=%d: %s", rec.Code, rec.Body.String())
	}
	rows := decodeP12Practitioners(t, rec.Body.Bytes())
	if len(rows) != 1 || rows[0].ID != pracA {
		t.Fatalf("scoped list=%v want only %s", rows, pracA)
	}

	// A practitioner at another facility is 404, never materialized.
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/"+pracB, "", adminA)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-facility get status=%d want 404", rec.Code)
	}

	// Creating at another facility is refused; updating there is 404.
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/practitioners",
		`{"facility_id":"`+facB+`","display_name":"Dr. X"}`, adminA)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-facility create status=%d want 403", rec.Code)
	}
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/practitioners/"+pracB,
		`{"display_name":"Dr. X"}`, adminA)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-facility update status=%d want 404", rec.Code)
	}

	// A viewer can read the catalog but cannot change it: practitioner
	// .manage mirrors schedule.manage, which viewers do not hold.
	viewerID := p11SeedUser(t, pool, "p12-viewer")
	seedNamedRoleAtFacility(t, pool, viewerID, "viewer", facA)
	viewer := dbScopedActor(t, pool, viewerID)
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners", "", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer list status=%d want 200", rec.Code)
	}
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/practitioners",
		`{"facility_id":"`+facA+`","display_name":"Dr. X"}`, viewer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create status=%d want 403", rec.Code)
	}

	// A caller with no practitioner.read at all gets an empty list, not
	// an error — the same defence-in-depth shape as the schedule list.
	plain := makeScopedActor(p11SeedUser(t, pool, "p12-plain"), "queue.read")
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners", "", plain)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-permission list status=%d want 200", rec.Code)
	}
	if rows := decodeP12Practitioners(t, rec.Body.Bytes()); len(rows) != 0 {
		t.Fatalf("no-permission list len=%d want 0", len(rows))
	}
}

func TestPractitioners_ScheduleLink(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA := uuid.NewString()
	facB := uuid.NewString()
	for _, f := range []struct{ id, name string }{{facA, "Fasilitas A"}, {facB, "Fasilitas B"}} {
		if err := seedFacilityByName(ctx, pool, f.id, f.name); err != nil {
			t.Fatalf("seed facility %s: %v", f.name, err)
		}
	}
	unitA := seedServiceUnitForFacility(t, pool, facA, "Poli A")
	pracA := p12SeedPractitioner(t, pool, facA, "Dr. A")
	pracB := p12SeedPractitioner(t, pool, facB, "Dr. B")

	h := p12Handler(pool, true)
	adminA := p12FacilityAdmin(t, pool, "p12-admin-link", facA)

	scheduleBody := func(practitionerID string) string {
		return `{"facility_id":"` + facA + `","service_unit_id":"` + unitA +
			`","schedule_date":"2026-12-10","start_time":"08:00","end_time":"12:00",` +
			`"slot_minutes":30,"capacity_per_slot":2,"practitioner_id":"` + practitionerID + `"}`
	}

	// Unknown practitioner, cross-facility practitioner: both 400.
	for _, tc := range []struct{ name, practitioner string }{
		{"unknown", uuid.NewString()},
		{"cross-facility", pracB},
	} {
		rec := dispatchP12(h, http.MethodPost, "/api/v1/admin/schedules", scheduleBody(tc.practitioner), adminA)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s link status=%d want 400: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Same-facility link succeeds and is persisted.
	rec := dispatchP12(h, http.MethodPost, "/api/v1/admin/schedules", scheduleBody(pracA), adminA)
	if rec.Code != http.StatusCreated {
		t.Fatalf("linked create status=%d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode schedule: %v", err)
	}
	var linkedID *string
	if err := pool.QueryRow(ctx,
		`SELECT practitioner_id::text FROM practitioner_schedules WHERE id = $1`,
		created.Data.ID).Scan(&linkedID); err != nil || linkedID == nil || *linkedID != pracA {
		t.Fatalf("stored practitioner=%v want %s err=%v", linkedID, pracA, err)
	}

	// The link is in the audit event for the creation. (Schedule audit
	// events carry no resource_id — the schedule id lives in the detail
	// string — unlike the user/org events, which set it.)
	var detail string
	if err := pool.QueryRow(ctx,
		`SELECT metadata->>'detail' FROM audit_events
		  WHERE action = 'schedule.created' AND metadata->>'detail' LIKE $1
		  ORDER BY occurred_at DESC LIMIT 1`, "%"+created.Data.ID+"%").Scan(&detail); err != nil || !strings.Contains(detail, pracA) {
		t.Fatalf("schedule.created audit detail=%q want practitioner %s (err=%v)", detail, pracA, err)
	}

	// Inactive practitioner cannot be linked to a NEW schedule, and an
	// existing schedule cannot be re-linked to the other facility's
	// practitioner — but it CAN be unlinked.
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/practitioners/"+pracA,
		`{"is_active":false}`, adminA)
	if rec.Code != http.StatusOK {
		t.Fatalf("deactivate status=%d: %s", rec.Code, rec.Body.String())
	}
	rec = dispatchP12(h, http.MethodPost, "/api/v1/admin/schedules", scheduleBody(pracA), adminA)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("inactive link status=%d want 400", rec.Code)
	}
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/schedules/"+created.Data.ID,
		`{"practitioner_id":"`+pracB+`"}`, adminA)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-facility relink status=%d want 400", rec.Code)
	}
	rec = dispatchP12(h, http.MethodPatch, "/api/v1/admin/schedules/"+created.Data.ID,
		`{"practitioner_id":""}`, adminA)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlink status=%d: %s", rec.Code, rec.Body.String())
	}
	var unlinked *string
	if err := pool.QueryRow(ctx,
		`SELECT practitioner_id::text FROM practitioner_schedules WHERE id = $1`,
		created.Data.ID).Scan(&unlinked); err != nil || unlinked != nil {
		t.Fatalf("stored practitioner after unlink=%v want NULL err=%v", unlinked, err)
	}

	// The unlink is in the audit event for the update.
	if err := pool.QueryRow(ctx,
		`SELECT metadata->>'detail' FROM audit_events
		  WHERE action = 'schedule.updated' AND metadata->>'detail' LIKE $1
		  ORDER BY occurred_at DESC LIMIT 1`, "%"+created.Data.ID+"%").Scan(&detail); err != nil || !strings.Contains(detail, "practitioner_unlinked") {
		t.Fatalf("schedule.updated audit detail=%q want practitioner_unlinked (err=%v)", detail, err)
	}
}

func TestPractitioners_Options(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA := uuid.NewString()
	facB := uuid.NewString()
	for _, f := range []struct{ id, name string }{{facA, "Fasilitas A"}, {facB, "Fasilitas B"}} {
		if err := seedFacilityByName(ctx, pool, f.id, f.name); err != nil {
			t.Fatalf("seed facility %s: %v", f.name, err)
		}
	}

	h := p12Handler(pool, false)

	decodeOptions := func(t *testing.T, body []byte) []practitionerOptionFacility {
		t.Helper()
		var resp struct {
			Data practitionerOptionsResponse `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("decode options: %v: %s", err, body)
		}
		if resp.Data.Facilities == nil {
			return []practitionerOptionFacility{}
		}
		return resp.Data.Facilities
	}

	// A facility_admin at A sees only A: manage provenance, not read.
	adminA := p12FacilityAdmin(t, pool, "p12-admin-opts", facA)
	rec := dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/options", "", adminA)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d: %s", rec.Code, rec.Body.String())
	}
	facilities := decodeOptions(t, rec.Body.Bytes())
	if len(facilities) != 1 || facilities[0].ID != facA {
		t.Fatalf("options=%v want only %s", facilities, facA)
	}

	// A viewer reads the catalog but manages nowhere: empty options,
	// never a 403 — the empty list IS the capability answer.
	viewerID := p11SeedUser(t, pool, "p12-viewer-opts")
	seedNamedRoleAtFacility(t, pool, viewerID, "viewer", facA)
	viewer := dbScopedActor(t, pool, viewerID)
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/options", "", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer options status=%d want 200", rec.Code)
	}
	if facilities := decodeOptions(t, rec.Body.Bytes()); len(facilities) != 0 {
		t.Fatalf("viewer options=%v want []", facilities)
	}

	// A global super_admin sees both.
	_, admin := p11SuperAdmin(t, pool, "p12-admin-opts-all")
	rec = dispatchP12(h, http.MethodGet, "/api/v1/admin/practitioners/options", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("super_admin options status=%d: %s", rec.Code, rec.Body.String())
	}
	if facilities := decodeOptions(t, rec.Body.Bytes()); len(facilities) != 2 {
		t.Fatalf("super_admin options=%v want 2 facilities", facilities)
	}
}
