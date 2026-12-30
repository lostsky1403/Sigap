package satusehat

// Fase 4 wiring: the per-facility configuration registry and the
// master flag.
//
// SIGAP_SATUSEHAT_ENABLED is the single switch. It defaults OFF, and
// off means zero behaviour change: the configuration file is not even
// read, no sync row is enqueued, no worker runs, and the admin routes
// answer an honest 503. Turning it on is a deliberate operator act
// per deployment; which facilities actually sync is then decided by
// the configuration file, one entry per SIGAP facility.
//
// The file maps facility_id -> {environment, organization_id,
// client_id, client_secret, location_id?}. It holds secrets, so it
// lives outside the repository and the database, mode 0600, and a
// group/world-readable file is refused — the same contract as the
// single-facility credentials file and the field key. organization_id
// is the PARENT Organization: the 2026-12-30 sandbox smoke proved
// serviceProvider (and the Encounter identifier system) must carry the
// parent, and a sub-organization id is rejected by SATUSEHAT.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// EnvEnabled is the master flag. Only "true" (case-insensitive)
	// turns SATUSEHAT wiring on; anything else, including unset, is
	// off. There is no other way to enable it.
	EnvEnabled = "SIGAP_SATUSEHAT_ENABLED"
	// EnvConfigFile points at the per-facility JSON configuration
	// (mode 0600). Required when the flag is on: enabling the wiring
	// with no facility configured is an operator error, refused at
	// boot rather than silently syncing nothing.
	EnvConfigFile = "SIGAP_SATUSEHAT_CONFIG_FILE"
	// EnvSyncIntervalSeconds bounds the outbox worker poll interval.
	// Unset or invalid means the default; the worker never runs when
	// the flag is off, whatever this says.
	EnvSyncIntervalSeconds = "SIGAP_SATUSEHAT_SYNC_INTERVAL_SECONDS"
)

// Enabled reports whether the master flag is on. It reads only the
// flag itself — never the configuration file — so callers can gate
// behaviour on it without touching secrets.
func Enabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(EnvEnabled)), "true")
}

// SyncInterval is the worker poll interval from the environment,
// clamped to [5s, 1h] with a 60s default.
func SyncInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv(EnvSyncIntervalSeconds))
	if raw == "" {
		return time.Minute
	}
	var secs int
	if _, err := fmt.Sscanf(raw, "%d", &secs); err != nil || secs <= 0 {
		return time.Minute
	}
	d := time.Duration(secs) * time.Second
	if d < 5*time.Second {
		return 5 * time.Second
	}
	if d > time.Hour {
		return time.Hour
	}
	return d
}

// FacilityConfig is one facility's SATUSEHAT binding as written in
// the configuration file. ClientSecret is a secret: never log this
// struct.
type FacilityConfig struct {
	Environment    Mode   `json:"environment"`
	OrganizationID string `json:"organization_id"`
	ClientID       string `json:"client_id"`
	ClientSecret   string `json:"client_secret"`
	// LocationID is the optional SATUSEHAT Location resource id for
	// this facility; when set it travels on the Encounter.
	LocationID string `json:"location_id,omitempty"`
}

// Registry is the loaded per-facility configuration. A facility with
// no entry is simply not connected: its visits record a
// facility_not_configured skip instead of syncing.
type Registry struct {
	facilities map[string]FacilityConfig
	clients    map[string]*Client
	// clientFactory builds a client for one facility; tests replace
	// it to point at a mock server. Nil means NewClient with the
	// environment base-URL overrides applied.
	clientFactory func(facilityID string, fc FacilityConfig) (*Client, error)
}

// FacilityIDs lists the configured SIGAP facility ids (never secrets).
func (r *Registry) FacilityIDs() []string {
	if r == nil {
		return nil
	}
	ids := make([]string, 0, len(r.facilities))
	for id := range r.facilities {
		ids = append(ids, id)
	}
	return ids
}

// Configured reports whether a facility has a SATUSEHAT binding.
func (r *Registry) Configured(facilityID string) bool {
	if r == nil {
		return false
	}
	_, ok := r.facilities[facilityID]
	return ok
}

// Facility returns the binding for a facility, if any.
func (r *Registry) Facility(facilityID string) (FacilityConfig, bool) {
	if r == nil {
		return FacilityConfig{}, false
	}
	fc, ok := r.facilities[facilityID]
	return fc, ok
}

// ClientFor returns the (cached) client bound to a facility's
// Organization, or ok=false when the facility is not configured.
// Clients are built lazily so a registry load performs no network
// I/O and one facility's bad override cannot break another's client
// construction at boot; construction errors surface here, per visit.
func (r *Registry) ClientFor(facilityID string) (*Client, FacilityConfig, bool, error) {
	if r == nil {
		return nil, FacilityConfig{}, false, nil
	}
	fc, ok := r.facilities[facilityID]
	if !ok {
		return nil, FacilityConfig{}, false, nil
	}
	if c, ok := r.clients[facilityID]; ok {
		return c, fc, true, nil
	}
	factory := r.clientFactory
	if factory == nil {
		factory = defaultClientFactory
	}
	c, err := factory(facilityID, fc)
	if err != nil {
		return nil, fc, true, err
	}
	if r.clients == nil {
		r.clients = map[string]*Client{}
	}
	r.clients[facilityID] = c
	return c, fc, true, nil
}

func defaultClientFactory(_ string, fc FacilityConfig) (*Client, error) {
	return NewClient(Config{
		Mode:           fc.Environment,
		OrganizationID: fc.OrganizationID,
		ClientID:       fc.ClientID,
		ClientSecret:   fc.ClientSecret,
		// Documented endpoint-move / test overrides; validate()
		// still refuses cross-mode hosts and non-https off loopback.
		AuthBaseURL: strings.TrimSpace(os.Getenv(EnvAuthBaseURL)),
		FHIRBaseURL: strings.TrimSpace(os.Getenv(EnvFHIRBaseURL)),
	})
}

// NewRegistry builds a registry from an in-memory map (tests, and
// LoadRegistry after parsing). Every entry is validated: a facility
// id that is not a UUID, an unknown environment, or a missing
// credential fails the whole load — a half-valid file must not sync
// some facilities under a configuration the operator did not review.
func NewRegistry(facilities map[string]FacilityConfig) (*Registry, error) {
	if len(facilities) == 0 {
		return nil, errors.New("satusehat: configuration names no facility")
	}
	clean := make(map[string]FacilityConfig, len(facilities))
	for id, fc := range facilities {
		parsed, err := uuid.Parse(strings.TrimSpace(id))
		if err != nil {
			return nil, fmt.Errorf("satusehat: configuration key %q is not a facility UUID", id)
		}
		fc.OrganizationID = strings.TrimSpace(fc.OrganizationID)
		fc.ClientID = strings.TrimSpace(fc.ClientID)
		fc.LocationID = strings.TrimSpace(fc.LocationID)
		cfg := Config{
			Mode:           fc.Environment,
			OrganizationID: fc.OrganizationID,
			ClientID:       fc.ClientID,
			ClientSecret:   fc.ClientSecret,
		}
		if err := cfg.validate(); err != nil {
			return nil, fmt.Errorf("satusehat: facility %s: %w", parsed, err)
		}
		clean[parsed.String()] = fc
	}
	return &Registry{facilities: clean, clients: map[string]*Client{}}, nil
}

// LoadRegistry is the boot-time entry point.
//
// Flag off: returns (nil, nil) WITHOUT reading the configuration
// file — off means off, even if the file is missing, unreadable, or
// garbage. Flag on: the file must exist, be mode 0600, and parse as
// the facility map; any problem is an error the caller treats as
// fatal, because an operator who flipped the flag and got a silently
// inert integration would believe visits are syncing when none are.
func LoadRegistry() (*Registry, error) {
	if !Enabled() {
		return nil, nil
	}
	path := strings.TrimSpace(os.Getenv(EnvConfigFile))
	if path == "" {
		return nil, fmt.Errorf("satusehat: %s is on but %s is not set", EnvEnabled, EnvConfigFile)
	}
	return LoadRegistryFile(path)
}

// LoadRegistryFile reads and validates one configuration file.
func LoadRegistryFile(path string) (*Registry, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("satusehat: stat configuration file: %w", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("satusehat: configuration file %s has mode %04o; want 0600 (chmod 600 %s)", path, perm, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("satusehat: read configuration file: %w", err)
	}
	var facilities map[string]FacilityConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&facilities); err != nil {
		// Never echo file content: it holds client secrets.
		return nil, errors.New("satusehat: configuration file is not valid JSON mapping facility_id to {environment, organization_id, client_id, client_secret, location_id?}")
	}
	return NewRegistry(facilities)
}
