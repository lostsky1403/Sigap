package consent

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

// The v1 hash is pinned: if the canonical wording is ever edited in
// place, this test fails and forces a new version instead — that is
// the whole point of recording the hash on the ledger row.
func TestTextHashV1Pinned(t *testing.T) {
	text, ok := Text("v1")
	if !ok {
		t.Fatal("v1 text missing")
	}
	sum := sha256.Sum256([]byte(text))
	want := hex.EncodeToString(sum[:])
	got, ok := TextHash("v1")
	if !ok || got != want {
		t.Fatalf("TextHash(v1) = %q,%v want %q,true", got, ok, want)
	}
	if len(got) != 64 {
		t.Fatalf("hash length %d, want 64 hex chars", len(got))
	}
	// Pinned value: recomputed from the frozen v1 wording above.
	const pinned = "3b177c94c40c0ad10e89f81b795e726f4afc4fb9825e9f58c52d0b63f26bf1e8"
	if got != pinned {
		t.Fatalf("v1 hash drifted: got %s want pinned %s — publish a new version instead of editing v1", got, pinned)
	}
}

func TestTextHashUnknownVersionRefused(t *testing.T) {
	if _, ok := TextHash("v99"); ok {
		t.Fatal("unknown version must not produce a hash")
	}
	if _, ok := Text(""); ok {
		t.Fatal("empty version must not produce a text")
	}
}

func TestAppointmentExpiryThirtyDaysAfterVisit(t *testing.T) {
	appt := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	want := time.Date(2027, 1, 19, 9, 0, 0, 0, time.UTC)
	if got := AppointmentExpiry(appt); !got.Equal(want) {
		t.Fatalf("expiry = %v, want %v", got, want)
	}
}
