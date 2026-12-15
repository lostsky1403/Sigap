package handler

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/seal"
)

// TestSealHandler_PublicKeysFromOperatorFile: discovery serves the
// operator key document without auth and without a database; an absent
// file is an honest empty set, an invalid file is a plain-language 503.
func TestSealHandler_PublicKeysFromOperatorFile(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x41}, ed25519.SeedSize))
	doc, _ := json.Marshal(seal.KeySet{Keys: []seal.PublicKey{
		seal.NewPublicKey(priv.Public().(ed25519.PublicKey), "active", "node-test")}})
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, doc, 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewSealHandler(nil).withKeysFile(path)

	rec := httptest.NewRecorder()
	h.PublicKeys(rec, httptest.NewRequest(http.MethodGet, "/.well-known/sigap-keys", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("keys status %d: %s", rec.Code, rec.Body.String())
	}
	var ks seal.KeySet
	if err := json.Unmarshal(rec.Body.Bytes(), &ks); err != nil {
		t.Fatal(err)
	}
	if len(ks.Keys) != 1 || ks.Keys[0].KID != seal.KeyID(priv.Public().(ed25519.PublicKey)) {
		t.Fatalf("discovery document mismatch: %+v", ks)
	}
	if strings.Contains(rec.Body.String(), "PRIVATE") {
		t.Fatal("discovery document must never carry private material")
	}

	// No operator file, no database: empty set, still 200.
	rec = httptest.NewRecorder()
	NewSealHandler(nil).withKeysFile("").PublicKeys(rec,
		httptest.NewRequest(http.MethodGet, "/.well-known/sigap-keys", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"keys":[]`) {
		t.Fatalf("empty discovery = %d %s, want 200 with empty keys", rec.Code, rec.Body.String())
	}

	// Invalid operator file: 503 plain language, no internals leaked.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	NewSealHandler(nil).withKeysFile(bad).PublicKeys(rec,
		httptest.NewRequest(http.MethodGet, "/.well-known/sigap-keys", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("invalid key file status %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "nope") {
		t.Fatal("error response leaks file contents")
	}
}

// TestSealHandler_CheckpointsWithoutDB: honest 503, plain language.
func TestSealHandler_CheckpointsWithoutDB(t *testing.T) {
	h := NewSealHandler(nil)
	for _, path := range []string{"/api/v1/public/audit-checkpoints", "/api/v1/public/audit-checkpoints/latest"} {
		rec := httptest.NewRecorder()
		if strings.HasSuffix(path, "latest") {
			h.PublicLatestCheckpoint(rec, httptest.NewRequest(http.MethodGet, path, nil))
		} else {
			h.PublicCheckpoints(rec, httptest.NewRequest(http.MethodGet, path, nil))
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s without DB = %d, want 503", path, rec.Code)
		}
	}
}
