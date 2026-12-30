package satusehatsync

// DB-backed tests for the Fase 4 wiring, against a mock SATUSEHAT
// (httptest). No real SATUSEHAT call is ever made: the registry's
// base-URL overrides point at the mock, and every identifier is a
// dummy. Requires SIGAP_DATABASE_URL with migrations applied; skips
// when unset, like the other DB suites.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
	"github.com/sigap/sigap/apps/api/internal/satusehat"
)

const dummyNIK = "3201010101010001"
const dummyIHS = "1000000000001"

func TestMain(m *testing.M) {
	if os.Getenv(fieldcrypto.EnvKeyFile) == "" {
		dir, err := os.MkdirTemp("", "sigap-field-key-test")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		master, err := fieldcrypto.GenerateMasterKey()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		path := filepath.Join(dir, "field.key")
		if err := fieldcrypto.WriteKeyFile(path, master); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.Setenv(fieldcrypto.EnvKeyFile, path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func testPool(t *testing.T) *pgxpool.Pool {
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

type fixture struct {
	pool       *pgxpool.Pool
	facilityID string
	patientID  string
	ticketID   string
}

func newFixture(t *testing.T, pool *pgxpool.Pool) fixture {
	t.Helper()
	ctx := context.Background()
	f := fixture{pool: pool}
	suffix := uuid.NewString()[:8]
	err := pool.QueryRow(ctx, `
		INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ('Faskes Uji SATUSEHAT', 'puskesmas', 'Jl. Uji', 'Uji', 'Uji', 'Uji', '0800', $1)
		RETURNING id::text`, "SS"+suffix).Scan(&f.facilityID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO patients (full_name, phone) VALUES ('Pasien Uji', $1)
		RETURNING id::text`, "+62812"+suffix).Scan(&f.patientID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO queue_tickets
			(facility_id, patient_id, queue_number, formatted_number, status, registered_at, completed_at)
		VALUES ($1, $2, 1, 'A-001', 'completed', NOW() - INTERVAL '30 minutes', NOW() - INTERVAL '5 minutes')
		RETURNING id::text`, f.facilityID, f.patientID).Scan(&f.ticketID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM satusehat_encounter_sync WHERE facility_id=$1`, f.facilityID)
		_, _ = pool.Exec(ctx, `DELETE FROM external_identifiers WHERE patient_id=$1`, f.patientID)
		_, _ = pool.Exec(ctx, `DELETE FROM queue_tickets WHERE id=$1`, f.ticketID)
		_, _ = pool.Exec(ctx, `DELETE FROM patients WHERE id=$1`, f.patientID)
		_, _ = pool.Exec(ctx, `DELETE FROM facilities WHERE id=$1`, f.facilityID)
	})
	return f
}

// mockSatusehat records the call sequence and answers like the
// sandbox shape the 2026-12-30 smoke proved.
type mockSatusehat struct {
	mu            sync.Mutex
	calls         []string
	encounterBody map[string]any
	failEncounter int // remaining Encounter POSTs to fail with 500
	patientFound  bool
}

func (m *mockSatusehat) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", func(w http.ResponseWriter, r *http.Request) {
		m.record("token")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"dummy-token","expires_in":3599}`)
	})
	mux.HandleFunc("/fhir-r4/v1/Patient", func(w http.ResponseWriter, r *http.Request) {
		m.record("patient-lookup")
		w.Header().Set("Content-Type", "application/fhir+json")
		if !m.patientFound {
			fmt.Fprint(w, `{"resourceType":"Bundle","entry":[]}`)
			return
		}
		fmt.Fprintf(w, `{"resourceType":"Bundle","entry":[{"resource":{"resourceType":"Patient","id":%q,"identifier":[{"system":%q,"value":%q}]}}]}`,
			dummyIHS, satusehat.IHSIdentifierSystem, dummyIHS)
	})
	mux.HandleFunc("/fhir-r4/v1/Encounter", func(w http.ResponseWriter, r *http.Request) {
		m.record("encounter-create")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.encounterBody = body
		fail := m.failEncounter > 0
		if fail {
			m.failEncounter--
		}
		m.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"resourceType":"OperationOutcome"}`)
			return
		}
		w.Header().Set("Content-Type", "application/fhir+json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"resourceType":"Encounter","id":"enc-mock-1","meta":{"versionId":"1"}}`)
	})
	mux.HandleFunc("/fhir-r4/v1/Encounter/enc-mock-1", func(w http.ResponseWriter, r *http.Request) {
		m.record("encounter-update")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.encounterBody = body
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/fhir+json")
		fmt.Fprint(w, `{"resourceType":"Encounter","id":"enc-mock-1","meta":{"versionId":"2"}}`)
	})
	mux.HandleFunc("/fhir-r4/v1/Condition", func(w http.ResponseWriter, r *http.Request) {
		m.record("condition-create")
		w.Header().Set("Content-Type", "application/fhir+json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"resourceType":"Condition","id":"cond-mock-1","meta":{"versionId":"1"}}`)
	})
	return mux
}

func (m *mockSatusehat) record(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call)
}

func (m *mockSatusehat) sequence() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.calls...)
}

func newService(t *testing.T, pool *pgxpool.Pool, facilityID string, mock *mockSatusehat) *Service {
	t.Helper()
	server := httptest.NewServer(mock.handler())
	t.Cleanup(server.Close)
	t.Setenv(satusehat.EnvAuthBaseURL, server.URL+"/oauth2/v1")
	t.Setenv(satusehat.EnvFHIRBaseURL, server.URL+"/fhir-r4/v1")
	registry, err := satusehat.NewRegistry(map[string]satusehat.FacilityConfig{
		facilityID: {
			Environment:    satusehat.ModeSandbox,
			OrganizationID: "org-parent-dummy",
			ClientID:       "dummy-client",
			ClientSecret:   "dummy-secret",
			LocationID:     "loc-dummy",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewService(pool, audit.NewService(pool), registry)
}

func (f fixture) syncRow(t *testing.T) SyncStatus {
	t.Helper()
	var st SyncStatus
	err := f.pool.QueryRow(context.Background(), `
		SELECT id::text, queue_ticket_id::text, appointment_id::text,
		       facility_id::text, patient_id::text, status, skip_reason,
		       encounter_id, attempts, last_error_code,
		       visit_started_at, visit_ended_at, sent_at, created_at, updated_at
		  FROM satusehat_encounter_sync WHERE queue_ticket_id=$1`, f.ticketID).
		Scan(&st.ID, &st.QueueTicketID, &st.AppointmentID, &st.FacilityID,
			&st.PatientID, &st.Status, &st.SkipReason, &st.EncounterID,
			&st.Attempts, &st.LastErrorCode, &st.VisitStartedAt,
			&st.VisitEndedAt, &st.SentAt, &st.CreatedAt, &st.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRecordIdentifierSealedConflictAndAudit(t *testing.T) {
	pool := testPool(t)
	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: true}
	svc := newService(t, pool, f.facilityID, mock)
	ctx := context.Background()

	status, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID,
		System: "nik", Value: dummyNIK, ActorType: "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if status.VerificationStatus != "unverified" || status.Source != "operator" {
		t.Fatalf("status = %+v", status)
	}
	// Stored sealed, never plaintext.
	var enc, blind string
	if err := pool.QueryRow(ctx, `
		SELECT value_enc, value_blind FROM external_identifiers
		 WHERE patient_id=$1 AND system='nik'`, f.patientID).Scan(&enc, &blind); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "sigap-fc1.") || strings.Contains(enc, dummyNIK) || strings.Contains(blind, dummyNIK) {
		t.Fatalf("identifier not sealed: enc prefix ok=%v", strings.HasPrefix(enc, "sigap-fc1."))
	}
	// Audit row exists and carries no value.
	var meta string
	if err := pool.QueryRow(ctx, `
		SELECT metadata::text FROM audit_events
		 WHERE action='patient.identifier.recorded' AND facility_id=$1
		 ORDER BY seq DESC LIMIT 1`, f.facilityID).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(meta, dummyNIK) {
		t.Fatalf("audit metadata leaked the NIK: %s", meta)
	}
	if !strings.Contains(meta, `"system": "nik"`) && !strings.Contains(meta, `"system":"nik"`) {
		t.Fatalf("audit metadata missing system: %s", meta)
	}

	// Same value again: idempotent.
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "nik", Value: dummyNIK, ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	// Invalid NIK refused.
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "nik", Value: "12345", ActorType: "user",
	}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("short NIK err = %v", err)
	}
	// Same NIK for another patient: honest conflict, no leak.
	other := newFixture(t, pool)
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: other.patientID, FacilityID: f.facilityID, System: "nik", Value: dummyNIK, ActorType: "user",
	}); !errors.Is(err, ErrIdentifierConflict) {
		t.Fatalf("duplicate NIK err = %v, want conflict", err)
	}
	// Replace own NIK: same row updated, back to unverified.
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "nik", Value: "3201010101010002", ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM external_identifiers WHERE patient_id=$1 AND system='nik'`,
		f.patientID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v, want 1 updated row", rows, err)
	}
	if len(mock.sequence()) != 0 {
		t.Fatalf("recording identifiers called SATUSEHAT: %v", mock.sequence())
	}
}

func TestEnqueueSkipsAreVisible(t *testing.T) {
	pool := testPool(t)
	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: true}
	ctx := context.Background()

	// Facility not configured.
	emptyRegistry, err := satusehat.NewRegistry(map[string]satusehat.FacilityConfig{
		"99999999-9999-4999-8999-999999999999": {
			Environment: satusehat.ModeSandbox, OrganizationID: "org-x",
			ClientID: "cid", ClientSecret: "dummy-secret",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(pool, audit.NewService(pool), emptyRegistry)
	if err := svc.EnqueueCompletedTicket(ctx, f.ticketID); err != nil {
		t.Fatal(err)
	}
	row := f.syncRow(t)
	if row.Status != StatusSkipped || row.SkipReason == nil || *row.SkipReason != SkipFacilityNotConfig {
		t.Fatalf("row = %+v, want skipped/facility_not_configured", row)
	}

	// Configured facility, patient without NIK/IHS.
	f2 := newFixture(t, pool)
	svc2 := newService(t, pool, f2.facilityID, mock)
	if err := svc2.EnqueueCompletedTicket(ctx, f2.ticketID); err != nil {
		t.Fatal(err)
	}
	row = f2.syncRow(t)
	if row.Status != StatusSkipped || row.SkipReason == nil || *row.SkipReason != SkipIdentifierMissing {
		t.Fatalf("row = %+v, want skipped/patient_identifier_missing", row)
	}
	if len(mock.sequence()) != 0 {
		t.Fatalf("skipped visits called SATUSEHAT: %v", mock.sequence())
	}
}

// Full sequence with a recorded diagnosis: MPI lookup -> Encounter
// arrived -> Condition -> Encounter finished, IHS stored verified.
func TestWorkerLookupCreateConditionFinish(t *testing.T) {
	pool := testPool(t)
	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: true}
	svc := newService(t, pool, f.facilityID, mock)
	ctx := context.Background()

	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "nik", Value: dummyNIK, ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnqueueCompletedTicket(ctx, f.ticketID); err != nil {
		t.Fatal(err)
	}
	if row := f.syncRow(t); row.Status != StatusPending {
		t.Fatalf("row status = %s, want pending", row.Status)
	}
	svc.DiagnosisFor = func(ctx context.Context, visit Visit) (*Diagnosis, error) {
		return &Diagnosis{ICD10Code: "Z02.9", Display: "Encounter for administrative examinations", RecordedAt: visit.EndedAt}, nil
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.syncRow(t)
	if row.Status != StatusSent || row.EncounterID == nil || *row.EncounterID != "enc-mock-1" || row.SentAt == nil {
		t.Fatalf("row = %+v, want sent with encounter id", row)
	}
	seq := mock.sequence()
	want := []string{"token", "patient-lookup", "encounter-create", "condition-create", "encounter-update"}
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Fatalf("call sequence = %v, want %v", seq, want)
	}
	// Finished payload carries the DD diagnosis referencing the
	// stored Condition, parent Organization, sys-ids identifier.
	body := mock.encounterBody
	if body["status"] != "finished" {
		t.Fatalf("final status = %v", body["status"])
	}
	diagnosis := body["diagnosis"].([]any)[0].(map[string]any)
	if diagnosis["condition"].(map[string]any)["reference"] != "Condition/cond-mock-1" {
		t.Fatalf("diagnosis = %v", diagnosis)
	}
	use := diagnosis["use"].(map[string]any)["coding"].([]any)[0].(map[string]any)
	if use["system"] != satusehat.DiagnosisRoleSystem || use["code"] != "DD" {
		t.Fatalf("diagnosis.use = %v", use)
	}
	if body["serviceProvider"].(map[string]any)["reference"] != "Organization/org-parent-dummy" {
		t.Fatalf("serviceProvider = %v", body["serviceProvider"])
	}
	identifier := body["identifier"].([]any)[0].(map[string]any)
	if identifier["system"] != satusehat.EncounterIdentifierSystemPrefix+"org-parent-dummy" {
		t.Fatalf("identifier system = %v", identifier["system"])
	}
	// IHS persisted sealed, verified, source satusehat.
	statuses, err := svc.IdentifierStatuses(ctx, f.patientID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, st := range statuses {
		if st.System == "ihs_number" {
			found = true
			if st.VerificationStatus != "verified" || st.Source != "satusehat" {
				t.Fatalf("ihs status = %+v", st)
			}
		}
	}
	if !found {
		t.Fatalf("IHS not stored: %+v", statuses)
	}
}

// Without a diagnosis the Encounter stays arrived and the row reads
// awaiting_diagnosis — never a fabricated Condition, never "sent".
func TestWorkerAwaitingDiagnosis(t *testing.T) {
	pool := testPool(t)
	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: true}
	svc := newService(t, pool, f.facilityID, mock)
	ctx := context.Background()

	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "ihs_number", Value: dummyIHS, ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnqueueCompletedTicket(ctx, f.ticketID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.syncRow(t)
	if row.Status != StatusAwaitingDiagnosis {
		t.Fatalf("row status = %s, want awaiting_diagnosis", row.Status)
	}
	seq := mock.sequence()
	want := []string{"token", "encounter-create"}
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Fatalf("call sequence = %v, want %v (stored IHS, no lookup, no condition)", seq, want)
	}
	if mock.encounterBody["status"] != "arrived" {
		t.Fatalf("encounter status = %v, want arrived", mock.encounterBody["status"])
	}
	if _, present := mock.encounterBody["diagnosis"]; present {
		t.Fatal("diagnosis fabricated")
	}
}

// Retry then success, then dead-letter: the client's in-call retry
// absorbs 3 failures per worker attempt, so failing 4 Encounter
// POSTs forces a second worker attempt.
func TestWorkerRetryThenSuccessAndDeadLetter(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: true, failEncounter: 4}
	svc := newService(t, pool, f.facilityID, mock)
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "ihs_number", Value: dummyIHS, ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnqueueCompletedTicket(ctx, f.ticketID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.syncRow(t)
	if row.Status != StatusPending || row.Attempts != 1 || row.LastErrorCode == nil || *row.LastErrorCode != "http_500" {
		t.Fatalf("after first attempt row = %+v, want pending/1/http_500", row)
	}
	// Make the retry due and run again: 4th failure is absorbed by
	// in-call retry, then create succeeds.
	if _, err := pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync SET next_attempt_at=NOW() WHERE id=$1`, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if row := f.syncRow(t); row.Status != StatusAwaitingDiagnosis {
		t.Fatalf("after retry row status = %s, want awaiting_diagnosis", row.Status)
	}

	// Dead-letter after MaxAttempts.
	f2 := newFixture(t, pool)
	mock2 := &mockSatusehat{patientFound: true, failEncounter: 100}
	svc2 := newService(t, pool, f2.facilityID, mock2)
	svc2.MaxAttempts = 2
	if _, err := svc2.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f2.patientID, FacilityID: f2.facilityID, System: "ihs_number", Value: "1000000000002", ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc2.EnqueueCompletedTicket(ctx, f2.ticketID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := svc2.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE satusehat_encounter_sync SET next_attempt_at=NOW()
			 WHERE queue_ticket_id=$1 AND status='pending'`, f2.ticketID); err != nil {
			t.Fatal(err)
		}
	}
	row = f2.syncRow(t)
	if row.Status != StatusFailed || row.Attempts != 2 {
		t.Fatalf("dead-letter row = %+v, want failed/2", row)
	}
}

// MPI says no such patient: dead-letter immediately, honest code, no
// retry loop.
func TestWorkerPatientNotFoundFails(t *testing.T) {
	pool := testPool(t)
	f := newFixture(t, pool)
	mock := &mockSatusehat{patientFound: false}
	svc := newService(t, pool, f.facilityID, mock)
	ctx := context.Background()
	if _, err := svc.RecordIdentifier(ctx, RecordIdentifierInput{
		PatientID: f.patientID, FacilityID: f.facilityID, System: "nik", Value: dummyNIK, ActorType: "user",
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnqueueCompletedTicket(ctx, f.ticketID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.syncRow(t)
	if row.Status != StatusFailed || row.LastErrorCode == nil || *row.LastErrorCode != "patient_not_found" {
		t.Fatalf("row = %+v, want failed/patient_not_found", row)
	}
	_ = time.Now
}
