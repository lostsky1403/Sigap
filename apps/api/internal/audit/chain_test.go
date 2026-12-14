package audit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// chainFixture builds a small honest v2 chain (genesis + n events) exactly
// the way the writer and migration 0022 produce it, so verifier tests can
// then break it in specific ways.
func chainFixture(t *testing.T, legacy []Row, events int) []Row {
	t.Helper()
	at := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	legacyHead := legacyHeadHash(legacy)
	status := "none"
	if len(legacy) > 0 {
		status = "unverified_pre_v2"
	}
	meta := map[string]any{
		"chain_version":              2,
		"genesis_reason":             "migration_0022",
		"legacy_fork_points":         0,
		"legacy_head_hash":           nil,
		"legacy_previous_hash_nulls": 0,
		"legacy_rows":                len(legacy),
		"legacy_status":              status,
	}
	if legacyHead != nil {
		meta["legacy_head_hash"] = *legacyHead
	}
	genesis := Row{
		ID:           "00000000-0000-4000-8000-000000000001",
		Seq:          1,
		HashVersion:  2,
		OccurredAt:   at,
		CreatedAt:    at,
		ActorType:    "system",
		Action:       GenesisAction,
		ResourceType: "audit",
		Metadata:     meta,
		PreviousHash: legacyHead,
	}
	genesis.EventHash = HashRowV2(genesis)
	rows := append([]Row{}, legacy...)
	rows = append(rows, genesis)
	prev := *genesis.EventHash
	for i := 0; i < events; i++ {
		seq := int64(i + 2)
		prevCopy := prev
		fac := "11111111-1111-4111-8111-111111111111"
		facLabel := "Puskesmas Contoh"
		req := "req-abc"
		ip := strings.Repeat("a", 64)
		ua := strings.Repeat("b", 64)
		r := Row{
			ID:            "00000000-0000-4000-8000-00000000000" + string(rune('2'+i)),
			Seq:           seq,
			HashVersion:   2,
			OccurredAt:    at.Add(time.Duration(i+1) * time.Second),
			CreatedAt:     at.Add(time.Duration(i+1) * time.Second),
			ActorType:     "user",
			ActorLabel:    strPtr("petugas@example.com"),
			Action:        "facility.updated",
			ResourceType:  "facility",
			ResourceID:    &fac,
			FacilityID:    &fac,
			FacilityLabel: &facLabel,
			RequestID:     &req,
			IPHash:        &ip,
			UserAgentHash: &ua,
			Metadata:      map[string]any{"status": "ok", "count": 3},
			PreviousHash:  &prevCopy,
		}
		r.EventHash = HashRowV2(r)
		rows = append(rows, r)
		prev = *r.EventHash
	}
	return rows
}

func strPtr(s string) *string { return &s }

func legacyFixture() []Row {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	h1 := strings.Repeat("1", 64)
	h2 := strings.Repeat("2", 64)
	return []Row{
		{ID: "00000000-0000-4000-8000-0000000000a1", HashVersion: 1, OccurredAt: at, CreatedAt: at,
			ActorType: "user", Action: "facility.list", ResourceType: "facility",
			Metadata: map[string]any{}, EventHash: &h1},
		{ID: "00000000-0000-4000-8000-0000000000a2", HashVersion: 1, OccurredAt: at.Add(time.Hour), CreatedAt: at.Add(time.Hour),
			ActorType: "user", Action: "facility.list", ResourceType: "facility",
			Metadata: map[string]any{}, PreviousHash: &h1, EventHash: &h2},
	}
}

// TestHashRowV2_Vector pins the canonical form byte-for-byte: a third party
// reimplementing docs/operations/audit-chain.md must land on this digest.
func TestHashRowV2_Vector(t *testing.T) {
	rows := chainFixture(t, nil, 1)
	ev := rows[1]
	payload, err := CanonicalPayloadV2(ev)
	if err != nil {
		t.Fatalf("canonical payload: %v", err)
	}
	want := `{"v":2,"seq":2,"id":"00000000-0000-4000-8000-000000000002","occurred_at":"2026-12-14T08:00:01.000Z","created_at":"2026-12-14T08:00:01.000Z","actor_type":"user","actor_user_id":null,"actor_label":"petugas@example.com","action":"facility.updated","resource_type":"facility","resource_id":"11111111-1111-4111-8111-111111111111","facility_id":"11111111-1111-4111-8111-111111111111","facility_label":"Puskesmas Contoh","request_id":"req-abc","ip_hash":"` +
		strings.Repeat("a", 64) + `","user_agent_hash":"` + strings.Repeat("b", 64) +
		`","metadata":{"count":3,"status":"ok"},"previous_hash":"` + *rows[0].EventHash + `"}`
	if string(payload) != want {
		t.Fatalf("canonical payload mismatch:\n got %s\nwant %s", payload, want)
	}
	if ev.EventHash == nil || len(*ev.EventHash) != 64 {
		t.Fatalf("event hash missing/short: %v", ev.EventHash)
	}
}

// TestHashRowV2_CoversEveryColumn: flipping any single stored column —
// including the ones v1 left outside the hash (facility_id, request_id,
// ip/ua hash, id) — must change the digest.
func TestHashRowV2_CoversEveryColumn(t *testing.T) {
	base := chainFixture(t, nil, 1)[1]
	baseHash := *HashRowV2(base)
	mutations := map[string]func(*Row){
		"id":              func(r *Row) { r.ID = "00000000-0000-4000-8000-000000000099" },
		"seq":             func(r *Row) { r.Seq = 99 },
		"occurred_at":     func(r *Row) { r.OccurredAt = r.OccurredAt.Add(time.Second) },
		"created_at":      func(r *Row) { r.CreatedAt = r.CreatedAt.Add(time.Second) },
		"actor_type":      func(r *Row) { r.ActorType = "system" },
		"actor_user_id":   func(r *Row) { r.ActorUserID = strPtr("22222222-2222-4222-8222-222222222222") },
		"actor_label":     func(r *Row) { r.ActorLabel = strPtr("lain@example.com") },
		"action":          func(r *Row) { r.Action = "facility.deleted" },
		"resource_type":   func(r *Row) { r.ResourceType = "queue" },
		"resource_id":     func(r *Row) { r.ResourceID = strPtr("x") },
		"facility_id":     func(r *Row) { r.FacilityID = strPtr("33333333-3333-4333-8333-333333333333") },
		"facility_label":  func(r *Row) { r.FacilityLabel = strPtr("Puskesmas Lain") },
		"request_id":      func(r *Row) { r.RequestID = strPtr("req-lain") },
		"ip_hash":         func(r *Row) { r.IPHash = strPtr(strings.Repeat("c", 64)) },
		"user_agent_hash": func(r *Row) { r.UserAgentHash = strPtr(strings.Repeat("d", 64)) },
		"metadata":        func(r *Row) { r.Metadata = map[string]any{"status": "error"} },
		"previous_hash":   func(r *Row) { r.PreviousHash = strPtr(strings.Repeat("e", 64)) },
	}
	for name, mutate := range mutations {
		r := base
		mutate(&r)
		if got := *HashRowV2(r); got == baseHash {
			t.Errorf("column %s is outside the v2 hash", name)
		}
	}
}

// TestCanonicalMetadata_NumberNormalization: JSONB round-trips can change a
// number's spelling (2.0 stored, 2 read back). The canonical form must not.
func TestCanonicalMetadata_NumberNormalization(t *testing.T) {
	a := Row{Metadata: map[string]any{"n": json.Number("2.0"), "m": json.Number("1.50"), "k": json.Number("1e3")}}
	b := Row{Metadata: map[string]any{"n": 2, "m": 1.5, "k": 1000}}
	pa, err := CanonicalPayloadV2(a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := CanonicalPayloadV2(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(pa) != string(pb) {
		t.Fatalf("number spelling changed canonical form:\n%s\n%s", pa, pb)
	}
}

func TestVerifyRows_HonestChainWithLegacy(t *testing.T) {
	rep := VerifyRows(chainFixture(t, legacyFixture(), 3))
	if !rep.OK {
		t.Fatalf("honest chain rejected: %+v", rep)
	}
	if rep.LegacyRows != 2 || rep.LegacyStatus != "unverified_pre_v2" {
		t.Fatalf("legacy segment misreported: %+v", rep)
	}
	if rep.V2Rows != 4 || rep.HeadSeq != 4 {
		t.Fatalf("v2 segment misreported: %+v", rep)
	}
}

func TestVerifyRows_HonestFreshChain(t *testing.T) {
	rep := VerifyRows(chainFixture(t, nil, 2))
	if !rep.OK || rep.LegacyRows != 0 || rep.HeadSeq != 3 {
		t.Fatalf("fresh chain rejected: %+v", rep)
	}
}

// A modified row: one column flipped after the fact.
func TestVerifyRows_CatchesModifiedRow(t *testing.T) {
	rows := chainFixture(t, nil, 3)
	rows[2].FacilityID = strPtr("33333333-3333-4333-8333-333333333333")
	rep := VerifyRows(rows)
	if rep.OK || rep.BrokenSeq == nil || *rep.BrokenSeq != 3 {
		t.Fatalf("modified row not caught at seq 3: %+v", rep)
	}
}

// A deleted row: seq gap and broken link.
func TestVerifyRows_CatchesDeletedRow(t *testing.T) {
	rows := chainFixture(t, nil, 3)
	rows = append(rows[:2], rows[3:]...) // drop seq 3
	rep := VerifyRows(rows)
	if rep.OK || rep.BrokenSeq == nil || *rep.BrokenSeq != 4 {
		t.Fatalf("deleted row not caught at seq 4: %+v", rep)
	}
}

// An inserted row: forged event spliced into the middle with a self-valid
// hash but a link that does not match its successor.
func TestVerifyRows_CatchesInsertedRow(t *testing.T) {
	rows := chainFixture(t, nil, 3)
	forged := rows[2]
	forged.ID = "00000000-0000-4000-8000-0000000000ff"
	forged.Seq = 3
	forged.Action = "facility.deleted"
	forged.EventHash = HashRowV2(forged) // attacker recomputes the row hash
	rows[2] = forged
	rep := VerifyRows(rows)
	if rep.OK || rep.BrokenSeq == nil || *rep.BrokenSeq != 4 {
		t.Fatalf("inserted row not caught at seq 4 (successor link): %+v", rep)
	}
}

// A fork: two rows claim the same parent.
func TestVerifyRows_CatchesFork(t *testing.T) {
	rows := chainFixture(t, nil, 3)
	// seq 4 re-pointed at seq 2's hash (fork off seq 2), hash recomputed.
	rows[3].PreviousHash = rows[1].EventHash
	rows[3].EventHash = HashRowV2(rows[3])
	rep := VerifyRows(rows)
	if rep.OK || rep.BrokenSeq == nil || *rep.BrokenSeq != 4 {
		t.Fatalf("fork not caught at seq 4: %+v", rep)
	}
}

// Legacy tampering after genesis: a v1 row deleted or added changes the
// count the genesis row committed to.
func TestVerifyRows_CatchesLegacyCountChange(t *testing.T) {
	rows := chainFixture(t, legacyFixture(), 1)
	rep := VerifyRows(rows[1:]) // one legacy row removed
	if rep.OK {
		t.Fatalf("legacy row removal not caught: %+v", rep)
	}
	extra := append(append([]Row{}, rows...), legacyFixture()[0])
	extra[len(extra)-1].ID = "00000000-0000-4000-8000-0000000000a9"
	if rep := VerifyRows(extra); rep.OK {
		t.Fatalf("legacy row insertion not caught: %+v", rep)
	}
}

func TestVerifyRows_MissingGenesis(t *testing.T) {
	rows := chainFixture(t, nil, 2)[1:] // drop genesis
	if rep := VerifyRows(rows); rep.OK {
		t.Fatalf("chain without genesis accepted: %+v", rep)
	}
	if rep := VerifyRows(nil); rep.OK {
		t.Fatalf("empty chain accepted: %+v", rep)
	}
}
