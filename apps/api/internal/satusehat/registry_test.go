package satusehat

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

const testFacilityID = "11111111-1111-4111-8111-111111111111"

func writeConfigFile(t *testing.T, body string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "satusehat.json")
	if err := os.WriteFile(path, []byte(body), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

// Flag off must mean zero behaviour change: the configuration file is
// not even read, so a missing/garbage/unreadable file is irrelevant
// and no client (hence no network call) can be built.
func TestLoadRegistryFlagOffReadsNothing(t *testing.T) {
	t.Setenv(EnvEnabled, "")
	t.Setenv(EnvConfigFile, filepath.Join(t.TempDir(), "does-not-exist.json"))
	reg, err := LoadRegistry()
	if err != nil || reg != nil {
		t.Fatalf("flag off: reg=%v err=%v, want nil/nil", reg, err)
	}

	// Garbage file, world-readable: still irrelevant while off.
	garbage := writeConfigFile(t, "not json at all", 0o644)
	t.Setenv(EnvConfigFile, garbage)
	reg, err = LoadRegistry()
	if err != nil || reg != nil {
		t.Fatalf("flag off with garbage file: reg=%v err=%v, want nil/nil", reg, err)
	}
	if Enabled() {
		t.Fatal("Enabled() true with flag unset")
	}
}

// Flag on with no file, a readable-by-others file, or an invalid
// entry fails closed at load: an operator who flipped the flag must
// not get a silently inert integration.
func TestLoadRegistryFlagOnFailsClosed(t *testing.T) {
	t.Setenv(EnvEnabled, "true")

	t.Setenv(EnvConfigFile, "")
	if _, err := LoadRegistry(); err == nil {
		t.Fatal("flag on without config file accepted")
	}

	readable := writeConfigFile(t, `{"`+testFacilityID+`":{"environment":"sandbox","organization_id":"org-1","client_id":"cid","client_secret":"dummy-secret"}}`, 0o644)
	t.Setenv(EnvConfigFile, readable)
	if _, err := LoadRegistry(); err == nil {
		t.Fatal("group/world-readable config file accepted")
	}

	badEnv := writeConfigFile(t, `{"`+testFacilityID+`":{"environment":"staging","organization_id":"org-1","client_id":"cid","client_secret":"dummy-secret"}}`, 0o600)
	t.Setenv(EnvConfigFile, badEnv)
	if _, err := LoadRegistry(); err == nil {
		t.Fatal("unknown environment accepted")
	}

	noSecret := writeConfigFile(t, `{"`+testFacilityID+`":{"environment":"sandbox","organization_id":"org-1","client_id":"cid"}}`, 0o600)
	t.Setenv(EnvConfigFile, noSecret)
	if _, err := LoadRegistry(); err == nil {
		t.Fatal("missing client_secret accepted")
	}

	unknownField := writeConfigFile(t, `{"`+testFacilityID+`":{"environment":"sandbox","organization_id":"org-1","client_id":"cid","client_secret":"dummy-secret","surprise":true}}`, 0o600)
	t.Setenv(EnvConfigFile, unknownField)
	if _, err := LoadRegistry(); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestLoadRegistryValidAndClientFor(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv(EnvAuthBaseURL, server.URL+"/oauth2/v1")
	t.Setenv(EnvFHIRBaseURL, server.URL+"/fhir-r4/v1")

	path := writeConfigFile(t, `{"`+testFacilityID+`":{"environment":"sandbox","organization_id":"org-parent-1","client_id":"cid","client_secret":"dummy-secret","location_id":"loc-1"}}`, 0o600)
	t.Setenv(EnvEnabled, "true")
	t.Setenv(EnvConfigFile, path)
	reg, err := LoadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if !reg.Configured(testFacilityID) {
		t.Fatal("facility not configured after load")
	}
	if reg.Configured("22222222-2222-4222-8222-222222222222") {
		t.Fatal("unconfigured facility reported configured")
	}
	client, fc, ok, err := reg.ClientFor(testFacilityID)
	if err != nil || !ok || client == nil {
		t.Fatalf("ClientFor: ok=%v err=%v", ok, err)
	}
	if client.OrganizationID() != "org-parent-1" || fc.LocationID != "loc-1" {
		t.Fatalf("client org=%q location=%q", client.OrganizationID(), fc.LocationID)
	}
	// Building a client performs no network I/O.
	if calls.Load() != 0 {
		t.Fatalf("client construction made %d network calls", calls.Load())
	}
	// Cached: same client on second call.
	again, _, _, _ := reg.ClientFor(testFacilityID)
	if again != client {
		t.Fatal("ClientFor did not cache")
	}
	if _, _, ok, err := reg.ClientFor("22222222-2222-4222-8222-222222222222"); ok || err != nil {
		t.Fatalf("unconfigured ClientFor ok=%v err=%v", ok, err)
	}
}

func TestSyncIntervalClamp(t *testing.T) {
	t.Setenv(EnvSyncIntervalSeconds, "")
	if got := SyncInterval(); got.String() != "1m0s" {
		t.Fatalf("default interval = %v", got)
	}
	t.Setenv(EnvSyncIntervalSeconds, "1")
	if got := SyncInterval(); got.String() != "5s" {
		t.Fatalf("clamped interval = %v", got)
	}
	t.Setenv(EnvSyncIntervalSeconds, "garbage")
	if got := SyncInterval(); got.String() != "1m0s" {
		t.Fatalf("garbage interval = %v", got)
	}
}
