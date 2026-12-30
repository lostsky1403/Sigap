// Package satusehat is the Fase 4 SATUSEHAT client library.
//
// Scope, deliberately narrow: OAuth2 client_credentials with a cached
// token, Patient IHS lookup through the MPI (by NIK), Encounter
// create/update, and Condition create for a diagnosis the caller
// already holds. The wired caller lives in internal/satusehatsync
// behind SIGAP_SATUSEHAT_ENABLED (registry.go); this package still
// has no HTTP route and no database write, and never collects or
// stores a NIK: a caller must already hold one under its own lawful
// basis, and the lookup returns only the IHS number. Observation,
// Procedure and MedicationRequest are not implemented — SIGAP has no
// clinical module yet, and fabricating clinical content to fill a
// FHIR payload is never acceptable. Condition exists only because
// the 2026-12-30 sandbox smoke proved an Encounter cannot move to
// 'finished' without a stored Condition to reference; SIGAP records
// no diagnosis today, so the wired worker creates none and leaves
// the Encounter 'arrived' (awaiting_diagnosis) instead of inventing
// one.
//
// Credentials belong to exactly one facility Organization. They come
// from the environment or a mode-0600 file, never from the database,
// and never appear in errors or logs. Without a complete, explicit
// configuration every operation fails closed before any network I/O.
package satusehat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Mode selects the SATUSEHAT environment. It must be set explicitly;
// there is no default, so a sandbox credential can never silently
// talk to production or the reverse.
type Mode string

const (
	ModeSandbox    Mode = "sandbox"
	ModeProduction Mode = "production"
)

// Documented endpoints (SATUSEHAT Platform docs, verified 2026-12-15).
const (
	sandboxAuthBase    = "https://api-satusehat-stg.dto.kemkes.go.id/oauth2/v1"
	sandboxFHIRBase    = "https://api-satusehat-stg.dto.kemkes.go.id/fhir-r4/v1"
	productionAuthBase = "https://api-satusehat.kemkes.go.id/oauth2/v1"
	productionFHIRBase = "https://api-satusehat.kemkes.go.id/fhir-r4/v1"
)

// FHIR identifier systems (Kemenkes).
const (
	NIKIdentifierSystem = "https://fhir.kemkes.go.id/id/nik"
	IHSIdentifierSystem = "https://fhir.kemkes.go.id/id/patient-ihs-number"
	// EncounterIdentifierSystemPrefix namespaces the SIGAP visit id
	// carried on an Encounter: the system is this prefix plus the
	// PARENT Organization id, per the 2026-12-30 sandbox smoke (a
	// sub-organization id, here and in serviceProvider, is rejected).
	EncounterIdentifierSystemPrefix = "http://sys-ids.kemkes.go.id/encounter/"
	// DiagnosisRoleSystem codes Encounter.diagnosis.use. The official
	// Kemenkes Encounter example writes a different system URI that
	// their own sandbox rejects; this is the value the smoke proved.
	DiagnosisRoleSystem = "http://terminology.hl7.org/CodeSystem/diagnosis-role"
	// DiagnosisUseDischarge is the diagnosis.use code for the
	// discharge (final) diagnosis, rank 1.
	DiagnosisUseDischarge = "DD"
	// ICD10System codes Condition.code.
	ICD10System = "http://hl7.org/fhir/sid/icd-10"
)

var (
	// ErrNotConfigured: mode or credentials missing. Fail closed.
	ErrNotConfigured = errors.New("satusehat: not configured (mode and facility credentials are required)")
	// ErrAuthBackoff: a recent token request failed; SATUSEHAT rate
	// limits auth to 1 request/minute after a failure.
	ErrAuthBackoff = errors.New("satusehat: token request backing off after auth failure")
	// ErrPatientNotFound: the MPI returned no Patient for the NIK.
	ErrPatientNotFound = errors.New("satusehat: patient not found in MPI")
	// ErrAmbiguousPatient: the MPI returned more than one Patient.
	// Identity resolution must stop for a human, never guess.
	ErrAmbiguousPatient = errors.New("satusehat: MPI returned multiple patients; human resolution required")
)

// APIError is a non-2xx SATUSEHAT response. It carries the status and
// the resource only: response bodies can echo identifiers (including
// a NIK) and are never propagated into errors or logs.
type APIError struct {
	StatusCode int
	Resource   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("satusehat: %s request failed with status %d", e.Resource, e.StatusCode)
}

// Config is one facility's SATUSEHAT configuration.
type Config struct {
	Mode           Mode
	OrganizationID string
	ClientID       string
	ClientSecret   string

	// AuthBaseURL / FHIRBaseURL override the documented endpoints.
	// Intended for tests (httptest) and a future documented endpoint
	// move; https is required except on loopback.
	AuthBaseURL string
	FHIRBaseURL string

	HTTPClient *http.Client
	// Now and Sleep are injectable for tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	// MaxAttempts bounds FHIR retries (5xx / transport only).
	// Zero means 3.
	MaxAttempts int
}

func (c Config) validate() error {
	if c.Mode != ModeSandbox && c.Mode != ModeProduction {
		return ErrNotConfigured
	}
	if strings.TrimSpace(c.OrganizationID) == "" ||
		strings.TrimSpace(c.ClientID) == "" ||
		strings.TrimSpace(c.ClientSecret) == "" {
		return ErrNotConfigured
	}
	for _, raw := range []string{c.AuthBaseURL, c.FHIRBaseURL} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return fmt.Errorf("satusehat: invalid base URL %q", raw)
		}
		loopback := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
		if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
			return fmt.Errorf("satusehat: base URL %q must be https (http only on loopback)", raw)
		}
		// A sandbox client must never reach the production host and
		// a production client must never reach staging, even through
		// an override typo.
		if c.Mode == ModeSandbox && u.Hostname() == "api-satusehat.kemkes.go.id" {
			return errors.New("satusehat: sandbox mode refuses the production host")
		}
		if c.Mode == ModeProduction && u.Hostname() == "api-satusehat-stg.dto.kemkes.go.id" {
			return errors.New("satusehat: production mode refuses the sandbox host")
		}
	}
	return nil
}

func (c Config) authBase() string {
	if c.AuthBaseURL != "" {
		return strings.TrimRight(c.AuthBaseURL, "/")
	}
	if c.Mode == ModeProduction {
		return productionAuthBase
	}
	return sandboxAuthBase
}

func (c Config) fhirBase() string {
	if c.FHIRBaseURL != "" {
		return strings.TrimRight(c.FHIRBaseURL, "/")
	}
	if c.Mode == ModeProduction {
		return productionFHIRBase
	}
	return sandboxFHIRBase
}

// Environment variable names. The credentials file, when set, wins
// over the individual credential variables so an operator has exactly
// one place to rotate.
const (
	EnvMode            = "SIGAP_SATUSEHAT_MODE"
	EnvOrganizationID  = "SIGAP_SATUSEHAT_ORGANIZATION_ID"
	EnvClientID        = "SIGAP_SATUSEHAT_CLIENT_ID"
	EnvClientSecret    = "SIGAP_SATUSEHAT_CLIENT_SECRET"
	EnvCredentialsFile = "SIGAP_SATUSEHAT_CREDENTIALS_FILE"
	EnvAuthBaseURL     = "SIGAP_SATUSEHAT_AUTH_BASE_URL"
	EnvFHIRBaseURL     = "SIGAP_SATUSEHAT_FHIR_BASE_URL"
)

// credentialsFile is the on-disk shape: JSON, mode 0600, owned by the
// operator, outside the repository and the database.
type credentialsFile struct {
	OrganizationID string `json:"organization_id"`
	ClientID       string `json:"client_id"`
	ClientSecret   string `json:"client_secret"`
}

func loadCredentialsFile(path string) (credentialsFile, error) {
	var out credentialsFile
	info, err := os.Stat(path)
	if err != nil {
		return out, fmt.Errorf("satusehat: stat credentials file: %w", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return out, fmt.Errorf("satusehat: credentials file %s has mode %04o; want 0600 (chmod 600 %s)", path, perm, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out, fmt.Errorf("satusehat: read credentials file: %w", err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		// Never echo file content: it holds the secret.
		return out, errors.New("satusehat: credentials file is not valid JSON with organization_id/client_id/client_secret")
	}
	return out, nil
}

// LoadFromEnv builds a Config from the environment. No mode set is
// ErrNotConfigured: SATUSEHAT stays off until an operator turns it on
// for one facility, explicitly, in one mode.
func LoadFromEnv() (Config, error) {
	mode := Mode(strings.TrimSpace(os.Getenv(EnvMode)))
	if mode == "" {
		return Config{}, ErrNotConfigured
	}
	cfg := Config{
		Mode:           mode,
		OrganizationID: strings.TrimSpace(os.Getenv(EnvOrganizationID)),
		ClientID:       strings.TrimSpace(os.Getenv(EnvClientID)),
		ClientSecret:   os.Getenv(EnvClientSecret),
		AuthBaseURL:    strings.TrimSpace(os.Getenv(EnvAuthBaseURL)),
		FHIRBaseURL:    strings.TrimSpace(os.Getenv(EnvFHIRBaseURL)),
	}
	if path := strings.TrimSpace(os.Getenv(EnvCredentialsFile)); path != "" {
		creds, err := loadCredentialsFile(path)
		if err != nil {
			return Config{}, err
		}
		cfg.OrganizationID = strings.TrimSpace(creds.OrganizationID)
		cfg.ClientID = strings.TrimSpace(creds.ClientID)
		cfg.ClientSecret = creds.ClientSecret
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Client is a per-facility SATUSEHAT client. Safe for concurrent use;
// the token cache and auth backoff are shared.
type Client struct {
	cfg  Config
	http *http.Client

	mu            sync.Mutex
	token         string
	tokenExpiry   time.Time
	lastAuthFail  time.Time
	authFailCount int
}

// NewClient validates cfg and returns a client. It performs no I/O.
func NewClient(cfg Config) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	return &Client{cfg: cfg, http: hc}, nil
}

// OrganizationID returns the facility Organization this client is
// bound to. A credential pair serves exactly one Organization;
// sending any other is rejected by SATUSEHAT as a business rule, so
// this client refuses it locally first.
func (c *Client) OrganizationID() string { return c.cfg.OrganizationID }

// Mode returns the configured environment.
func (c *Client) Mode() Mode { return c.cfg.Mode }

const (
	// tokenSkew refreshes slightly before the documented expiry
	// (expires_in 3599s) so a request never rides a dying token.
	tokenSkew = 60 * time.Second
	// authBackoff mirrors the documented auth rate limit: after a
	// failed token request, wait a minute before trying again.
	authBackoff = time.Minute
)

func (c *Client) accessToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.cfg.Now()
	if !forceRefresh && c.token != "" && now.Add(tokenSkew).Before(c.tokenExpiry) {
		return c.token, nil
	}
	if !c.lastAuthFail.IsZero() && now.Sub(c.lastAuthFail) < authBackoff {
		return "", ErrAuthBackoff
	}

	form := url.Values{}
	form.Set("client_id", c.cfg.ClientID)
	form.Set("client_secret", c.cfg.ClientSecret)
	endpoint := c.cfg.authBase() + "/accesstoken?grant_type=client_credentials"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("satusehat: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.http.Do(req)
	if err != nil {
		c.lastAuthFail = now
		c.authFailCount++
		return "", fmt.Errorf("satusehat: token request transport error: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.lastAuthFail = now
		c.authFailCount++
		c.token = ""
		return "", &APIError{StatusCode: resp.StatusCode, Resource: "oauth2/token"}
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		c.lastAuthFail = now
		c.authFailCount++
		return "", errors.New("satusehat: token response carried no access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	c.token = parsed.AccessToken
	c.tokenExpiry = now.Add(ttl)
	c.lastAuthFail = time.Time{}
	c.authFailCount = 0
	return c.token, nil
}

// doFHIR performs one FHIR request with bounded retry: transport
// errors and 5xx retry with backoff, 4xx never retries blindly, and
// a single 401 triggers one token refresh + replay.
func (c *Client) doFHIR(ctx context.Context, method, path string, query url.Values, payload any, resource string) (int, []byte, error) {
	var body []byte
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("satusehat: encode %s: %w", resource, err)
		}
		body = encoded
	}
	endpoint := c.cfg.fhirBase() + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	refreshed := false
	var lastErr error
	for attempt := 1; attempt <= c.cfg.MaxAttempts; attempt++ {
		token, err := c.accessToken(ctx, refreshed)
		if err != nil {
			return 0, nil, err
		}
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
		if err != nil {
			return 0, nil, fmt.Errorf("satusehat: build %s request: %w", resource, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/fhir+json")
		if body != nil {
			req.Header.Set("Content-Type", "application/fhir+json")
		}

		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("satusehat: %s transport error: %w", resource, err)
			if attempt == c.cfg.MaxAttempts {
				return 0, nil, lastErr
			}
			if serr := c.cfg.Sleep(ctx, backoffFor(attempt)); serr != nil {
				return 0, nil, serr
			}
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp.StatusCode, respBody, nil
		case resp.StatusCode == http.StatusUnauthorized && !refreshed:
			// One refresh + replay, then stop: a second 401 is a
			// credential/permission problem, not a retry problem.
			refreshed = true
			c.mu.Lock()
			c.token = ""
			c.mu.Unlock()
			continue
		case resp.StatusCode >= 500 && attempt < c.cfg.MaxAttempts:
			lastErr = &APIError{StatusCode: resp.StatusCode, Resource: resource}
			if serr := c.cfg.Sleep(ctx, backoffFor(attempt)); serr != nil {
				return 0, nil, serr
			}
			continue
		default:
			return resp.StatusCode, nil, &APIError{StatusCode: resp.StatusCode, Resource: resource}
		}
	}
	if lastErr != nil {
		return 0, nil, lastErr
	}
	return 0, nil, fmt.Errorf("satusehat: %s request exhausted retries", resource)
}

func backoffFor(attempt int) time.Duration {
	// 250ms, 500ms, 1s, ... capped; SATUSEHAT calls are operator
	// pace, not a hot loop.
	d := 250 * time.Millisecond << (attempt - 1)
	if d > 4*time.Second {
		d = 4 * time.Second
	}
	return d
}

// PatientRef is the result of an MPI lookup: the IHS number and the
// FHIR resource id. The NIK used for the lookup is not retained.
type PatientRef struct {
	IHSNumber  string
	ResourceID string
}

// LookupPatientByNIK resolves a NIK to an IHS number through the MPI:
// GET Patient?identifier=https://fhir.kemkes.go.id/id/nik|<nik>.
//
// The caller must already hold the NIK under a lawful basis (patient
// consent / care relationship). This package never collects, stores,
// or logs it; the value exists only in this call and the query it
// builds. Zero matches is ErrPatientNotFound, more than one is
// ErrAmbiguousPatient — identity is never guessed.
func (c *Client) LookupPatientByNIK(ctx context.Context, nik string) (PatientRef, error) {
	nik = strings.TrimSpace(nik)
	if len(nik) != 16 || !isAllDigits(nik) {
		return PatientRef{}, errors.New("satusehat: NIK must be 16 digits")
	}
	query := url.Values{}
	query.Set("identifier", NIKIdentifierSystem+"|"+nik)
	_, body, err := c.doFHIR(ctx, http.MethodGet, "/Patient", query, nil, "Patient")
	if err != nil {
		return PatientRef{}, err
	}
	var bundle struct {
		ResourceType string `json:"resourceType"`
		Entry        []struct {
			Resource struct {
				ResourceType string `json:"resourceType"`
				ID           string `json:"id"`
				Identifier   []struct {
					System string `json:"system"`
					Value  string `json:"value"`
				} `json:"identifier"`
			} `json:"resource"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &bundle); err != nil {
		return PatientRef{}, errors.New("satusehat: Patient search response was not a FHIR Bundle")
	}
	var patients []PatientRef
	for _, entry := range bundle.Entry {
		if entry.Resource.ResourceType != "Patient" {
			continue
		}
		ref := PatientRef{ResourceID: entry.Resource.ID}
		for _, id := range entry.Resource.Identifier {
			if id.System == IHSIdentifierSystem {
				ref.IHSNumber = id.Value
			}
		}
		patients = append(patients, ref)
	}
	switch len(patients) {
	case 0:
		return PatientRef{}, ErrPatientNotFound
	case 1:
		if patients[0].IHSNumber == "" {
			return PatientRef{}, errors.New("satusehat: MPI Patient carried no IHS identifier")
		}
		return patients[0], nil
	default:
		return PatientRef{}, ErrAmbiguousPatient
	}
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// Encounter statuses SIGAP maps onto (FHIR R4 Encounter.status subset
// used by the queue/appointment lifecycle). Arrived is the status the
// sandbox smoke created with; a visit with no recorded diagnosis
// stays arrived rather than being finished on fabricated content.
const (
	EncounterPlanned    = "planned"
	EncounterArrived    = "arrived"
	EncounterInProgress = "in-progress"
	EncounterFinished   = "finished"
	EncounterCancelled  = "cancelled"
)

// StatusPeriod is one Encounter.statusHistory entry.
type StatusPeriod struct {
	Status   string
	StartsAt time.Time
	EndsAt   time.Time // optional; zero omits period.end
}

// EncounterInput is the SIGAP-side snapshot an Encounter is built
// from. Only references and lifecycle data travel; clinical content
// travels only as a reference to a Condition the caller already
// created from a real recorded diagnosis.
type EncounterInput struct {
	// IdentifierValue is the SIGAP visit id (queue ticket or
	// appointment id), carried under
	// EncounterIdentifierSystemPrefix+parent Organization so a
	// correction can find its resource.
	IdentifierValue string
	PatientIHS      string
	// OrganizationID may be empty (the client's facility is used);
	// a different value is refused locally. This must be the PARENT
	// Organization (see registry.go).
	OrganizationID  string
	LocationID      string // optional SATUSEHAT Location id
	PractitionerIHS string // optional
	Status          string
	StartsAt        time.Time
	EndsAt          time.Time // optional
	// History, when set, is sent as statusHistory verbatim. When
	// empty, a single entry for Status starting at StartsAt is sent.
	History []StatusPeriod
	// DiagnosisConditionID references an already-stored Condition.
	// Required for Status=finished: the sandbox rejects a finished
	// Encounter without diagnosis, so this client refuses locally
	// first instead of spending a call to learn it.
	DiagnosisConditionID string
}

// AppointmentSnapshot is the minimal SIGAP appointment shape the
// mapper needs, decoupled from handler/service types.
type AppointmentSnapshot struct {
	ID              string
	PatientIHS      string
	LocationID      string
	PractitionerIHS string
	// Status is the SIGAP lifecycle word; see MapAppointmentStatus.
	Status   string
	StartsAt time.Time
	EndsAt   time.Time
}

// MapAppointmentStatus maps a SIGAP appointment/queue status onto the
// FHIR Encounter status. Unknown words are an error, never a guess.
func MapAppointmentStatus(sigapStatus string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(sigapStatus)) {
	case "booked", "scheduled", "confirmed", "planned", "waiting":
		return EncounterPlanned, nil
	case "checked_in", "checked-in", "queued", "arrived":
		return EncounterArrived, nil
	case "in_progress", "in-progress", "called", "serving", "in_service":
		return EncounterInProgress, nil
	case "completed", "finished", "done":
		return EncounterFinished, nil
	case "cancelled", "canceled", "no_show", "no-show":
		return EncounterCancelled, nil
	default:
		return "", fmt.Errorf("satusehat: unmapped SIGAP appointment status %q", sigapStatus)
	}
}

// EncounterFromAppointment builds the EncounterInput for a snapshot.
func EncounterFromAppointment(snap AppointmentSnapshot) (EncounterInput, error) {
	status, err := MapAppointmentStatus(snap.Status)
	if err != nil {
		return EncounterInput{}, err
	}
	return EncounterInput{
		IdentifierValue: snap.ID,
		PatientIHS:      snap.PatientIHS,
		LocationID:      snap.LocationID,
		PractitionerIHS: snap.PractitionerIHS,
		Status:          status,
		StartsAt:        snap.StartsAt,
		EndsAt:          snap.EndsAt,
	}, nil
}

// fhirDateTime renders an instant the way the sandbox accepts: real
// ISO 8601 with colons (RFC 3339), in UTC. The smoke's rejected
// payloads carried locale separators ('2026-12-30T06.59.22Z'); Go's
// RFC3339 formatting cannot produce those.
func fhirDateTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func (c *Client) buildEncounter(in EncounterInput) (map[string]any, error) {
	org := strings.TrimSpace(in.OrganizationID)
	if org == "" {
		org = c.cfg.OrganizationID
	}
	if org != c.cfg.OrganizationID {
		return nil, errors.New("satusehat: Encounter organization differs from this client's facility Organization")
	}
	if strings.TrimSpace(in.PatientIHS) == "" {
		return nil, errors.New("satusehat: Encounter requires a patient IHS number")
	}
	switch in.Status {
	case EncounterPlanned, EncounterArrived, EncounterInProgress, EncounterFinished, EncounterCancelled:
	default:
		return nil, fmt.Errorf("satusehat: unsupported Encounter status %q", in.Status)
	}
	if in.Status == EncounterFinished && strings.TrimSpace(in.DiagnosisConditionID) == "" {
		return nil, errors.New("satusehat: finished Encounter requires a stored Condition diagnosis (sandbox rejects finished without diagnosis)")
	}
	if in.StartsAt.IsZero() {
		return nil, errors.New("satusehat: Encounter requires a start time")
	}
	if !in.EndsAt.IsZero() && in.EndsAt.Before(in.StartsAt) {
		return nil, errors.New("satusehat: Encounter end precedes its start")
	}
	// The sandbox rejects future period datetimes. A small skew
	// allowance covers clock drift; beyond it the caller's snapshot
	// is wrong and must not be sent.
	now := c.cfg.Now()
	if in.StartsAt.After(now.Add(5 * time.Minute)) {
		return nil, errors.New("satusehat: Encounter start is in the future")
	}
	if !in.EndsAt.IsZero() && in.EndsAt.After(now.Add(5*time.Minute)) {
		return nil, errors.New("satusehat: Encounter end is in the future")
	}

	enc := map[string]any{
		"resourceType": "Encounter",
		"status":       in.Status,
		"class": map[string]any{
			"system":  "http://terminology.hl7.org/CodeSystem/v3-ActCode",
			"code":    "AMB",
			"display": "ambulatory",
		},
		"subject":         map[string]any{"reference": "Patient/" + in.PatientIHS},
		"serviceProvider": map[string]any{"reference": "Organization/" + org},
		"period":          map[string]any{"start": fhirDateTime(in.StartsAt)},
	}
	if strings.TrimSpace(in.IdentifierValue) != "" {
		enc["identifier"] = []map[string]any{{
			"system": EncounterIdentifierSystemPrefix + org,
			"value":  in.IdentifierValue,
		}}
	}
	if !in.EndsAt.IsZero() {
		enc["period"].(map[string]any)["end"] = fhirDateTime(in.EndsAt)
	}
	history := in.History
	if len(history) == 0 {
		history = []StatusPeriod{{Status: in.Status, StartsAt: in.StartsAt, EndsAt: in.EndsAt}}
	}
	hist := make([]map[string]any, 0, len(history))
	for _, h := range history {
		if h.StartsAt.IsZero() {
			return nil, errors.New("satusehat: Encounter statusHistory entry requires a start time")
		}
		period := map[string]any{"start": fhirDateTime(h.StartsAt)}
		if !h.EndsAt.IsZero() {
			period["end"] = fhirDateTime(h.EndsAt)
		}
		hist = append(hist, map[string]any{"status": h.Status, "period": period})
	}
	enc["statusHistory"] = hist
	if strings.TrimSpace(in.PractitionerIHS) != "" {
		enc["participant"] = []map[string]any{{
			"type": []map[string]any{{
				"coding": []map[string]any{{
					"system":  "http://terminology.hl7.org/CodeSystem/v3-ParticipationType",
					"code":    "ATND",
					"display": "attender",
				}},
			}},
			"individual": map[string]any{"reference": "Practitioner/" + in.PractitionerIHS},
		}}
	}
	if strings.TrimSpace(in.LocationID) != "" {
		enc["location"] = []map[string]any{{
			"location": map[string]any{"reference": "Location/" + in.LocationID},
		}}
	}
	if strings.TrimSpace(in.DiagnosisConditionID) != "" {
		enc["diagnosis"] = []map[string]any{{
			"condition": map[string]any{"reference": "Condition/" + in.DiagnosisConditionID},
			"use": map[string]any{
				"coding": []map[string]any{{
					"system":  DiagnosisRoleSystem,
					"code":    DiagnosisUseDischarge,
					"display": "Discharge diagnosis",
				}},
			},
			"rank": 1,
		}}
	}
	return enc, nil
}

// EncounterResult is the id/version SATUSEHAT assigned.
type EncounterResult struct {
	ID        string
	VersionID string
}

func parseResourceResult(body []byte, resource string) (EncounterResult, error) {
	var parsed struct {
		ResourceType string `json:"resourceType"`
		ID           string `json:"id"`
		Meta         struct {
			VersionID string `json:"versionId"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.ID == "" {
		return EncounterResult{}, fmt.Errorf("satusehat: %s response carried no id", resource)
	}
	return EncounterResult{ID: parsed.ID, VersionID: parsed.Meta.VersionID}, nil
}

// CreateEncounter POSTs a new Encounter.
func (c *Client) CreateEncounter(ctx context.Context, in EncounterInput) (EncounterResult, error) {
	payload, err := c.buildEncounter(in)
	if err != nil {
		return EncounterResult{}, err
	}
	_, body, err := c.doFHIR(ctx, http.MethodPost, "/Encounter", nil, payload, "Encounter")
	if err != nil {
		return EncounterResult{}, err
	}
	return parseResourceResult(body, "Encounter")
}

// UpdateEncounter PUTs a correction/lifecycle change to the same
// Encounter id. A correction never mints a new resource.
func (c *Client) UpdateEncounter(ctx context.Context, encounterID string, in EncounterInput) (EncounterResult, error) {
	if strings.TrimSpace(encounterID) == "" {
		return EncounterResult{}, errors.New("satusehat: UpdateEncounter requires the existing Encounter id")
	}
	payload, err := c.buildEncounter(in)
	if err != nil {
		return EncounterResult{}, err
	}
	payload["id"] = encounterID
	_, body, err := c.doFHIR(ctx, http.MethodPut, "/Encounter/"+url.PathEscape(encounterID), nil, payload, "Encounter")
	if err != nil {
		return EncounterResult{}, err
	}
	return parseResourceResult(body, "Encounter")
}

// ConditionInput is a recorded diagnosis the caller already holds.
// SIGAP has no clinical module today, so nothing in the wired worker
// constructs one yet; the type exists so that when a diagnosis is
// recorded, the finished-Encounter sequence the sandbox proved
// (create Condition, then PUT Encounter referencing it) has a home
// that cannot be filled with invented content by accident: every
// field is required.
type ConditionInput struct {
	PatientIHS  string
	EncounterID string
	ICD10Code   string
	Display     string
	RecordedAt  time.Time
}

// CreateCondition POSTs an encounter-diagnosis Condition.
func (c *Client) CreateCondition(ctx context.Context, in ConditionInput) (EncounterResult, error) {
	if strings.TrimSpace(in.PatientIHS) == "" || strings.TrimSpace(in.EncounterID) == "" ||
		strings.TrimSpace(in.ICD10Code) == "" || strings.TrimSpace(in.Display) == "" {
		return EncounterResult{}, errors.New("satusehat: Condition requires patient IHS, Encounter id, ICD-10 code and display")
	}
	if in.RecordedAt.IsZero() {
		return EncounterResult{}, errors.New("satusehat: Condition requires a recorded time")
	}
	if in.RecordedAt.After(c.cfg.Now().Add(5 * time.Minute)) {
		return EncounterResult{}, errors.New("satusehat: Condition recorded time is in the future")
	}
	payload := map[string]any{
		"resourceType": "Condition",
		"clinicalStatus": map[string]any{
			"coding": []map[string]any{{
				"system":  "http://terminology.hl7.org/CodeSystem/condition-clinical",
				"code":    "active",
				"display": "Active",
			}},
		},
		"category": []map[string]any{{
			"coding": []map[string]any{{
				"system":  "http://terminology.hl7.org/CodeSystem/condition-category",
				"code":    "encounter-diagnosis",
				"display": "Encounter Diagnosis",
			}},
		}},
		"code": map[string]any{
			"coding": []map[string]any{{
				"system":  ICD10System,
				"code":    strings.TrimSpace(in.ICD10Code),
				"display": strings.TrimSpace(in.Display),
			}},
		},
		"subject":      map[string]any{"reference": "Patient/" + in.PatientIHS},
		"encounter":    map[string]any{"reference": "Encounter/" + in.EncounterID},
		"recordedDate": fhirDateTime(in.RecordedAt),
	}
	_, body, err := c.doFHIR(ctx, http.MethodPost, "/Condition", nil, payload, "Condition")
	if err != nil {
		return EncounterResult{}, err
	}
	return parseResourceResult(body, "Condition")
}
