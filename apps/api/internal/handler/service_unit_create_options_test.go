package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// D1 — Service unit creation: the missing admin UI, proved at the API level
// ---------------------------------------------------------------------------
//
// The browser test of 8 Dec 2026 found no way to create a service unit from
// any admin page: the "Unit layanan" dropdown stayed empty in both the
// schedule editor and the appointment form, so no schedule, no appointment
// and no check-in code could be made. The create endpoint itself already
// existed (`POST /api/v1/admin/service-units`, `schedule.manage` at the
// target facility) — only the UI was missing.
//
// These tests prove the server half of the fixed flow end to end: a unit
// created through the handler appears in BOTH dropdown sources (schedule
// options and appointment options) for that facility, is active on
// creation, and is listed by the admin list the schedules table joins
// against. The negative cases prove the refusal side: no schedule.manage
// at the facility, or invalid input, creates nothing.
//
// The web half (the editor, the button, the options reload) is covered by
// serviceUnitForm.test.ts and the proxy-contracts test, which already pins
// POST /api/v1/admin/service-units to its +server.ts.

// optionsUnitsBody is the decoded wire shape shared by the schedule and
// appointment options endpoints: facilities with their active units nested.
type optionsUnitsBody struct {
	Data struct {
		Facilities []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			ServiceUnits []struct {
				ID         string `json:"id"`
				FacilityID string `json:"facility_id"`
				Name       string `json:"name"`
			} `json:"service_units"`
		} `json:"facilities"`
	} `json:"data"`
}

func getOptionsUnits(t *testing.T, h *AdminHandler, path string, actor identity.Actor) optionsUnitsBody {
	t.Helper()
	rec := adminScopeRequest(t, h, http.MethodGet, path, "", actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("options %s: got %d want 200: %s", path, rec.Code, rec.Body.String())
	}
	var body optionsUnitsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal options %s: %v", path, err)
	}
	return body
}

// optionsUnitsFor returns the service units nested under one facility in an
// options payload, failing the test when the facility itself is absent.
func optionsUnitsFor(t *testing.T, body optionsUnitsBody, facID string) []struct {
	ID         string `json:"id"`
	FacilityID string `json:"facility_id"`
	Name       string `json:"name"`
} {
	t.Helper()
	for _, f := range body.Data.Facilities {
		if f.ID == facID {
			return f.ServiceUnits
		}
	}
	t.Fatalf("facility %s missing from options payload: %+v", facID, body.Data.Facilities)
	return nil
}

func TestServiceUnitCreate_AppearsInScheduleAndAppointmentOptions(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas D1"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	ah, actor := p19SuperAdmin(t, pool, ctx)

	// Precondition: the facility is manageable but has no unit yet, so
	// both dropdowns are empty for it — the exact browser-test state.
	for _, path := range []string{
		"/api/v1/admin/schedules/options",
		"/api/v1/admin/appointments/options",
	} {
		units := optionsUnitsFor(t, getOptionsUnits(t, ah, path, actor), facID)
		if len(units) != 0 {
			t.Fatalf("precondition: %s lists %d unit(s) for the facility, want 0", path, len(units))
		}
	}

	body := fmt.Sprintf(`{"facility_id":%q,"name":"Poli Umum","code":"PU"}`, facID)
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/service-units", body, actor)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: got %d want 201: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created unit: %v", err)
	}
	if created.Data.ID == "" {
		t.Fatalf("create returned no id: %s", rec.Body.String())
	}
	if _, err := uuid.Parse(created.Data.ID); err != nil {
		t.Fatalf("create returned non-UUID id %q: %v", created.Data.ID, err)
	}

	// A new unit starts active: the schema defaults is_active to TRUE and
	// the handler never takes it, so both options queries (which join on
	// is_active) and public booking must offer it immediately.
	var isActive bool
	if err := pool.QueryRow(ctx,
		`SELECT is_active FROM service_units WHERE id = $1`, created.Data.ID).Scan(&isActive); err != nil {
		t.Fatalf("read created unit: %v", err)
	}
	if !isActive {
		t.Errorf("created unit is_active=false, want true (new units must be offered at once)")
	}

	// The unit is now in the schedule editor's dropdown source...
	assertOptionsContainUnit(t, ah, actor, "/api/v1/admin/schedules/options", facID, created.Data.ID, "Poli Umum")
	// ...and in the appointment form's dropdown source.
	assertOptionsContainUnit(t, ah, actor, "/api/v1/admin/appointments/options", facID, created.Data.ID, "Poli Umum")

	// ...and in the admin list the schedules table joins names against.
	rec = adminScopeRequest(t, ah, http.MethodGet, "/api/v1/admin/service-units", "", actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("list units: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal unit list: %v", err)
	}
	found := false
	for _, u := range list.Data {
		if u.ID == created.Data.ID && u.Name == "Poli Umum" {
			found = true
		}
	}
	if !found {
		t.Errorf("created unit %s not in admin list: %s", created.Data.ID, rec.Body.String())
	}
}

// assertOptionsContainUnit fails unless the options payload at path nests
// the unit (by id and name) under the facility.
func assertOptionsContainUnit(t *testing.T, h *AdminHandler, actor identity.Actor, path, facID, unitID, unitName string) {
	t.Helper()
	units := optionsUnitsFor(t, getOptionsUnits(t, h, path, actor), facID)
	for _, u := range units {
		if u.ID == unitID {
			if u.Name != unitName {
				t.Errorf("%s: unit %s has name %q, want %q", path, unitID, u.Name, unitName)
			}
			if u.FacilityID != facID {
				t.Errorf("%s: unit %s has facility_id %q, want %q", path, unitID, u.FacilityID, facID)
			}
			return
		}
	}
	t.Errorf("%s: created unit %s (%s) missing from options for facility %s; units=%v",
		path, unitID, unitName, facID, units)
}

func TestServiceUnitCreate_ForbiddenWithoutScheduleManage(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas D1 Baca"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	readerID := uuid.NewString()
	if err := seedAppUser(ctx, pool, readerID, "d1-options-reader"); err != nil {
		t.Fatalf("seed reader: %v", err)
	}
	// schedule.read at the facility, but NOT schedule.manage: the actor is
	// in scope at the facility, so the refusal must be a 403 (permission
	// not granted at facility), not a 404 (out of scope).
	if err := seedUserRoles(ctx, pool, readerID, facID, []string{"schedule.read"}); err != nil {
		t.Fatalf("seed reader role: %v", err)
	}
	ah := scopedHandler(pool)
	actor := dbScopedActor(t, pool, readerID)

	body := fmt.Sprintf(`{"facility_id":%q,"name":"Poli Umum"}`, facID)
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/service-units", body, actor)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create without schedule.manage: got %d want 403: %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM service_units`).Scan(&n); err != nil {
		t.Fatalf("count units: %v", err)
	}
	if n != 0 {
		t.Errorf("refused create left %d unit(s) in the database, want 0", n)
	}
}

func TestServiceUnitCreate_InvalidInputRejected(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas D1 Validasi"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	ah, actor := p19SuperAdmin(t, pool, ctx)

	cases := map[string]string{
		"empty name":    fmt.Sprintf(`{"facility_id":%q,"name":"   "}`, facID),
		"name too long": fmt.Sprintf(`{"facility_id":%q,"name":%q}`, facID, strings.Repeat("a", 101)),
		"bad facility":  `{"facility_id":"not-a-uuid","name":"Poli Umum"}`,
		"code too long": fmt.Sprintf(`{"facility_id":%q,"name":"Poli Umum","code":%q}`, facID, strings.Repeat("c", 21)),
	}
	for name, body := range cases {
		rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/service-units", body, actor)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d want 400: %s", name, rec.Code, rec.Body.String())
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM service_units`).Scan(&n); err != nil {
		t.Fatalf("count units: %v", err)
	}
	if n != 0 {
		t.Errorf("refused creates left %d unit(s) in the database, want 0", n)
	}
}
