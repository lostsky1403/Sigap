package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The public facility catalog wire contract.
//
// This file is the guard rail for the Phase 3B2.1 additive change that put
// `type` on the public wire, extended by P-08 with the public contact info
// (address, region, phone) and today's opening window. It is written as an
// allowlist test rather than a "contains type" test on purpose: the danger
// of exposing one more field on a public endpoint is that the *next* field
// follows, and each addition looks individually reasonable. Pinning the
// complete key set means any future addition has to edit this file and be
// argued for explicitly, which is the point.
//
// The absence assertions are the load-bearing ones. `type` is a public
// classification, so exposing it is safe. Address and phone are the
// facility's public contact info (P-08): a catalog that hides the address
// cannot tell a citizen where to go. `total_beds` and `available_beds`
// look equally harmless and are not: they are operational data an operator
// maintains by hand, and a stale bed count on a public page reads as a live
// claim about a real hospital.

// facilityTypeEnumValues is the exact set the facility_type column accepts,
// read from 0001_init.sql. Used to assert the wire value is a real enum member
// rather than a free-text string the handler happened to emit.
var facilityTypeEnumValues = []string{"puskesmas", "rumah_sakit"}

// adminOnlyFacilityFields are fields the admin API returns that the public
// catalog must never carry. Sourced from facilityResponse in admin.go.
// Address, region, and phone are NOT here: P-08 makes them public contact
// info, so they left this list deliberately.
var adminOnlyFacilityFields = []string{
	"total_beds",
	"available_beds",
	"created_at",
	"updated_at",
}

// alwaysPresentPublicFacilityFields is the complete key set every public
// catalog row carries. Optional fields (latitude, longitude, distance_km,
// today_open, today_close) are omitempty on the wire and are asserted by
// their own tests, not here: a facility without coordinates or without a
// schedule today legitimately lacks them.
var alwaysPresentPublicFacilityFields = []string{
	"id", "name", "short_code", "type", "is_active",
	"address", "kecamatan", "kabupaten_kota", "provinsi", "phone",
}

func setupCatalogTest(t *testing.T) (*pgxpool.Pool, *CatalogHandler) {
	t.Helper()
	dbURL := os.Getenv("SIGAP_DATABASE_URL")
	if dbURL == "" {
		t.Skip("SIGAP_DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("failed to connect to test database: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool, NewCatalogHandler(pool)
}

// seedCatalogFacility inserts one facility with a known type and isActive, and
// removes it afterwards so the public catalog a citizen sees is not polluted
// by test rows.
func seedCatalogFacility(t *testing.T, pool *pgxpool.Pool, name, facilityType string, isActive bool) string {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi,
			phone, total_beds, available_beds, short_code, is_active)
		 VALUES ($1, $2, $3, 'Jl. Uji No. 1', 'Kec. Uji', 'Kab. Uji', 'Prov. Uji',
			'021-9999999', 42, 17, 'UJI', $4)`,
		id, name, facilityType, isActive)
	if err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	t.Cleanup(func() {
		// ON DELETE RESTRICT on children means a stray dependent row would fail
		// cleanup and leave the fixture behind; the test ids are unique so a
		// hard delete is safe.
		_, _ = pool.Exec(context.Background(), `DELETE FROM facilities WHERE id = $1`, id)
	})
	return id
}

// callPublicFacilities issues the public request with no credentials at all.
func callPublicFacilities(t *testing.T, h *CatalogHandler) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/public/facilities", nil)
	// No Authorization header, no session, no identity in context. If this
	// endpoint ever grows an auth dependency, this test fails rather than the
	// public catalog quietly becoming private.
	rec := httptest.NewRecorder()
	h.ListPublicFacilities(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var envelope map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return rec.Code, envelope
}

func publicFacilityRows(t *testing.T, envelope map[string]any) []map[string]any {
	t.Helper()
	raw, ok := envelope["data"]
	if !ok {
		t.Fatalf("envelope has no data key: %v", envelope)
	}
	// The frontend normalizes `data: null` to []. The backend may legitimately
	// answer null when a query matches zero rows, so the test accepts both
	// shapes rather than demanding one and breaking the other.
	if raw == nil {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("data is not a list: %T", raw)
	}
	rows := make([]map[string]any, 0, len(list))
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("data item is not an object: %T", item)
		}
		rows = append(rows, row)
	}
	return rows
}

// A. The response carries exactly the always-present public fields.
// Optional fields (latitude, longitude, distance_km, today_open,
// today_close) are omitempty and asserted by their own tests.
func TestListPublicFacilities_ExactFieldSet(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Kontrak Field", "puskesmas", true)

	_, envelope := callPublicFacilities(t, h)
	rows := publicFacilityRows(t, envelope)
	if len(rows) == 0 {
		t.Fatal("expected at least one facility")
	}

	for _, row := range rows {
		got := make([]string, 0, len(row))
		for key := range row {
			got = append(got, key)
		}
		sort.Strings(got)
		want := append([]string(nil), alwaysPresentPublicFacilityFields...)
		sort.Strings(want)

		// Compare the whole key set, not a subset. An extra key fails here
		// even though every allowed key is present.
		if len(got) != len(want) {
			t.Fatalf("field set drifted.\n got: %v\nwant: %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("field set drifted.\n got: %v\nwant: %v", got, want)
			}
		}
	}
}

// B. `type` is a real facility_type enum value on every row.
func TestListPublicFacilities_TypeIsEnumValue(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Enum A", "rumah_sakit", true)
	seedCatalogFacility(t, pool, "Faskes Enum B", "puskesmas", true)

	_, envelope := callPublicFacilities(t, h)
	rows := publicFacilityRows(t, envelope)
	if len(rows) == 0 {
		t.Fatal("expected seeded facilities")
	}

	valid := make(map[string]bool, len(facilityTypeEnumValues))
	for _, v := range facilityTypeEnumValues {
		valid[v] = true
	}
	for _, row := range rows {
		raw, ok := row["type"]
		if !ok {
			t.Fatal("row is missing the type field")
		}
		value, ok := raw.(string)
		if !ok {
			t.Fatalf("type is not a string: %T", raw)
		}
		if !valid[value] {
			t.Errorf("type %q is not a facility_type enum value %v", value, facilityTypeEnumValues)
		}
	}
}

// The wire value is the database enum verbatim, not a translated display
// string. The frontend owns human labels; if the server started emitting
// "Puskesmas" instead of "puskesmas", the client-side filter would silently
// match nothing.
func TestListPublicFacilities_TypeIsWireValueNotLabel(t *testing.T) {
	pool, h := setupCatalogTest(t)
	id := seedCatalogFacility(t, pool, "Faskes Nilai Wire", "puskesmas", true)

	_, envelope := callPublicFacilities(t, h)
	for _, row := range publicFacilityRows(t, envelope) {
		if row["id"] != id {
			continue
		}
		if got := row["type"]; got != "puskesmas" {
			t.Fatalf("expected the raw enum value 'puskesmas', got %v", got)
		}
	}
}

// C. Only active facilities are returned.
func TestListPublicFacilities_ExcludesInactive(t *testing.T) {
	pool, h := setupCatalogTest(t)
	activeID := seedCatalogFacility(t, pool, "Faskes Aktif", "puskesmas", true)
	inactiveID := seedCatalogFacility(t, pool, "Faskes Nonaktif", "rumah_sakit", false)

	_, envelope := callPublicFacilities(t, h)
	var sawInactive bool
	for _, row := range publicFacilityRows(t, envelope) {
		switch row["id"] {
		case activeID:
			if row["is_active"] != true {
				t.Error("the active facility reported is_active false")
			}
		case inactiveID:
			sawInactive = true
		}
	}
	if sawInactive {
		t.Error("an inactive facility was returned by the public catalog")
	}
}

// D. Sensitive and admin-only fields remain absent.
func TestListPublicFacilities_NoAdminOnlyFields(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Tanpa Rahasia", "rumah_sakit", true)

	_, envelope := callPublicFacilities(t, h)
	rows := publicFacilityRows(t, envelope)
	if len(rows) == 0 {
		t.Fatal("expected at least one facility")
	}

	for _, row := range rows {
		for _, forbidden := range adminOnlyFacilityFields {
			if _, present := row[forbidden]; present {
				t.Errorf("public row leaked admin-only field %q", forbidden)
			}
		}
	}
}

// D (structural). The exact-key-set test above already fails on any extra
// field; this one names the specific ones so a regression message says what
// leaked rather than just "field set drifted". Bed counts are the ones that
// must never leak: address and phone left this list with P-08, deliberately,
// because they are the facility's public contact info.
func TestListPublicFacilities_ExplicitlyNoBedCounts(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Bebas Informasi", "rumah_sakit", true)

	_, envelope := callPublicFacilities(t, h)
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// A substring check on the encoded body catches a field that is serialized
	// under a name the allowlist test did not anticipate.
	body := string(raw)
	for _, forbidden := range []string{
		"total_beds", "available_beds",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("public response body contains %q", forbidden)
		}
	}
}

// E. The endpoint is reachable with no authentication whatsoever.
func TestListPublicFacilities_NoAuthRequired(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Publik", "puskesmas", true)

	// callPublicFacilities sends a bare request with no Authorization header
	// and no identity in context. Reaching 200 here is the assertion.
	status, envelope := callPublicFacilities(t, h)
	if status != http.StatusOK {
		t.Fatalf("public catalog returned %d without credentials", status)
	}
	if envelope["success"] != true {
		t.Errorf("expected success:true, got %v", envelope["success"])
	}
}

// F. Zero-row behaviour stays compatible with the frontend normalization.
func TestListPublicFacilities_EmptyCatalogIsNullOrEmpty(t *testing.T) {
	pool, h := setupCatalogTest(t)
	ctx := context.Background()

	// Isolate the query: deactivate everything, then restore. Using a
	// transaction-scoped flag would not work because the handler uses its own
	// pool, so this brackets the whole table and puts it back afterwards.
	rows, err := pool.Query(ctx, `SELECT id, is_active FROM facilities`)
	if err != nil {
		t.Fatalf("read facilities: %v", err)
	}
	type prior struct {
		id  string
		act bool
	}
	var restore []prior
	for rows.Next() {
		var p prior
		if err := rows.Scan(&p.id, &p.act); err != nil {
			t.Fatalf("scan: %v", err)
		}
		restore = append(restore, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	t.Cleanup(func() {
		for _, p := range restore {
			_, _ = pool.Exec(context.Background(),
				`UPDATE facilities SET is_active = $2 WHERE id = $1`, p.id, p.act)
		}
	})

	if _, err := pool.Exec(ctx, `UPDATE facilities SET is_active = false`); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/public/facilities", nil)
	rec := httptest.NewRecorder()
	h.ListPublicFacilities(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for an empty catalog, got %d", rec.Code)
	}

	var envelope map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Go encodes a nil slice as `data: null`. The web client normalizes both
	// null and [] to an empty array, so the only real requirement is a 200 with
	// a data key. Asserting a specific shape here would break the other
	// legitimate encoding for no benefit.
	if _, ok := envelope["data"]; !ok {
		t.Fatal("empty response has no data key")
	}
	if envelope["success"] != true {
		t.Errorf("expected success:true, got %v", envelope["success"])
	}
	// And the decoded helper must tolerate it, proving the two shapes converge.
	if got := publicFacilityRows(t, envelope); len(got) != 0 {
		t.Errorf("expected zero rows for an empty catalog, got %d", len(got))
	}
}

// A service unit with no code must not fail the whole catalog response.
//
// `service_units.code` is nullable, and most seeded units leave it NULL: the
// code is an operator-assigned shorthand, not something the system needs to
// function. The handler scanned it into a plain string, so the first NULL
// aborted the scan and the endpoint answered 500 — taking the booking
// dropdown down for every facility, not just the one with the un-coded unit.
//
// This is the exact shape of the defect the live database exposed: 6 of 8
// active units had a NULL code, so the endpoint was 100% broken while the
// facilities endpoint beside it was fine.
func TestPublicServiceUnits_ToleratesNullCode(t *testing.T) {
	pool, h := setupCatalogTest(t)
	ctx := context.Background()

	facilityID := seedCatalogFacility(t, pool, "Puskesmas Uji Kode Null", "puskesmas", true)

	codedID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name, code, is_active)
		 VALUES ($1, $2, 'Poli Berkode', 'BER-KODE', true)`, codedID, facilityID); err != nil {
		t.Fatalf("seed coded unit: %v", err)
	}
	// The NULL-code row is the one under test: it is seeded second so a scan
	// failure surfaces after at least one good row, which is how it happens in
	// production.
	nullID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name, code, is_active)
		 VALUES ($1, $2, 'Poli Tanpa Kode', NULL, true)`, nullID, facilityID); err != nil {
		t.Fatalf("seed null-code unit: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM service_units WHERE id = ANY($1)`, []string{codedID, nullID})
	})

	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/public/service-units?facility_id="+facilityID, nil)
	rec := httptest.NewRecorder()
	h.ListPublicServiceUnits(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with a NULL code present, got %d: %s", rec.Code, rec.Body.String())
	}

	var envelope struct {
		Success bool `json:"success"`
		Data    []struct {
			ID   string `json:"id"`
			Code string `json:"code"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !envelope.Success {
		t.Error("expected success:true")
	}
	if len(envelope.Data) != 2 {
		t.Fatalf("expected both units, got %d", len(envelope.Data))
	}

	byID := map[string]string{}
	for _, u := range envelope.Data {
		byID[u.ID] = u.Code
	}
	if got := byID[codedID]; got != "BER-KODE" {
		t.Errorf("coded unit: expected BER-KODE, got %q", got)
	}
	// The absence is carried as "", not omitted and not null: the web client
	// types this field as `code: string`.
	if got, present := byID[nullID]; !present || got != "" {
		t.Errorf("null-code unit: expected an empty-string code, got %q (present=%v)", got, present)
	}
}

// ---------------------------------------------------------------------------
// P-08: public contact info, distance, today's hours, facility detail.
// ---------------------------------------------------------------------------

// seedCatalogFacilityGeo inserts a facility with coordinates and a demo
// flag. Latitude/longitude may be nil (no coordinates). Cleanup deletes the
// facility, which cascades to its service units and schedules.
func seedCatalogFacilityGeo(t *testing.T, pool *pgxpool.Pool, name, facilityType string, isActive bool, lat, lon *float64, isDemo bool) string {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi,
			phone, total_beds, available_beds, short_code, is_active, latitude, longitude, is_demo)
		 VALUES ($1, $2, $3, 'Jl. Uji No. 1', 'Kec. Uji', 'Kab. Uji', 'Prov. Uji',
			'021-9999999', 42, 17, 'UJI', $4, $5, $6, $7)`,
		id, name, facilityType, isActive, lat, lon, isDemo)
	if err != nil {
		t.Fatalf("seed geo facility: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM facilities WHERE id = $1`, id)
	})
	return id
}

// seedCatalogUnit inserts one active service unit for a facility.
func seedCatalogUnit(t *testing.T, pool *pgxpool.Pool, facilityID, name, code string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO service_units (id, facility_id, name, code, description, is_active)
		 VALUES ($1, $2, $3, $4, $5, true)`,
		id, facilityID, name, code, "Unit uji "+name)
	if err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	return id
}

// seedCatalogScheduleToday inserts one active schedule 09:00–12:00 for
// today (WIB) on a unit. No practitioner: the admin UI creates schedules
// without one, and P-08 shows hours per unit, never a doctor name.
func seedCatalogScheduleToday(t *testing.T, pool *pgxpool.Pool, facilityID, unitID string) string {
	t.Helper()
	id := uuid.NewString()
	today := serviceDayDate(time.Now())
	_, err := pool.Exec(context.Background(),
		`INSERT INTO practitioner_schedules (id, facility_id, practitioner_id, service_unit_id,
		        schedule_date, start_time, end_time, slot_minutes, capacity_per_slot, is_active)
		 VALUES ($1, $2, NULL, $3, $4, '09:00', '12:00', 30, 3, true)`,
		id, facilityID, unitID, today)
	if err != nil {
		t.Fatalf("seed schedule: %v", err)
	}
	return id
}

// callPublicFacilitiesPath issues a public catalog request for an arbitrary
// path (query strings included) with no credentials at all.
func callPublicFacilitiesPath(t *testing.T, h *CatalogHandler, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ListPublicFacilities(rec, req)

	var envelope map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return rec.Code, envelope
}

// rowByID finds one catalog row by id, failing the test when it is absent.
func rowByID(t *testing.T, rows []map[string]any, id string) map[string]any {
	t.Helper()
	for _, row := range rows {
		if row["id"] == id {
			return row
		}
	}
	t.Fatalf("no catalog row with id %s in %d rows", id, len(rows))
	return nil
}

// F. The public contact info carries the seeded values.
func TestListPublicFacilities_ContactInfoPublic(t *testing.T) {
	pool, h := setupCatalogTest(t)
	id := seedCatalogFacility(t, pool, "Faskes Kontak Publik", "puskesmas", true)

	_, envelope := callPublicFacilities(t, h)
	row := rowByID(t, publicFacilityRows(t, envelope), id)
	for key, want := range map[string]string{
		"address":        "Jl. Uji No. 1",
		"kecamatan":      "Kec. Uji",
		"kabupaten_kota": "Kab. Uji",
		"provinsi":       "Prov. Uji",
		"phone":          "021-9999999",
	} {
		if got, ok := row[key].(string); !ok || got != want {
			t.Errorf("field %q: got %v, want %q", key, row[key], want)
		}
	}
}

// G. Distance: with ?lat&lon the row carries distance_km and the list is
// nearest-first; without coordinates the key is absent on every row.
func TestListPublicFacilities_DistanceWithCoords(t *testing.T) {
	pool, h := setupCatalogTest(t)
	nearLat, nearLon := -6.2000, 106.8000
	farLat, farLon := -6.9000, 107.6000
	nearID := seedCatalogFacilityGeo(t, pool, "Faskes Dekat", "puskesmas", true, &nearLat, &nearLon, false)
	farID := seedCatalogFacilityGeo(t, pool, "Faskes Jauh", "rumah_sakit", true, &farLat, &farLon, false)
	noCoordID := seedCatalogFacility(t, pool, "Faskes Tanpa Koordinat", "puskesmas", true)

	_, envelope := callPublicFacilitiesPath(t, h, "/api/v1/public/facilities?lat=-6.2&lon=106.8")
	rows := publicFacilityRows(t, envelope)
	near := rowByID(t, rows, nearID)
	far := rowByID(t, rows, farID)
	noCoord := rowByID(t, rows, noCoordID)

	nearDist, ok := near["distance_km"].(float64)
	if !ok {
		t.Fatalf("near row has no numeric distance_km: %v", near["distance_km"])
	}
	// Same point as the query: a rounding-level distance, not a city away.
	if nearDist > 0.01 {
		t.Errorf("near row distance_km = %v, want ~0", nearDist)
	}
	farDist, ok := far["distance_km"].(float64)
	if !ok {
		t.Fatalf("far row has no numeric distance_km: %v", far["distance_km"])
	}
	if farDist < 50 {
		t.Errorf("far row distance_km = %v, want > 50", farDist)
	}
	if _, present := noCoord["distance_km"]; present {
		t.Errorf("facility without coordinates carries distance_km %v", noCoord["distance_km"])
	}
	// Nearest first: the near row must precede the far row in the list.
	nearIdx, farIdx := -1, -1
	for i, row := range rows {
		switch row["id"] {
		case nearID:
			nearIdx = i
		case farID:
			farIdx = i
		}
	}
	if nearIdx < 0 || farIdx < 0 || nearIdx > farIdx {
		t.Errorf("list is not nearest-first: near at %d, far at %d", nearIdx, farIdx)
	}

	// Without coordinates there is no distance on any row.
	_, plain := callPublicFacilities(t, h)
	for _, row := range publicFacilityRows(t, plain) {
		if _, present := row["distance_km"]; present {
			t.Errorf("row without ?lat&lon carries distance_km %v", row["distance_km"])
		}
	}
}

// H. Invalid coordinates are a 400, not a silent ignore.
func TestListPublicFacilities_InvalidCoords(t *testing.T) {
	pool, h := setupCatalogTest(t)
	seedCatalogFacility(t, pool, "Faskes Koordinat", "puskesmas", true)

	for _, path := range []string{
		"/api/v1/public/facilities?lat=abc&lon=106.8",
		"/api/v1/public/facilities?lat=-6.2",
		"/api/v1/public/facilities?lat=0&lon=0",
	} {
		status, envelope := callPublicFacilitiesPath(t, h, path)
		if status != http.StatusBadRequest {
			t.Errorf("GET %s: got %d, want 400 (%v)", path, status, envelope)
		}
	}
}

// I. Today's window: a schedule today yields today_open/today_close in
// WIB "HH:MM"; no schedule today yields neither key.
func TestListPublicFacilities_TodayHours(t *testing.T) {
	pool, h := setupCatalogTest(t)
	withID := seedCatalogFacility(t, pool, "Faskes Ada Jadwal", "puskesmas", true)
	unitID := seedCatalogUnit(t, pool, withID, "Poli Umum", "PU")
	seedCatalogScheduleToday(t, pool, withID, unitID)
	withoutID := seedCatalogFacility(t, pool, "Faskes Tanpa Jadwal", "puskesmas", true)

	_, envelope := callPublicFacilities(t, h)
	rows := publicFacilityRows(t, envelope)

	with := rowByID(t, rows, withID)
	if got := with["today_open"]; got != "09:00" {
		t.Errorf("today_open = %v, want 09:00", got)
	}
	if got := with["today_close"]; got != "12:00" {
		t.Errorf("today_close = %v, want 12:00", got)
	}
	without := rowByID(t, rows, withoutID)
	if _, present := without["today_open"]; present {
		t.Errorf("facility without a schedule today carries today_open %v", without["today_open"])
	}
	if _, present := without["today_close"]; present {
		t.Errorf("facility without a schedule today carries today_close %v", without["today_close"])
	}
}

// callPublicFacilityDetail serves one detail request through a real mux so
// r.PathValue("id") is populated exactly as the production registration
// does it. Calling the handler directly would leave PathValue empty and
// measure the test harness instead of the handler.
func callPublicFacilityDetail(t *testing.T, h *CatalogHandler, path string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/public/facilities/{id}", h.GetPublicFacility)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	var envelope map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return rec.Code, envelope
}

// J. The detail endpoint returns the facility, its units, and per-unit
// hours; unknown, inactive, and demo ids are 404; a malformed id is 400.
func TestGetPublicFacility_Detail(t *testing.T) {
	pool, h := setupCatalogTest(t)
	id := seedCatalogFacilityGeo(t, pool, "Faskes Detail", "rumah_sakit", true, nil, nil, false)
	unitID := seedCatalogUnit(t, pool, id, "Poli Umum", "PU")
	seedCatalogScheduleToday(t, pool, id, unitID)
	otherUnitID := seedCatalogUnit(t, pool, id, "Poli Gigi", "PG")

	status, envelope := callPublicFacilityDetail(t, h, "/api/v1/public/facilities/"+id)
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d: %v", status, envelope)
	}
	data, ok := envelope["data"].(map[string]any)
	if !ok {
		t.Fatalf("envelope has no data object: %v", envelope)
	}
	if data["name"] != "Faskes Detail" || data["address"] != "Jl. Uji No. 1" || data["phone"] != "021-9999999" {
		t.Errorf("detail fields mismatch: %v", data)
	}
	units, ok := data["service_units"].([]any)
	if !ok || len(units) != 2 {
		t.Fatalf("expected 2 service units, got %v", data["service_units"])
	}
	byID := map[string]map[string]any{}
	for _, raw := range units {
		u, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("service unit is not an object: %T", raw)
		}
		byID[u["id"].(string)] = u
	}
	if got := byID[unitID]["today_open"]; got != "09:00" {
		t.Errorf("Poli Umum today_open = %v, want 09:00", got)
	}
	if got := byID[unitID]["today_close"]; got != "12:00" {
		t.Errorf("Poli Umum today_close = %v, want 12:00", got)
	}
	if _, present := byID[otherUnitID]["today_open"]; present {
		t.Errorf("Poli Gigi without a schedule today carries today_open %v", byID[otherUnitID]["today_open"])
	}

	// Unknown, inactive, and demo ids are all 404 — demo data must never be
	// reachable as a real facility through the public surface.
	unknown := uuid.NewString()
	if status, _ := callPublicFacilityDetail(t, h, "/api/v1/public/facilities/"+unknown); status != http.StatusNotFound {
		t.Errorf("unknown id: got %d, want 404", status)
	}
	inactiveID := seedCatalogFacility(t, pool, "Faskes Nonaktif Detail", "puskesmas", false)
	if status, _ := callPublicFacilityDetail(t, h, "/api/v1/public/facilities/"+inactiveID); status != http.StatusNotFound {
		t.Errorf("inactive id: got %d, want 404", status)
	}
	demoID := seedCatalogFacilityGeo(t, pool, "Faskes Demo Detail", "puskesmas", true, nil, nil, true)
	if status, _ := callPublicFacilityDetail(t, h, "/api/v1/public/facilities/"+demoID); status != http.StatusNotFound {
		t.Errorf("demo id: got %d, want 404", status)
	}

	// A malformed id is a 400, not a 404: the client sent something that is
	// not an id at all.
	if status, _ := callPublicFacilityDetail(t, h, "/api/v1/public/facilities/bukan-uuid"); status != http.StatusBadRequest {
		t.Errorf("malformed id: got %d, want 400", status)
	}
}
