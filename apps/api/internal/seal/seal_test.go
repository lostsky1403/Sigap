package seal

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixedKey derives a deterministic test key from a seed. Test-only: the
// seed is published here on purpose so the vector below is reproducible.
func fixedKey(seedByte byte) ed25519.PrivateKey {
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	return ed25519.NewKeyFromSeed(seed)
}

func testCheckpoint(priv ed25519.PrivateKey) Checkpoint {
	return SignCheckpoint(priv, "sigap-node-test", 42, strings.Repeat("a", 64),
		283, "unverified_pre_v2", nil, time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
}

// TestCheckpoint_Vector pins the canonical payload byte-for-byte. If a
// reimplementation disagrees with this vector, it is not verifying the
// same checkpoints (docs/operations/node-seal.md).
func TestCheckpoint_Vector(t *testing.T) {
	priv := fixedKey(0x01)
	cp := testCheckpoint(priv)
	wantPayload := `{"v":1,"type":"sigap.audit_checkpoint","node_id":"sigap-node-test","kid":"` +
		KeyID(priv.Public().(ed25519.PublicKey)) +
		`","alg":"Ed25519","head_seq":42,"head_hash":"` + strings.Repeat("a", 64) +
		`","legacy_rows":283,"legacy_status":"unverified_pre_v2","prev_checkpoint_hash":null,"created_at":"2026-12-14T16:00:00.000Z"}`
	if got := string(cp.CanonicalPayload()); got != wantPayload {
		t.Fatalf("canonical payload mismatch:\n got %s\nwant %s", got, wantPayload)
	}
	if cp.CheckpointHash != cp.ComputeHash() {
		t.Fatalf("checkpoint_hash %s != computed %s", cp.CheckpointHash, cp.ComputeHash())
	}
	keys := KeySet{Keys: []PublicKey{NewPublicKey(priv.Public().(ed25519.PublicKey), "active", "sigap-node-test")}}
	if err := cp.VerifySignature(keys); err != nil {
		t.Fatalf("vector checkpoint does not verify: %v", err)
	}
	// Ed25519 is deterministic: re-signing the same statement yields the
	// same signature bytes.
	if again := testCheckpoint(priv); again.Signature != cp.Signature {
		t.Fatal("Ed25519 signature not deterministic across identical checkpoints")
	}
}

func TestCheckpoint_VerifyRejects(t *testing.T) {
	priv := fixedKey(0x02)
	other := fixedKey(0x03)
	keys := KeySet{Keys: []PublicKey{NewPublicKey(priv.Public().(ed25519.PublicKey), "active", "n")}}
	base := testCheckpoint(priv)

	cases := []struct {
		name   string
		mutate func(*Checkpoint)
		keys   KeySet
	}{
		{"head_hash swapped", func(c *Checkpoint) { c.HeadHash = strings.Repeat("b", 64) }, keys},
		{"head_seq bumped", func(c *Checkpoint) { c.HeadSeq++ }, keys},
		{"node renamed", func(c *Checkpoint) { c.NodeID = "other-node" }, keys},
		{"created_at moved", func(c *Checkpoint) { c.CreatedAt = "2026-12-15T16:00:00.000Z" }, keys},
		{"signature zeroed", func(c *Checkpoint) {
			c.Signature = base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		}, keys},
		{"signature garbage", func(c *Checkpoint) { c.Signature = "!!!" }, keys},
		{"unknown signer", func(c *Checkpoint) {}, KeySet{Keys: []PublicKey{
			NewPublicKey(other.Public().(ed25519.PublicKey), "active", "n")}}},
		{"revoked signer", func(c *Checkpoint) {}, KeySet{Keys: []PublicKey{
			NewPublicKey(priv.Public().(ed25519.PublicKey), "revoked", "n")}}},
		{"wrong version", func(c *Checkpoint) { c.Version = 2 }, keys},
		{"wrong alg", func(c *Checkpoint) { c.Alg = "none" }, keys},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := base
			tc.mutate(&cp)
			if err := cp.VerifySignature(tc.keys); err == nil {
				t.Fatalf("tampered checkpoint (%s) verified; want rejection", tc.name)
			}
		})
	}

	// Retired keys still verify: that is what makes rotation safe.
	retired := KeySet{Keys: []PublicKey{NewPublicKey(priv.Public().(ed25519.PublicKey), "retired", "n")}}
	if err := base.VerifySignature(retired); err != nil {
		t.Fatalf("retired key must still verify old checkpoints: %v", err)
	}
}

// TestCheckpoint_Rotation proves old checkpoints verify after rotation:
// checkpoint 1 signed by key A, checkpoint 2 by key B, key set carries A
// retired + B active, linkage intact.
func TestCheckpoint_Rotation(t *testing.T) {
	keyA := fixedKey(0x0a)
	keyB := fixedKey(0x0b)
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	cp1 := SignCheckpoint(keyA, "node", 10, strings.Repeat("a", 64), 0, "none", nil, now)
	cp2 := SignCheckpoint(keyB, "node", 25, strings.Repeat("b", 64), 0, "none",
		&cp1.CheckpointHash, now.Add(24*time.Hour))

	keys := KeySet{Keys: []PublicKey{
		NewPublicKey(keyA.Public().(ed25519.PublicKey), "retired", "node"),
		NewPublicKey(keyB.Public().(ed25519.PublicKey), "active", "node"),
	}}
	for _, cp := range []Checkpoint{cp1, cp2} {
		if err := cp.VerifySignature(keys); err != nil {
			t.Fatalf("checkpoint kid %s does not verify after rotation: %v", cp.KID, err)
		}
	}
	if err := VerifyCheckpointChain([]Checkpoint{cp1, cp2}); err != nil {
		t.Fatalf("rotated checkpoint chain does not link: %v", err)
	}
	// Deleting cp1 from the published history breaks cp2's link.
	if err := VerifyCheckpointChain([]Checkpoint{cp2}); err == nil {
		t.Fatal("history with first checkpoint deleted must be rejected")
	}
	// Reordering is rejected too.
	if err := VerifyCheckpointChain([]Checkpoint{cp2, cp1}); err == nil {
		t.Fatal("reordered checkpoint history must be rejected")
	}
}

func TestCheckpoint_VerifyAgainstHead(t *testing.T) {
	cp := testCheckpoint(fixedKey(0x04))
	head := func(seq int64) (string, bool) {
		if seq == 42 {
			return strings.Repeat("a", 64), true
		}
		return "", false
	}
	if err := cp.VerifyAgainstHead(head); err != nil {
		t.Fatalf("matching head rejected: %v", err)
	}
	rewritten := func(seq int64) (string, bool) { return strings.Repeat("c", 64), true }
	if err := cp.VerifyAgainstHead(rewritten); err == nil {
		t.Fatal("rewritten history (different head hash) must be rejected")
	}
	truncated := func(seq int64) (string, bool) { return "", false }
	if err := cp.VerifyAgainstHead(truncated); err == nil {
		t.Fatal("truncated chain must be rejected")
	}
}

func TestKeyID_DerivedAndBound(t *testing.T) {
	priv := fixedKey(0x05)
	pub := priv.Public().(ed25519.PublicKey)
	k := NewPublicKey(pub, "active", "node")
	if k.KID != KeyID(pub) || len(k.KID) != 32 {
		t.Fatalf("kid %q not the derived 32-hex id", k.KID)
	}
	if _, err := k.Decode(); err != nil {
		t.Fatalf("own key document does not decode: %v", err)
	}
	// A kid edited to point at this key from another key is rejected.
	forged := k
	forged.KID = KeyID(fixedKey(0x06).Public().(ed25519.PublicKey))
	if _, err := forged.Decode(); err == nil {
		t.Fatal("kid/material mismatch must be rejected")
	}
}

func TestParseKeySet_RejectsConflicts(t *testing.T) {
	priv := fixedKey(0x07)
	k := NewPublicKey(priv.Public().(ed25519.PublicKey), "active", "node")
	good := []byte(`{"keys":[{"kid":"` + k.KID + `","kty":"OKP","crv":"Ed25519","alg":"EdDSA","use":"sig","x":"` + k.X + `","status":"retired","node_id":"node"}]}`)
	if _, err := ParseKeySet(good); err != nil {
		t.Fatalf("valid key set rejected: %v", err)
	}
	conflict := []byte(`{"keys":[` +
		`{"kid":"` + k.KID + `","kty":"OKP","crv":"Ed25519","alg":"EdDSA","use":"sig","x":"` + k.X + `","status":"active"},` +
		`{"kid":"` + k.KID + `","kty":"OKP","crv":"Ed25519","alg":"EdDSA","use":"sig","x":"` + k.X + `","status":"revoked"}]}`)
	if _, err := ParseKeySet(conflict); err == nil {
		t.Fatal("conflicting entries for one kid must be rejected")
	}
	// Merge: revoked wins over a stale active copy.
	merged := MergeKeySets(
		KeySet{Keys: []PublicKey{NewPublicKey(priv.Public().(ed25519.PublicKey), "active", "node")}},
		KeySet{Keys: []PublicKey{NewPublicKey(priv.Public().(ed25519.PublicKey), "revoked", "node")}},
	)
	if got, _ := merged.Find(k.KID); got.Status != "revoked" {
		t.Fatalf("merge kept status %q, want revoked", got.Status)
	}
}

func TestPrivateKey_RoundTripAndNoOverwrite(t *testing.T) {
	priv := fixedKey(0x08)
	dir := t.TempDir()
	path := filepath.Join(dir, "node.key")
	if err := WritePrivateKeyFile(path, priv); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %o, want 600", info.Mode().Perm())
	}
	if err := WritePrivateKeyFile(path, fixedKey(0x09)); err == nil {
		t.Fatal("overwriting an existing node key must be refused")
	}
	data, _ := os.ReadFile(path)
	loaded, err := ParsePrivateKey(data)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Equal(priv) {
		t.Fatal("round-tripped key differs")
	}
	// Base64 seed form (secret-manager injection).
	seed := base64.StdEncoding.EncodeToString(priv.Seed())
	loaded2, err := ParsePrivateKey([]byte(seed))
	if err != nil || !loaded2.Equal(priv) {
		t.Fatalf("seed form does not round-trip: %v", err)
	}
	// Garbage is rejected without echoing the input.
	secretish := "not-a-key-but-sensitive-looking"
	if _, err := ParsePrivateKey([]byte(secretish)); err == nil ||
		strings.Contains(err.Error(), secretish) {
		t.Fatalf("parse error must reject and not echo input, got %v", err)
	}
}

func TestLoadPrivateKeyFromEnv(t *testing.T) {
	priv := fixedKey(0x0c)
	dir := t.TempDir()
	path := filepath.Join(dir, "node.key")
	if err := WritePrivateKeyFile(path, priv); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SIGAP_NODE_KEY_FILE", path)
	t.Setenv("SIGAP_NODE_PRIVATE_KEY", "")
	loaded, err := LoadPrivateKeyFromEnv()
	if err != nil || !loaded.Equal(priv) {
		t.Fatalf("file env load failed: %v", err)
	}
	// Both set = fail closed.
	t.Setenv("SIGAP_NODE_PRIVATE_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))
	if _, err := LoadPrivateKeyFromEnv(); err == nil {
		t.Fatal("both key sources set must be an error")
	}
	// Neither set = error naming the variable to set.
	t.Setenv("SIGAP_NODE_KEY_FILE", "")
	t.Setenv("SIGAP_NODE_PRIVATE_KEY", "")
	if _, err := LoadPrivateKeyFromEnv(); err == nil {
		t.Fatal("no key configured must be an error")
	}
}
