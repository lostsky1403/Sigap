// Package satusehat is the Fase 4 SATUSEHAT client library.
//
// Scope, deliberately narrow: OAuth2 client_credentials with a cached
// token, Patient IHS lookup through the MPI (by NIK), and Encounter
// create/update from a SIGAP appointment snapshot. There is no HTTP
// route, no database write, and no NIK collection or storage here: a
// caller must already hold a NIK under its own lawful basis, and the
// lookup returns only the IHS number. Clinical resources (Condition,
// Observation, Procedure, MedicationRequest) are not implemented —
// SIGAP has no clinical module yet, and fabricating clinical content
// to fill a FHIR payload is never acceptable.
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
	// AppointmentIdentifierSystem namespaces the SIGAP appointment id
	// carried on an Encounter so a correction can find its resource.
	AppointmentIdentifierSystem = "urn:sigap:appointment"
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
// used by the queue/appointment lifecycle).
const (
	EncounterPlanned    = "planned"
	EncounterInProgress = "in-progress"
	EncounterFinished   = "finished"
	EncounterCancelled  = "cancelled"
)

// EncounterInput is the SIGAP-side snapshot an Encounter is built
// from. Only references and lifecycle data travel; no clinical
// content exists in SIGAP yet, so none is sent.
type EncounterInput struct {
	// AppointmentID is the SIGAP appointment id, carried as an
	// Encounter identifier for later correction (PUT same id).
	AppointmentID string
	PatientIHS    string
	// OrganizationID may be empty (the client's facility is used);
	// a different value is refused locally.
	OrganizationID  string
	LocationID      string // optional SATUSEHAT Location id
	PractitionerIHS string // optional
	Status          string
	StartsAt        time.Time
	EndsAt          time.Time // optional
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
	case "checked_in", "checked-in", "in_progress", "in-progress", "called", "serving":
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
		AppointmentID:   snap.ID,
		PatientIHS:      snap.PatientIHS,
		LocationID:      snap.LocationID,
		PractitionerIHS: snap.PractitionerIHS,
		Status:          status,
		StartsAt:        snap.StartsAt,
		EndsAt:          snap.EndsAt,
	}, nil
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
	case EncounterPlanned, EncounterInProgress, EncounterFinished, EncounterCancelled:
	default:
		return nil, fmt.Errorf("satusehat: unsupported Encounter status %q", in.Status)
	}
	if in.StartsAt.IsZero() {
		return nil, errors.New("satusehat: Encounter requires a start time")
	}
	if !in.EndsAt.IsZero() && in.EndsAt.Before(in.StartsAt) {
		return nil, errors.New("satusehat: Encounter end precedes its start")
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
		"period":          map[string]any{"start": in.StartsAt.UTC().Format(time.RFC3339)},
	}
	if strings.TrimSpace(in.AppointmentID) != "" {
		enc["identifier"] = []map[string]any{{
			"system": AppointmentIdentifierSystem,
			"value":  in.AppointmentID,
		}}
	}
	if !in.EndsAt.IsZero() {
		enc["period"].(map[string]any)["end"] = in.EndsAt.UTC().Format(time.RFC3339)
	}
	if strings.TrimSpace(in.PractitionerIHS) != "" {
		enc["participant"] = []map[string]any{{
			"individual": map[string]any{"reference": "Practitioner/" + in.PractitionerIHS},
		}}
	}
	if strings.TrimSpace(in.LocationID) != "" {
		enc["location"] = []map[string]any{{
			"location": map[string]any{"reference": "Location/" + in.LocationID},
		}}
	}
	return enc, nil
}

// EncounterResult is the id/version SATUSEHAT assigned.
type EncounterResult struct {
	ID        string
	VersionID string
}

func parseEncounterResult(body []byte) (EncounterResult, error) {
	var parsed struct {
		ResourceType string `json:"resourceType"`
		ID           string `json:"id"`
		Meta         struct {
			VersionID string `json:"versionId"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.ID == "" {
		return EncounterResult{}, errors.New("satusehat: Encounter response carried no id")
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
	return parseEncounterResult(body)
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
	return parseEncounterResult(body)
}
