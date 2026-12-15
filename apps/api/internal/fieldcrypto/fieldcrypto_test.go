package fieldcrypto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// vectorMaster derives the published test-vector key. It is derived
// from a public label on purpose so the vector is reproducible by any
// reimplementation; it must never be used as a real key (anyone can
// recompute it). Real keys come from keygen and never enter this repo.
func vectorMaster() []byte {
	sum := sha256.Sum256([]byte("sigap fieldcrypto test vector v1 - public, never a real key"))
	return sum[:]
}

func TestEnvelope_Vector(t *testing.T) {
	ring, err := NewKeyring(vectorMaster())
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	env, err := ring.active.encrypt("patients", "phone", "+6281234567890", nonce)
	if err != nil {
		t.Fatal(err)
	}
	const wantKID = "aa14986d1edb100fdb76eaa54b9ff349"
	const wantEnvelope = "sigap-fc1.aa14986d1edb100fdb76eaa54b9ff349.AAECAwQFBgcICQoLcipvLIih-I9bhtshFQ4w7YxHPj8NeLm4C4DY-al9"
	const wantBlind = "v1:aa14986d1edb100fdb76eaa54b9ff349:159f91158fc7dc491418f4f459f79eb3204e99d7565ff82cf2f1ee7538055172"
	const wantCheckinBlind = "v1:aa14986d1edb100fdb76eaa54b9ff349:173d942993a2f4b3594ba1e2abdc1ef2a4b28a136437223787d60cc2474f31a9"
	if ring.ActiveKID() != wantKID {
		t.Fatalf("kid = %s, want %s", ring.ActiveKID(), wantKID)
	}
	if env != wantEnvelope {
		t.Fatalf("envelope = %s, want %s", env, wantEnvelope)
	}
	if got := ring.Blind(DomainPhone, "+6281234567890"); got != wantBlind {
		t.Fatalf("blind = %s, want %s", got, wantBlind)
	}
	if got := ring.Blind(DomainCheckin, FoldCheckinCode("ab12cd")); got != wantCheckinBlind {
		t.Fatalf("checkin blind = %s, want %s", got, wantCheckinBlind)
	}
	plain, err := ring.Decrypt("patients", "phone", env)
	if err != nil || plain != "+6281234567890" {
		t.Fatalf("vector decrypt = %q, %v", plain, err)
	}
	// Slice 2: notification contact hash over the normalised local
	// digits (notification.normaliseForHash form), notify subkey.
	const wantContactHash = "38d2837a3404723399176f7ece1c6189458fb379eb06e69c0ed20cec71562a1c"
	hash, kid := ring.ContactHash("81234567890")
	if kid != wantKID {
		t.Fatalf("contact hash kid = %s, want %s", kid, wantKID)
	}
	if got := hex.EncodeToString(hash); got != wantContactHash {
		t.Fatalf("contact hash = %s, want %s", got, wantContactHash)
	}
}

func TestEncryptDecrypt_RoundTripAndRandomNonce(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ring.Encrypt("appointments", "notes", "kontrol ulang 2 minggu")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ring.Encrypt("appointments", "notes", "kontrol ulang 2 minggu")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("same plaintext sealed twice produced identical envelopes (nonce reuse?)")
	}
	for _, env := range []string{a, b} {
		plain, err := ring.Decrypt("appointments", "notes", env)
		if err != nil || plain != "kontrol ulang 2 minggu" {
			t.Fatalf("decrypt = %q, %v", plain, err)
		}
	}
	if strings.Contains(a, "kontrol") {
		t.Fatal("envelope leaks plaintext")
	}
}

func TestDecrypt_FailClosed(t *testing.T) {
	masterA, _ := GenerateMasterKey()
	masterB, _ := GenerateMasterKey()
	ringA, _ := NewKeyring(masterA)
	ringB, _ := NewKeyring(masterB)
	env, err := ringA.Encrypt("patients", "full_name", "Siti Rahayu")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func() (string, error){
		"wrong key ring":   func() (string, error) { return ringB.Decrypt("patients", "full_name", env) },
		"wrong column":     func() (string, error) { return ringA.Decrypt("patients", "phone", env) },
		"wrong table":      func() (string, error) { return ringA.Decrypt("appointments", "full_name", env) },
		"plaintext input":  func() (string, error) { return ringA.Decrypt("patients", "full_name", "Siti Rahayu") },
		"empty input":      func() (string, error) { return ringA.Decrypt("patients", "full_name", "") },
		"truncated":        func() (string, error) { return ringA.Decrypt("patients", "full_name", env[:len(env)-4]) },
		"tampered payload": func() (string, error) { return ringA.Decrypt("patients", "full_name", env[:len(env)-2]+"AA") },
	}
	for name, fn := range cases {
		if plain, err := fn(); err == nil {
			t.Errorf("%s: decrypt succeeded with %q, want fail-closed error", name, plain)
		}
	}
}

func TestRotation_OldReadableNewUsesActiveKid(t *testing.T) {
	masterA, _ := GenerateMasterKey()
	masterB, _ := GenerateMasterKey()
	ringA, _ := NewKeyring(masterA)
	oldEnv, err := ringA.Encrypt("patients", "phone", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	oldBlind := ringA.Blind(DomainPhone, "+6281234567890")

	// Rotate: B active, A retired decrypt-only.
	ringB, err := NewKeyring(masterB, masterA)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := ringB.Decrypt("patients", "phone", oldEnv)
	if err != nil || plain != "+6281234567890" {
		t.Fatalf("old value after rotation = %q, %v", plain, err)
	}
	newEnv, err := ringB.Encrypt("patients", "phone", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(newEnv, EnvelopePrefix+"."+ringB.ActiveKID()+".") {
		t.Fatalf("new envelope does not carry active kid B: %s", newEnv)
	}
	if ringB.ActiveKID() == ringA.ActiveKID() {
		t.Fatal("rotation did not change active kid")
	}
	// Blind lookup finds the pre-rotation row via candidates, and the
	// active blind differs from the retired one (reindex rewrites it).
	cands := ringB.BlindCandidates(DomainPhone, "+6281234567890")
	found := false
	for _, c := range cands {
		if c == oldBlind {
			found = true
		}
	}
	if !found {
		t.Fatalf("blind candidates %v do not include pre-rotation index %s", cands, oldBlind)
	}
	if ringB.Blind(DomainPhone, "+6281234567890") == oldBlind {
		t.Fatal("active blind equals retired blind; rotation must change the index space")
	}
	// Retired-only ring (A dropped) must fail closed on old data.
	ringOnlyB, _ := NewKeyring(masterB)
	if _, err := ringOnlyB.Decrypt("patients", "phone", oldEnv); err == nil {
		t.Fatal("decrypt with retired key removed succeeded; want fail-closed")
	}
}

func TestBlind_DomainSeparationAndFold(t *testing.T) {
	master, _ := GenerateMasterKey()
	ring, _ := NewKeyring(master)
	if ring.Blind(DomainPhone, "AB12CD") == ring.Blind(DomainCheckin, "AB12CD") {
		t.Fatal("blind index does not separate domains")
	}
	if FoldCheckinCode("ab12cd") != "ABI2CD" {
		t.Fatalf("fold = %s", FoldCheckinCode("ab12cd"))
	}
	if FoldCheckinCode("ABIOCD") != FoldCheckinCode("ab10cd") {
		t.Fatal("confusable spellings must share a folded form")
	}
}

func TestKeyFile_RoundTripRefuseOverwriteAndPerms(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "field.key")
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteKeyFile(path, master); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %04o, want 0600", info.Mode().Perm())
	}
	if err := WriteKeyFile(path, master); err == nil {
		t.Fatal("WriteKeyFile overwrote an existing key file")
	}
	loaded, err := LoadKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded, master) {
		t.Fatal("loaded key differs from written key")
	}
	// Loose permissions are refused.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(path); err == nil {
		t.Fatal("LoadKeyFile accepted a group/world-readable key file")
	}
	// Wrong content is refused without echoing it.
	bad := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(bad, []byte("not a key at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(bad); err == nil || strings.Contains(err.Error(), "not a key") {
		t.Fatalf("bad key file error = %v", err)
	}
}

func TestLoadFromEnv_FailClosed(t *testing.T) {
	t.Setenv(EnvKeyFile, "")
	t.Setenv(EnvRetiredKeyFiles, "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("LoadFromEnv with no key configured succeeded")
	}
	dir := t.TempDir()
	activePath := filepath.Join(dir, "active.key")
	retiredPath := filepath.Join(dir, "retired.key")
	masterA, _ := GenerateMasterKey()
	masterB, _ := GenerateMasterKey()
	if err := WriteKeyFile(activePath, masterB); err != nil {
		t.Fatal(err)
	}
	if err := WriteKeyFile(retiredPath, masterA); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvKeyFile, activePath)
	t.Setenv(EnvRetiredKeyFiles, retiredPath)
	ring, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(ring.KIDs()) != 2 {
		t.Fatalf("ring kids = %v", ring.KIDs())
	}
	// Same key as active and retired is a configuration error.
	t.Setenv(EnvRetiredKeyFiles, activePath)
	if _, err := FromEnv(); err == nil {
		t.Fatal("duplicate key in ring accepted")
	}
}
