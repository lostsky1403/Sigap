package handler

// Fase 4 SATUSEHAT admin surface tests. Dummy identifiers only; the
// sync service points at no SATUSEHAT server here (recording an
// identifier and listing sync status make no external call).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/satusehat"
	"github.com/sigap/sigap/apps/api/internal/satusehatsync"
)

const satusehatDummyNIK = "3201010101010001"

// Flag off: every route answers an honest 503 and nothing is read or
// written. The handler holds a nil sync service exactly as main
// wires it with SIGAP_SATUSEHAT_ENABLED off.
func TestSatusehatHandlerFlagOff503(t *testing.T) {
	h := NewSatusehatHandler(nil, nil)
	patientID := uuid.NewString()
	cases := []struct{ method, path string }{
		{http.MethodPut, "/api/v1/admin/patients/" + patientID + "/external-identifiers"},
		{http.MethodGet, "/api/v1/admin/patients/" + patientID + "/external-identifiers?facility_id=" + uuid.NewString()},
		{http.MethodGet, "/api/v1/admin/satusehat/sync"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		if strings.Contains(tc.path, "/patients/") {
			h.PatientsRouter(rec, req)
		} else {
			h.SyncRouter(rec, req)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s status=%d, want 503", tc.method, tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "belum diaktifkan") {
			t.Errorf("%s %s body=%s, want honest not-enabled message", tc.method, tc.path, rec.Body.String())
		}
	}
}

// Permission gate: RequirePermission runs before the handler, so an
// actor without patient.identifier.manage is refused even though the
// route exists; with the key the request reaches the handler (503
// while the flag is off).
func TestSatusehatPermissionGate(t *testing.T) {
	h := NewSatusehatHandler(nil, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/admin/patients/", h.PatientsRouter)
	mux.HandleFunc("/api/v1/admin/satusehat/sync", h.SyncRouter)
	gated := identity.RequirePermission(mux)

	patientID := uuid.NewString()
	path := "/api/v1/admin/patients/" + patientID + "/external-identifiers"

	without := identity.Actor{UserID: "u1", Type: identity.ActorUser, Permissions: []string{"appointment.read"}}
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{}`))
	req = req.WithContext(identity.ContextWithActor(req.Context(), without))
	rec := httptest.NewRecorder()
	gated.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("without permission status=%d, want 403", rec.Code)
	}

	with := identity.Actor{UserID: "u2", Type: identity.ActorUser, Permissions: []string{"patient.identifier.manage"}}
	req = httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{}`))
	req = req.WithContext(identity.ContextWithActor(req.Context(), with))
	rec = httptest.NewRecorder()
	gated.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("with permission + flag off status=%d, want 503", rec.Code)
	}

	// Sync list is a different key: identifier manage does not open it.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/satusehat/sync", nil)
	req = req.WithContext(identity.ContextWithActor(req.Context(), with))
	rec = httptest.NewRecorder()
	gated.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("sync list with wrong key status=%d, want 403", rec.Code)
	}
}

func satusehatTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("SIGAP_DATABASE_URL")
	if url == "" {
		t.Skip("SIGAP_DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// DB flow: record (sealed, value never echoed), duplicate on another
// patient -> 409 without leaking, invalid NIK -> 400, sync list
// shows the skipped visit with its reason.
func TestSatusehatHandlerRecordAndSyncList(t *testing.T) {
	pool := satusehatTestPool(t)
	ctx := context.Background()
	suffix := uuid.NewString()[:8]

	var facilityID, patientID, otherPatientID, ticketID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ('Faskes Uji Handler', 'puskesmas', 'Jl. Uji', 'Uji', 'Uji', 'Uji', '0800', $1)
		RETURNING id::text`, "SH"+suffix).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	for _, target := range []*string{&patientID, &otherPatientID} {
		if err := pool.QueryRow(ctx, `
			INSERT INTO patients (full_name, phone) VALUES ('Pasien Uji', $1)
			RETURNING id::text`, "+62813"+uuid.NewString()[:8]).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO queue_tickets
			(facility_id, patient_id, queue_number, formatted_number, status, registered_at, completed_at)
		VALUES ($1, $2, 1, 'A-001', 'completed', NOW() - INTERVAL '20 minutes', NOW() - INTERVAL '5 minutes')
		RETURNING id::text`, facilityID, patientID).Scan(&ticketID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM satusehat_encounter_sync WHERE facility_id=$1`, facilityID)
		_, _ = pool.Exec(ctx, `DELETE FROM external_identifiers WHERE patient_id IN ($1,$2)`, patientID, otherPatientID)
		_, _ = pool.Exec(ctx, `DELETE FROM queue_tickets WHERE id=$1`, ticketID)
		_, _ = pool.Exec(ctx, `DELETE FROM patients WHERE id IN ($1,$2)`, patientID, otherPatientID)
		_, _ = pool.Exec(ctx, `DELETE FROM facilities WHERE id=$1`, facilityID)
	})

	registry, err := satusehat.NewRegistry(map[string]satusehat.FacilityConfig{
		facilityID: {
			Environment: satusehat.ModeSandbox, OrganizationID: "org-parent-dummy",
			ClientID: "dummy-client", ClientSecret: "dummy-secret",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	syncSvc := satusehatsync.NewService(pool, audit.NewService(pool), registry)
	h := NewSatusehatHandler(pool, syncSvc).WithAudit(audit.NewService(pool))
	actor := identity.Actor{
		UserID: "dev-operator", Type: identity.ActorDev, IsDev: true,
		Permissions: []string{"patient.identifier.manage", "satusehat.sync.read"},
	}

	record := func(patient, system, value string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{
			"facility_id": facilityID, "system": system, "value": value,
		})
		req := httptest.NewRequest(http.MethodPut,
			"/api/v1/admin/patients/"+patient+"/external-identifiers", bytes.NewReader(body))
		req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		h.PatientsRouter(rec, req)
		return rec
	}

	rec := record(patientID, "nik", satusehatDummyNIK)
	if rec.Code != http.StatusOK {
		t.Fatalf("record status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), satusehatDummyNIK) {
		t.Fatalf("response echoed the NIK: %s", rec.Body.String())
	}
	if rec := record(otherPatientID, "nik", satusehatDummyNIK); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if rec := record(patientID, "nik", "123"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid NIK status=%d, want 400", rec.Code)
	}

	// Completed visit for the other patient (no identifier) records a
	// visible skip; the sync list shows it with its reason.
	var otherTicketID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO queue_tickets
			(facility_id, patient_id, queue_number, formatted_number, status, registered_at, completed_at)
		VALUES ($1, $2, 2, 'A-002', 'completed', NOW() - INTERVAL '20 minutes', NOW() - INTERVAL '5 minutes')
		RETURNING id::text`, facilityID, otherPatientID).Scan(&otherTicketID); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM queue_tickets WHERE id=$1`, otherTicketID) }()
	if err := syncSvc.EnqueueCompletedTicket(ctx, otherTicketID); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/satusehat/sync?facility_id="+facilityID, nil)
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec = httptest.NewRecorder()
	h.SyncRouter(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "patient_identifier_missing") {
		t.Fatalf("sync list missing skip reason: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), satusehatDummyNIK) {
		t.Fatalf("sync list leaked the NIK: %s", rec.Body.String())
	}
}
