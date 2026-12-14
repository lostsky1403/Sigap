package audit

// Audit chain v2 (Fase 1, migration 0022).
//
// v1 was a hash chain in name only: SHA-256 over a subset of the columns
// (facility_id, request_id, ip/user-agent hashes and the row id sat outside
// the digest), previous_hash read without any lock so concurrent writers
// could fork the chain, ON DELETE SET NULL foreign keys that mutated old
// rows when a user or facility was deleted, and no verifier anywhere.
//
// v2 fixes the mechanics, honestly bounded:
//
//   - One chain per instance. Writers serialise on a transaction-scoped
//     advisory lock and allocate a gapless, monotonic seq under that lock
//     (MAX(seq)+1, not a PostgreSQL sequence: a sequence burns values on
//     rollback, and a gap must mean "a row is missing", never "a
//     transaction aborted").
//   - event_hash covers EVERY stored column of the row (see
//     CanonicalPayloadV2 and docs/operations/audit-chain.md for the exact
//     byte-level format; TestHashRowV2_Vector pins it).
//   - Rows written before 0022 keep hash_version=1 and seq NULL. They are
//     NOT rewritten. The migration appends one genesis row (seq 1,
//     action audit.chain.genesis) whose metadata states how many legacy
//     rows existed, what the legacy head hash was, and that the legacy
//     segment is unverified. History before genesis must be described
//     that way in the UI and to auditors.
//   - audit_events is append-only in the database (trigger rejects
//     UPDATE/DELETE/TRUNCATE; the mutating FKs are dropped and replaced
//     by actor/facility label snapshots taken at write time).
//   - VerifyRows / VerifyChain replay the chain and report the first
//     broken seq. cmd/audit-verify exposes the same check against a live
//     database or an offline JSONL export.
//
// What v2 does NOT do: the hash is still unkeyed. Anyone with write access
// to the whole database can recompute a self-consistent chain from genesis.
// v2 makes tampering evident against any copy of the head hash taken
// earlier (and against partial edits); keyed sealing and external
// anchoring are Fase 2 of the decentralisation design, deliberately not
// claimed here.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// GenesisAction is the action of the seq-1 row migration 0022 appends to
// start the v2 chain. It is written by SQL, never by the Go writer.
const GenesisAction = "audit.chain.genesis"

// chainLockKey serialises audit writers. Arbitrary but fixed; every writer
// (and only writers) takes pg_advisory_xact_lock(chainLockKey).
const chainLockKey int64 = 0x5349474150 // "SIGAP"

// Row is one audit_events row with every stored column, as the verifier
// sees it. Seq is 0 for legacy (hash_version=1) rows, which predate seq.
type Row struct {
	ID            string
	Seq           int64
	HashVersion   int
	OccurredAt    time.Time
	CreatedAt     time.Time
	ActorUserID   *string
	ActorType     string
	ActorLabel    *string
	Action        string
	ResourceType  string
	ResourceID    *string
	FacilityID    *string
	FacilityLabel *string
	RequestID     *string
	IPHash        *string
	UserAgentHash *string
	Metadata      map[string]any
	PreviousHash  *string
	EventHash     *string
}

// canonicalTime renders a stored timestamp in the one format the v2 hash
// binds: UTC, millisecond precision, e.g. 2026-12-14T08:00:01.000Z.
// Writers truncate to milliseconds before hashing and storing, so the
// TIMESTAMPTZ value round-trips to exactly this string.
func canonicalTime(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

// CanonicalPayloadV2 returns the exact bytes event_hash digests for a v2
// row: a JSON object with keys in the fixed order below, nulls explicit,
// metadata canonicalised by writeCanonicalJSON. event_hash itself is the
// only column not covered (it is the digest). The format is specified for
// third-party reimplementation in docs/operations/audit-chain.md.
func CanonicalPayloadV2(r Row) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"v":2,"seq":`)
	b.WriteString(strconv.FormatInt(r.Seq, 10))
	writeField := func(name string, v any) error {
		b.WriteString(`,"`)
		b.WriteString(name)
		b.WriteString(`":`)
		return writeCanonicalJSON(&b, v)
	}
	fields := []struct {
		name string
		v    any
	}{
		{"id", r.ID},
		{"occurred_at", canonicalTime(r.OccurredAt)},
		{"created_at", canonicalTime(r.CreatedAt)},
		{"actor_type", r.ActorType},
		{"actor_user_id", strOrNil(r.ActorUserID)},
		{"actor_label", strOrNil(r.ActorLabel)},
		{"action", r.Action},
		{"resource_type", r.ResourceType},
		{"resource_id", strOrNil(r.ResourceID)},
		{"facility_id", strOrNil(r.FacilityID)},
		{"facility_label", strOrNil(r.FacilityLabel)},
		{"request_id", strOrNil(r.RequestID)},
		{"ip_hash", strOrNil(r.IPHash)},
		{"user_agent_hash", strOrNil(r.UserAgentHash)},
		{"metadata", metadataOrEmpty(r.Metadata)},
		{"previous_hash", strOrNil(r.PreviousHash)},
	}
	for _, f := range fields {
		if err := writeField(f.name, f.v); err != nil {
			return nil, fmt.Errorf("canonical payload field %s: %w", f.name, err)
		}
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func strOrNil(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func metadataOrEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// HashRowV2 computes the v2 event_hash for a row. It panics only if the
// metadata contains a value JSON cannot represent, which the writer's
// sanitiser + JSONB column already exclude; callers that need the error
// use CanonicalPayloadV2 directly.
func HashRowV2(r Row) *string {
	payload, err := CanonicalPayloadV2(r)
	if err != nil {
		panic(fmt.Sprintf("audit: hash v2 row seq %d: %v", r.Seq, err))
	}
	sum := sha256.Sum256(payload)
	h := hex.EncodeToString(sum[:])
	return &h
}

// writeCanonicalJSON writes v as canonical JSON: object keys sorted
// bytewise, no whitespace, strings escaped minimally (only ", \ and
// control characters; non-ASCII stays raw UTF-8), numbers normalised so
// 2, 2.0 and 2e0 are the same bytes. JSONB storage may respell numbers
// and reorder keys; the hash must not care.
func writeCanonicalJSON(b *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeCanonicalString(b, t)
	case json.Number:
		b.WriteString(normalizeNumber(string(t)))
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		b.WriteString(normalizeNumber(strconv.FormatFloat(t, 'g', -1, 64)))
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonicalString(b, k)
			b.WriteByte(':')
			if err := writeCanonicalJSON(b, t[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonicalJSON(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	default:
		// Last resort for writer-side values (structs, other int widths):
		// round-trip through JSON with UseNumber so the canonical rules
		// above still decide the final bytes.
		raw, err := json.Marshal(t)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err != nil {
			return err
		}
		return writeCanonicalJSON(b, decoded)
	}
	return nil
}

func writeCanonicalString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// normalizeNumber renders a JSON number in minimal decimal form via exact
// rational arithmetic: integers without a fraction, fractions without
// trailing zeros, exponents expanded. Unparseable input is returned as-is
// (it cannot come from JSONB or encoding/json).
func normalizeNumber(s string) string {
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return s
	}
	if rat.IsInt() {
		return rat.Num().String()
	}
	// Decimal expansion: denominator is 2^a*5^b for any JSON decimal, so
	// the expansion terminates. Cap the digits defensively.
	f, _ := rat.Float64()
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if strings.Contains(out, ".") {
		out = strings.TrimRight(strings.TrimRight(out, "0"), ".")
	}
	return out
}

// legacyHeadHash returns the event_hash of the newest legacy row, using
// the same (occurred_at, id) ordering migration 0022 used to pick the
// head it committed into the genesis row.
func legacyHeadHash(legacy []Row) *string {
	if len(legacy) == 0 {
		return nil
	}
	sorted := append([]Row{}, legacy...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].OccurredAt.Equal(sorted[j].OccurredAt) {
			return sorted[i].OccurredAt.Before(sorted[j].OccurredAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted[len(sorted)-1].EventHash
}

// Report is the outcome of replaying the chain.
type Report struct {
	OK           bool   `json:"ok"`
	LegacyRows   int    `json:"legacy_rows"`
	LegacyStatus string `json:"legacy_status"` // "none" | "unverified_pre_v2"
	V2Rows       int    `json:"v2_rows"`
	HeadSeq      int64  `json:"head_seq"`
	HeadHash     string `json:"head_hash,omitempty"`
	// BrokenSeq is the first seq that failed verification, when OK=false
	// and the failure is attributable to one v2 row.
	BrokenSeq *int64 `json:"broken_seq,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func broken(rep Report, seq int64, format string, args ...any) Report {
	rep.OK = false
	if seq > 0 {
		s := seq
		rep.BrokenSeq = &s
	}
	rep.Reason = fmt.Sprintf(format, args...)
	return rep
}

// VerifyRows replays a full audit_events export (any row order) and
// reports the first break. It checks, in order: exactly the legacy count
// the genesis row committed to, the legacy head anchor, genesis at seq 1,
// gapless seq, previous_hash linkage, and every v2 event_hash recomputed
// from the stored columns. Legacy (v1) rows are counted and anchored but
// never claimed verified — their hash covered only some columns and, for
// rows written before the occurred_at fix, cannot even be recomputed.
func VerifyRows(rows []Row) Report {
	var legacy, v2 []Row
	for _, r := range rows {
		switch r.HashVersion {
		case 1:
			if r.Seq != 0 {
				return broken(Report{LegacyRows: len(legacy)}, 0,
					"legacy row %s carries seq %d; pre-v2 rows must have no seq", r.ID, r.Seq)
			}
			legacy = append(legacy, r)
		case 2:
			v2 = append(v2, r)
		default:
			return broken(Report{}, r.Seq, "row %s has unknown hash_version %d", r.ID, r.HashVersion)
		}
	}
	rep := Report{LegacyRows: len(legacy), V2Rows: len(v2), LegacyStatus: "none"}
	if len(legacy) > 0 {
		rep.LegacyStatus = "unverified_pre_v2"
	}
	if len(v2) == 0 {
		return broken(rep, 0, "no v2 rows: genesis row (seq 1, %s) is missing — migration 0022 not applied or chain truncated", GenesisAction)
	}
	sort.Slice(v2, func(i, j int) bool { return v2[i].Seq < v2[j].Seq })

	genesis := v2[0]
	if genesis.Seq != 1 || genesis.Action != GenesisAction {
		return broken(rep, genesis.Seq,
			"first v2 row is seq %d action %q, want seq 1 %q (genesis missing or replaced)",
			genesis.Seq, genesis.Action, GenesisAction)
	}
	// Genesis commitments about the legacy segment.
	declaredLegacy, ok := metadataInt(genesis.Metadata, "legacy_rows")
	if !ok {
		return broken(rep, 1, "genesis metadata has no integer legacy_rows")
	}
	if declaredLegacy != len(legacy) {
		return broken(rep, 1,
			"legacy row count changed since genesis: genesis committed to %d, export has %d (legacy rows added or deleted after migration 0022)",
			declaredLegacy, len(legacy))
	}
	head := legacyHeadHash(legacy)
	if !equalStrPtr(genesis.PreviousHash, head) {
		return broken(rep, 1,
			"genesis previous_hash %s does not match legacy head %s (legacy segment altered after migration 0022)",
			derefOr(genesis.PreviousHash, "<null>"), derefOr(head, "<null>"))
	}

	var prevHash *string
	for i, r := range v2 {
		wantSeq := int64(i + 1)
		if r.Seq != wantSeq {
			return broken(rep, r.Seq,
				"seq gap or duplicate: expected seq %d, found seq %d (row deleted, inserted, or chain forked)",
				wantSeq, r.Seq)
		}
		if i > 0 && !equalStrPtr(r.PreviousHash, prevHash) {
			return broken(rep, r.Seq,
				"previous_hash at seq %d does not match event_hash of seq %d (row inserted, deleted, or chain forked)",
				r.Seq, r.Seq-1)
		}
		if r.EventHash == nil {
			return broken(rep, r.Seq, "seq %d has no event_hash", r.Seq)
		}
		if recomputed := HashRowV2(r); *recomputed != *r.EventHash {
			return broken(rep, r.Seq,
				"event_hash mismatch at seq %d: a stored column was modified after the row was written", r.Seq)
		}
		prevHash = r.EventHash
		rep.HeadSeq = r.Seq
		rep.HeadHash = *r.EventHash
	}
	rep.OK = true
	return rep
}

func metadataInt(m map[string]any, key string) (int, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), t == float64(int(t))
	case json.Number:
		n, err := t.Int64()
		return int(n), err == nil
	}
	return 0, false
}

func equalStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

// LoadRows reads the whole audit_events table in chain order (legacy rows
// first by occurred_at/id, then v2 by seq). The table is an audit log, not
// a hot path; verification is a batch job.
func LoadRows(ctx context.Context, pool *pgxpool.Pool) ([]Row, error) {
	rows, err := pool.Query(ctx, `
		SELECT id::text, COALESCE(seq, 0), hash_version, occurred_at, created_at,
		       actor_user_id::text, actor_type, actor_label, action, resource_type,
		       resource_id, facility_id::text, facility_label, request_id,
		       ip_hash, user_agent_hash, metadata, previous_hash, event_hash
		  FROM audit_events
		 ORDER BY hash_version, seq NULLS FIRST, occurred_at, id`)
	if err != nil {
		return nil, fmt.Errorf("load audit rows: %w", err)
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var meta []byte
		if err := rows.Scan(&r.ID, &r.Seq, &r.HashVersion, &r.OccurredAt, &r.CreatedAt,
			&r.ActorUserID, &r.ActorType, &r.ActorLabel, &r.Action, &r.ResourceType,
			&r.ResourceID, &r.FacilityID, &r.FacilityLabel, &r.RequestID,
			&r.IPHash, &r.UserAgentHash, &meta, &r.PreviousHash, &r.EventHash); err != nil {
			return nil, fmt.Errorf("scan audit row: %w", err)
		}
		r.Metadata = map[string]any{}
		if len(meta) > 0 {
			dec := json.NewDecoder(bytes.NewReader(meta))
			dec.UseNumber()
			if err := dec.Decode(&r.Metadata); err != nil {
				return nil, fmt.Errorf("decode metadata of audit row %s: %w", r.ID, err)
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// VerifyChain loads and verifies the live table.
func VerifyChain(ctx context.Context, pool *pgxpool.Pool) (Report, error) {
	rows, err := LoadRows(ctx, pool)
	if err != nil {
		return Report{}, err
	}
	return VerifyRows(rows), nil
}
