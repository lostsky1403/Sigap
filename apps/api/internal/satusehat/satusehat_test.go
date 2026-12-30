package satusehat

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
	"sync/atomic"
	"testing"
	"time"
)

// All credentials, NIKs, and IHS numbers in this file are synthetic
// fixtures. No test contacts a real SATUSEHAT endpoint.

func testConfig(serverURL string) Config {
	return Config{
		Mode:           ModeSandbox,
		OrganizationID: "org-sandbox-1",
		ClientID:       "client-sandbox-1",
		ClientSecret:   "synthetic-test-value-not-a-real-credential",
		AuthBaseURL:    serverURL + "/oauth2/v1",
		FHIRBaseURL:    serverURL + "/fhir-r4/v1",
		Sleep: func(ctx context.Context, d time.Duration) error {
			return nil
		},
	}
}

func tokenHandler(counter *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		counter.Add(1)
		if r.URL.Query().Get("grant_type") != "client_credentials" {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil || r.Form.Get("client_id") == "" || r.Form.Get("client_secret") == "" {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"synthetic-token-1","expires_in":3599,"token_type":"Bearer"}`)
	}
}

func TestLookupPatientByNIKAndTokenCache(t *testing.T) {
	var authCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", tokenHandler(&authCalls))
	mux.HandleFunc("/fhir-r4/v1/Patient", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer synthetic-token-1" {
			t.Errorf("Authorization = %q", got)
		}
		want := NIKIdentifierSystem + "|3201010101000001"
		if got := r.URL.Query().Get("identifier"); got != want {
			t.Errorf("identifier query = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/fhir+json")
		fmt.Fprint(w, `{"resourceType":"Bundle","type":"searchset","entry":[{"resource":{"resourceType":"Patient","id":"P1000000001","identifier":[{"system":"https://fhir.kemkes.go.id/id/nik","value":"3201010101000001"},{"system":"https://fhir.kemkes.go.id/id/patient-ihs-number","value":"P1000000001"}]}}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := NewClient(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		ref, err := client.LookupPatientByNIK(context.Background(), "3201010101000001")
		if err != nil {
			t.Fatal(err)
		}
		if ref.IHSNumber != "P1000000001" || ref.ResourceID != "P1000000001" {
			t.Fatalf("ref = %+v", ref)
		}
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("auth calls = %d, want 1 (cached token)", got)
	}
}

func TestLookupPatientNotFoundAmbiguousAndBadNIK(t *testing.T) {
	var authCalls atomic.Int32
	var mode atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", tokenHandler(&authCalls))
	mux.HandleFunc("/fhir-r4/v1/Patient", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/fhir+json")
		if mode.Load() == 0 {
			fmt.Fprint(w, `{"resourceType":"Bundle","type":"searchset","entry":[]}`)
			return
		}
		entry := `{"resource":{"resourceType":"Patient","id":"P1","identifier":[{"system":"https://fhir.kemkes.go.id/id/patient-ihs-number","value":"P1"}]}}`
		fmt.Fprintf(w, `{"resourceType":"Bundle","type":"searchset","entry":[%s,%s]}`, entry, entry)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := NewClient(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.LookupPatientByNIK(context.Background(), "3201010101000001"); !errors.Is(err, ErrPatientNotFound) {
		t.Fatalf("empty bundle err = %v", err)
	}
	mode.Store(1)
	if _, err := client.LookupPatientByNIK(context.Background(), "3201010101000001"); !errors.Is(err, ErrAmbiguousPatient) {
		t.Fatalf("two entries err = %v", err)
	}
	if _, err := client.LookupPatientByNIK(context.Background(), "123"); err == nil {
		t.Fatal("short NIK accepted")
	}
}

func TestCreateAndUpdateEncounterPayload(t *testing.T) {
	var authCalls atomic.Int32
	var lastBody map[string]any
	var lastMethod string
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", tokenHandler(&authCalls))
	mux.HandleFunc("/fhir-r4/v1/Encounter", func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.Header().Set("Content-Type", "application/fhir+json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"resourceType":"Encounter","id":"enc-1","meta":{"versionId":"1"}}`)
	})
	mux.HandleFunc("/fhir-r4/v1/Encounter/enc-1", func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.Header().Set("Content-Type", "application/fhir+json")
		fmt.Fprint(w, `{"resourceType":"Encounter","id":"enc-1","meta":{"versionId":"2"}}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := NewClient(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 12, 16, 2, 0, 0, 0, time.FixedZone("WIB", 7*3600))
	in, err := EncounterFromAppointment(AppointmentSnapshot{
		ID: "appt-1", PatientIHS: "P1000000001", LocationID: "loc-1",
		PractitionerIHS: "P2000000002", Status: "checked_in", StartsAt: start,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CreateEncounter(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if result.ID != "enc-1" || result.VersionID != "1" || lastMethod != http.MethodPost {
		t.Fatalf("result=%+v method=%s", result, lastMethod)
	}
	// checked_in maps to arrived: the status the 2026-12-30 sandbox
	// smoke created the Encounter with.
	if lastBody["status"] != EncounterArrived {
		t.Fatalf("status = %v", lastBody["status"])
	}
	identifier := lastBody["identifier"].([]any)[0].(map[string]any)
	if identifier["system"] != EncounterIdentifierSystemPrefix+"org-sandbox-1" || identifier["value"] != "appt-1" {
		t.Fatalf("identifier = %v", identifier)
	}
	subject := lastBody["subject"].(map[string]any)
	if subject["reference"] != "Patient/P1000000001" {
		t.Fatalf("subject = %v", subject)
	}
	provider := lastBody["serviceProvider"].(map[string]any)
	if provider["reference"] != "Organization/org-sandbox-1" {
		t.Fatalf("serviceProvider = %v", provider)
	}
	period := lastBody["period"].(map[string]any)
	if period["start"] != "2026-12-15T19:00:00Z" {
		t.Fatalf("period.start = %v, want UTC conversion", period["start"])
	}
	// No clinical content is fabricated.
	for _, key := range []string{"diagnosis", "reasonCode", "hospitalization"} {
		if _, present := lastBody[key]; present {
			t.Fatalf("payload fabricated %q", key)
		}
	}

	// Finished without a stored Condition is refused locally: the
	// sandbox rejects it, so the client must not spend the call.
	in.Status = EncounterFinished
	if _, err := client.UpdateEncounter(context.Background(), "enc-1", in); err == nil {
		t.Fatal("finished Encounter without diagnosis accepted")
	}
	in.DiagnosisConditionID = "cond-1"
	result, err = client.UpdateEncounter(context.Background(), "enc-1", in)
	if err != nil {
		t.Fatal(err)
	}
	if result.VersionID != "2" || lastMethod != http.MethodPut || lastBody["id"] != "enc-1" {
		t.Fatalf("update result=%+v method=%s id=%v", result, lastMethod, lastBody["id"])
	}
	diagnosis := lastBody["diagnosis"].([]any)[0].(map[string]any)
	if diagnosis["condition"].(map[string]any)["reference"] != "Condition/cond-1" {
		t.Fatalf("diagnosis = %v", diagnosis)
	}
	use := diagnosis["use"].(map[string]any)["coding"].([]any)[0].(map[string]any)
	if use["system"] != DiagnosisRoleSystem || use["code"] != DiagnosisUseDischarge {
		t.Fatalf("diagnosis.use = %v", use)
	}
}

func TestEncounterValidationRefusesLocally(t *testing.T) {
	client, err := NewClient(testConfig("http://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	base := EncounterInput{PatientIHS: "P1", Status: EncounterPlanned, StartsAt: time.Now()}
	other := base
	other.OrganizationID = "org-other-facility"
	if _, err := client.CreateEncounter(context.Background(), other); err == nil ||
		!strings.Contains(err.Error(), "differs") {
		t.Fatalf("other-org err = %v", err)
	}
	noPatient := base
	noPatient.PatientIHS = ""
	if _, err := client.CreateEncounter(context.Background(), noPatient); err == nil {
		t.Fatal("missing patient IHS accepted")
	}
	if _, err := MapAppointmentStatus("mystery"); err == nil {
		t.Fatal("unknown SIGAP status mapped")
	}
}

func TestRetry5xxNoRetry4xxAnd401Refresh(t *testing.T) {
	var authCalls, fhirCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", tokenHandler(&authCalls))
	mux.HandleFunc("/fhir-r4/v1/Patient", func(w http.ResponseWriter, r *http.Request) {
		n := fhirCalls.Add(1)
		switch n {
		case 1:
			http.Error(w, "boom", http.StatusBadGateway)
		case 2:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			w.Header().Set("Content-Type", "application/fhir+json")
			fmt.Fprint(w, `{"resourceType":"Bundle","entry":[{"resource":{"resourceType":"Patient","id":"P1","identifier":[{"system":"https://fhir.kemkes.go.id/id/patient-ihs-number","value":"P1"}]}}]}`)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := NewClient(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.LookupPatientByNIK(context.Background(), "3201010101000001"); err != nil {
		t.Fatal(err)
	}
	if fhirCalls.Load() != 3 {
		t.Fatalf("fhir calls = %d, want 3 (5xx retry, 401 refresh, success)", fhirCalls.Load())
	}
	if authCalls.Load() != 2 {
		t.Fatalf("auth calls = %d, want 2 (initial + one refresh)", authCalls.Load())
	}

	// 4xx is permanent: exactly one attempt, typed error, no body echo.
	var calls4xx atomic.Int32
	mux2 := http.NewServeMux()
	var auth2 atomic.Int32
	mux2.HandleFunc("/oauth2/v1/accesstoken", tokenHandler(&auth2))
	mux2.HandleFunc("/fhir-r4/v1/Patient", func(w http.ResponseWriter, r *http.Request) {
		calls4xx.Add(1)
		http.Error(w, "nik 3201010101000001 rejected", http.StatusUnprocessableEntity)
	})
	server2 := httptest.NewServer(mux2)
	defer server2.Close()
	client2, err := NewClient(testConfig(server2.URL))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client2.LookupPatientByNIK(context.Background(), "3201010101000001")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 422 {
		t.Fatalf("err = %v, want APIError 422", err)
	}
	if strings.Contains(err.Error(), "3201010101000001") {
		t.Fatal("error echoed the NIK from the response body")
	}
	if calls4xx.Load() != 1 {
		t.Fatalf("4xx calls = %d, want 1", calls4xx.Load())
	}
}

func TestAuthFailureBackoff(t *testing.T) {
	var authCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/v1/accesstoken", func(w http.ResponseWriter, r *http.Request) {
		authCalls.Add(1)
		http.Error(w, "bad credentials", http.StatusUnauthorized)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := testConfig(server.URL)
	cfg.Now = func() time.Time { return now }
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.LookupPatientByNIK(context.Background(), "3201010101000001"); err == nil {
		t.Fatal("bad credentials accepted")
	}
	if _, err := client.LookupPatientByNIK(context.Background(), "3201010101000001"); !errors.Is(err, ErrAuthBackoff) {
		t.Fatalf("second attempt err = %v, want ErrAuthBackoff", err)
	}
	if authCalls.Load() != 1 {
		t.Fatalf("auth calls = %d, want 1 (backoff suppresses the second)", authCalls.Load())
	}
	now = now.Add(61 * time.Second)
	_, _ = client.LookupPatientByNIK(context.Background(), "3201010101000001")
	if authCalls.Load() != 2 {
		t.Fatalf("auth calls after backoff = %d, want 2", authCalls.Load())
	}
}

func TestFailClosedConfiguration(t *testing.T) {
	if _, err := NewClient(Config{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("empty config err = %v", err)
	}
	cfg := testConfig("http://127.0.0.1:1")
	cfg.ClientSecret = ""
	if _, err := NewClient(cfg); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("missing secret err = %v", err)
	}
	cfg = testConfig("http://127.0.0.1:1")
	cfg.Mode = Mode("staging")
	if _, err := NewClient(cfg); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unknown mode err = %v", err)
	}
	// Sandbox credentials must never reach the production host.
	cfg = testConfig("http://127.0.0.1:1")
	cfg.FHIRBaseURL = productionFHIRBase
	if _, err := NewClient(cfg); err == nil {
		t.Fatal("sandbox mode accepted production FHIR host")
	}
	// Plain http off loopback is refused.
	cfg = testConfig("http://127.0.0.1:1")
	cfg.FHIRBaseURL = "http://example.invalid/fhir-r4/v1"
	if _, err := NewClient(cfg); err == nil {
		t.Fatal("non-loopback http accepted")
	}
	// Documented defaults per mode.
	sandbox := Config{Mode: ModeSandbox}
	if sandbox.fhirBase() != sandboxFHIRBase || sandbox.authBase() != sandboxAuthBase {
		t.Fatal("sandbox defaults wrong")
	}
	prod := Config{Mode: ModeProduction}
	if prod.fhirBase() != productionFHIRBase || prod.authBase() != productionAuthBase {
		t.Fatal("production defaults wrong")
	}
}

func TestLoadFromEnvAndCredentialsFile(t *testing.T) {
	for _, key := range []string{EnvMode, EnvOrganizationID, EnvClientID, EnvClientSecret, EnvCredentialsFile, EnvAuthBaseURL, EnvFHIRBaseURL} {
		t.Setenv(key, "")
	}
	if _, err := LoadFromEnv(); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no env err = %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "satusehat-credentials.json")
	body := `{"organization_id":"org-1","client_id":"client-1","client_secret":"synthetic-test-value"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvMode, "sandbox")
	t.Setenv(EnvCredentialsFile, path)
	if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("world-readable credentials file err = %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeSandbox || cfg.OrganizationID != "org-1" || cfg.ClientID != "client-1" {
		t.Fatalf("cfg = %+v", cfg)
	}
}
