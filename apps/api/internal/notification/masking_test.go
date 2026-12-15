package notification

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

func TestMaskPhone_KnownFormats(t *testing.T) {
	cases := []struct {
		in   string
		want string // exact equality
	}{
		{"+6281234567890", "+62••••7890"},
		{"081234567890", "+62••••7890"},
		{"+62-812-3456-7890", "+62••••7890"},
		{"6281234567890", "••••••••7890"}, // no + or leading 0; falls back to generic mask
	}
	for _, tc := range cases {
		got := MaskPhone(tc.in)
		if got != tc.want {
			t.Errorf("MaskPhone(%q) = %q, want %q", tc.in, got, tc.want)
		}
		// Privacy invariant: the bulk of the digits must NOT appear
		// in the masked output. We check that the original digit
		// substring is not present anywhere in the masked form.
		digits := onlyDigits(tc.in)
		if len(digits) > 4 {
			bulk := digits[:len(digits)-4]
			if strings.Contains(got, bulk) {
				t.Errorf("MaskPhone(%q) leaked bulk digits in %q", tc.in, got)
			}
		}
	}
}

func TestMaskPhone_EmptyOrJunk(t *testing.T) {
	for _, in := range []string{"", " ", "abc", "----"} {
		got := MaskPhone(in)
		if strings.Contains(got, onlyDigits(in)) && onlyDigits(in) != "" {
			t.Errorf("MaskPhone(%q) leaked digits in %q", in, got)
		}
	}
}

func TestMaskEmail_KnownFormats(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"budi@example.com", "b•••@example.com"},
		{"alicia.wijaya@puskesmas-sukajaya.go.id", "a•••@puskesmas-sukajaya.go.id"},
	}
	for _, tc := range cases {
		got := MaskEmail(tc.in)
		if got != tc.want {
			t.Errorf("MaskEmail(%q) = %q, want %q", tc.in, got, tc.want)
		}
		// Privacy invariant: the local part after the first character
		// must NOT appear in the masked output.
		at := strings.LastIndex(tc.in, "@")
		if at > 1 {
			localRest := tc.in[1:at]
			if strings.Contains(got, localRest) {
				t.Errorf("MaskEmail(%q) leaked local part in %q", tc.in, got)
			}
		}
	}
}

func TestMaskEmail_Malformed(t *testing.T) {
	for _, in := range []string{"", "@example.com", "no-at-sign", "alice@", "  "} {
		got := MaskEmail(in)
		if strings.Contains(got, "@") && got == in {
			t.Errorf("MaskEmail(%q) returned input unchanged: %q", in, got)
		}
	}
}

func testRing(t *testing.T) *fieldcrypto.Keyring {
	t.Helper()
	master, err := fieldcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	ring, err := fieldcrypto.NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestHashContact_Deterministic(t *testing.T) {
	ring := testRing(t)
	a, kidA := KeyedHashContact(ring, "+6281234567890")
	b, kidB := KeyedHashContact(ring, "+6281234567890")
	if kidA != ring.ActiveKID() || kidB != kidA {
		t.Errorf("kid = %q/%q, want active kid %q", kidA, kidB, ring.ActiveKID())
	}
	// The keyed hash must NOT equal the legacy plain SHA-256: equality
	// would mean the dictionary-attackable form is still being stored.
	if hex.EncodeToString(a) == hex.EncodeToString(legacyHashContact("+6281234567890")) {
		t.Errorf("keyed hash equals legacy plain SHA-256")
	}
	// A different key produces a different hash for the same contact.
	other, _ := KeyedHashContact(testRing(t), "+6281234567890")
	if hex.EncodeToString(a) == hex.EncodeToString(other) {
		t.Errorf("hash does not depend on the key")
	}
	if hex.EncodeToString(a) != hex.EncodeToString(b) {
		t.Errorf("HashContact is not deterministic: %x vs %x", a, b)
	}
	if len(a) != sha256.Size {
		t.Errorf("HashContact returned %d bytes, want %d", len(a), sha256.Size)
	}
}

func TestHashContact_NormalisesEquivalents(t *testing.T) {
	// All of these should hash to the same value because they refer
	// to the same Indonesian phone number.
	raw := []string{
		"+6281234567890",
		"081234567890",
		"+62-812-3456-7890",
		"  +62 812 3456 7890  ",
	}
	ring := testRing(t)
	firstHash, _ := KeyedHashContact(ring, raw[0])
	first := hex.EncodeToString(firstHash)
	for _, r := range raw[1:] {
		h, _ := KeyedHashContact(ring, r)
		got := hex.EncodeToString(h)
		if got != first {
			t.Errorf("HashContact(%q) = %s, want %s (canonical)", r, got, first)
		}
	}
}

func TestHashContact_EmailIsLowercased(t *testing.T) {
	ring := testRing(t)
	ha, _ := KeyedHashContact(ring, "Alice@example.com")
	hb, _ := KeyedHashContact(ring, "alice@example.com")
	a := hex.EncodeToString(ha)
	b := hex.EncodeToString(hb)
	if a != b {
		t.Errorf("HashContact does not normalise email case: %s vs %s", a, b)
	}
}

func TestHashContact_DistinctInputsDiffer(t *testing.T) {
	ring := testRing(t)
	a, _ := KeyedHashContact(ring, "+6281234567890")
	b, _ := KeyedHashContact(ring, "+6281234567891")
	if hex.EncodeToString(a) == hex.EncodeToString(b) {
		t.Errorf("HashContact collision for distinct inputs")
	}
}
