package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sigap/sigap/apps/api/internal/seal"
)

// TestKeygen_NeverPrintsPrivateKey: stdout carries the public document
// only; neither the PEM body nor the seed may appear in any output.
func TestKeygen_NeverPrintsPrivateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.key")
	var out, errOut bytes.Buffer
	if code := run([]string{"keygen", "-out", path, "-node-id", "node-test"}, &out, &errOut); code != 0 {
		t.Fatalf("keygen exit %d: %s", code, errOut.String())
	}
	privBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := seal.ParsePrivateKey(privBytes)
	if err != nil {
		t.Fatal(err)
	}
	seedB64 := base64.StdEncoding.EncodeToString(priv.Seed())
	for _, leak := range []string{"PRIVATE KEY", seedB64, string(privBytes)} {
		if strings.Contains(out.String(), leak) || strings.Contains(errOut.String(), leak) {
			t.Fatalf("keygen output leaks private material (%q...)", leak[:12])
		}
	}
	var ks seal.KeySet
	if err := json.Unmarshal(out.Bytes(), &ks); err != nil {
		t.Fatalf("keygen stdout is not a key document: %v", err)
	}
	if len(ks.Keys) != 1 || ks.Keys[0].KID != seal.KeyID(priv.Public().(ed25519.PublicKey)) {
		t.Fatalf("keygen public document mismatch: %+v", ks)
	}
	// Second keygen over the same path refuses.
	var out2, err2 bytes.Buffer
	if code := run([]string{"keygen", "-out", path}, &out2, &err2); code == 0 {
		t.Fatal("keygen must refuse to overwrite an existing key")
	}
}

// TestVerify_OfflineRejectsForged: a checkpoint signed by a key that is
// not in the published set, and a tampered checkpoint, both exit 1.
func TestVerify_OfflineRejectsForged(t *testing.T) {
	dir := t.TempDir()
	realPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x31}, ed25519.SeedSize))
	forgedPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x32}, ed25519.SeedSize))
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	good := seal.SignCheckpoint(realPriv, "node", 5, strings.Repeat("a", 64), 0, "none", nil, now)
	forged := seal.SignCheckpoint(forgedPriv, "node", 5, strings.Repeat("a", 64), 0, "none", nil, now)
	tampered := good
	tampered.HeadHash = strings.Repeat("b", 64)

	keysDoc, _ := json.Marshal(seal.KeySet{Keys: []seal.PublicKey{
		seal.NewPublicKey(realPriv.Public().(ed25519.PublicKey), "active", "node")}})
	keysPath := filepath.Join(dir, "keys.json")
	if err := os.WriteFile(keysPath, keysDoc, 0o644); err != nil {
		t.Fatal(err)
	}
	writeCP := func(name string, cp seal.Checkpoint) string {
		raw, _ := json.Marshal(cp)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"good", writeCP("good.jsonl", good), 0},
		{"forged signer", writeCP("forged.jsonl", forged), 1},
		{"tampered head", writeCP("tampered.jsonl", tampered), 1},
	} {
		var out, errOut bytes.Buffer
		code := run([]string{"verify", "-checkpoints", tc.path, "-keys", keysPath}, &out, &errOut)
		if code != tc.want {
			t.Fatalf("%s: exit %d, want %d (%s %s)", tc.name, code, tc.want, out.String(), errOut.String())
		}
	}
}
