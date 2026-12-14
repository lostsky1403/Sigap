package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Service writes append-only audit events directly to PostgreSQL.
//
// Chain v2 (migration 0022, see chain.go): every write runs in its own
// transaction, serialised on an advisory lock, allocates the next gapless
// seq, links previous_hash to the current head, and hashes every stored
// column. Concurrent writers can no longer fork the chain.
//
// Residual risk, stated plainly: LogEvent is still called by handlers
// after (or beside) the business mutation, not inside its transaction, so
// a database failure between the mutation commit and the audit commit
// loses the event — the mutation stands, the record of it does not. The
// write is synchronous (the caller blocks until the audit row commits or
// fails) and failures are logged at WARN with the request id, but they do
// not fail the request. Closing the gap means threading the business
// transaction through ~18 call sites; LogEventTx exists for that, and
// new code that already holds a transaction should use it. What v2 does
// guarantee: an event that IS written is ordered, linked, and
// tamper-evident, and a missing seq is detectable by the verifier.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates an audit service backed by a pgx connection pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// Event carries the fields needed to append one audit row.
type Event struct {
	// Action is a namespaced verb like "queue.generate" or "authz.denied".
	Action string
	// ResourceType is a noun category like "queue", "facility", "authz".
	ResourceType string
	// ResourceID is an optional concrete identifier (queue ticket ID, facility UUID, etc).
	ResourceID string
	// ActorUserID is the nullable UUID from app_users. Empty means system/dev.
	ActorUserID string
	// ActorType is one of system, user, service, bot, dev.
	ActorType string
	// ActorLabel is an optional human-readable actor snapshot. When empty
	// and ActorUserID resolves, the writer snapshots app_users.email.
	// The snapshot survives user deletion: audit rows carry no FKs, so
	// deleting a user can never mutate history (the v1 ON DELETE SET
	// NULL did exactly that).
	ActorLabel string
	// FacilityID is the nullable facility UUID context.
	FacilityID string
	// FacilityLabel is an optional facility-name snapshot, filled from
	// facilities.name when empty and FacilityID resolves.
	FacilityLabel string
	// RequestID is the trace/request ID from identity.RequestIDFromContext.
	RequestID string
	// Metadata is sanitized free-form context. Keys with PII should be stripped.
	Metadata map[string]any
	// IP and UserAgent are raw; they are hashed before storage.
	IP        string
	UserAgent string
}

// LogEvent appends one audit row synchronously in its own transaction.
// Errors are logged but not returned: audit failure must not break the
// request path (see the residual-risk note on Service). Callers holding a
// business transaction should prefer LogEventTx and propagate the error.
func (s *Service) LogEvent(ctx context.Context, e Event) {
	if s == nil || s.pool == nil {
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.Warn("audit: failed to begin transaction", "action", e.Action, "request_id", e.RequestID, "err", err)
		return
	}
	defer tx.Rollback(ctx)
	if err := s.appendEvent(ctx, tx, e); err != nil {
		slog.Warn("audit: failed to insert event",
			"action", e.Action,
			"resource_type", e.ResourceType,
			"request_id", e.RequestID,
			"err", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Warn("audit: failed to commit event",
			"action", e.Action,
			"resource_type", e.ResourceType,
			"request_id", e.RequestID,
			"err", err)
	}
}

// LogEventTx appends one audit row inside the caller's transaction, so the
// business mutation and its audit record commit or roll back together.
// The chain advisory lock is taken in that transaction and held to commit;
// callers must not take it in a different order elsewhere (nothing else
// takes it). Unlike LogEvent, errors are returned.
func (s *Service) LogEventTx(ctx context.Context, tx pgx.Tx, e Event) error {
	if s == nil {
		return fmt.Errorf("audit: nil service")
	}
	return s.appendEvent(ctx, tx, e)
}

// appendEvent is the single write path. The advisory lock makes
// head-read + seq allocation + insert atomic against other writers; the
// unique index on seq is the backstop if a writer ever bypasses the lock.
func (s *Service) appendEvent(ctx context.Context, tx pgx.Tx, e Event) error {
	e = sanitizeEvent(e)

	row := Row{
		ID:           uuid.NewString(),
		HashVersion:  2,
		ActorType:    e.ActorType,
		Action:       e.Action,
		ResourceType: e.ResourceType,
		Metadata:     e.Metadata,
	}
	// One instant for occurred_at and created_at, truncated to
	// milliseconds so the stored TIMESTAMPTZ values render back to the
	// exact strings the hash binds (see canonicalTime).
	now := time.Now().UTC().Truncate(time.Millisecond)
	row.OccurredAt = now
	row.CreatedAt = now

	// actor_user_id / facility_id are plain UUID columns with NO foreign
	// key (0022 dropped the ON DELETE SET NULL keys that mutated old
	// rows). A non-UUID actor (dev fixtures) therefore cannot be stored
	// in the column; it travels in the label snapshot instead of failing
	// the insert the way the old FK retry dance did.
	row.ActorUserID, row.ActorLabel = idAndLabel(e.ActorUserID, e.ActorLabel)
	row.FacilityID, row.FacilityLabel = idAndLabel(e.FacilityID, e.FacilityLabel)
	if row.ActorUserID != nil && row.ActorLabel == nil {
		row.ActorLabel = lookupLabel(ctx, tx,
			`SELECT email FROM app_users WHERE id = $1`, *row.ActorUserID)
	}
	if row.FacilityID != nil && row.FacilityLabel == nil {
		row.FacilityLabel = lookupLabel(ctx, tx,
			`SELECT name FROM facilities WHERE id = $1`, *row.FacilityID)
	}
	if e.ResourceID != "" {
		row.ResourceID = &e.ResourceID
	}
	if e.RequestID != "" {
		row.RequestID = &e.RequestID
	}
	if e.IP != "" {
		h := sha256Hash(e.IP)
		row.IPHash = &h
	}
	if e.UserAgent != "" {
		h := sha256Hash(e.UserAgent)
		row.UserAgentHash = &h
	}

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, chainLockKey); err != nil {
		return fmt.Errorf("audit chain lock: %w", err)
	}
	var headSeq int64
	var headHash *string
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(seq), 0),
		       (SELECT event_hash FROM audit_events
		         WHERE hash_version = 2 ORDER BY seq DESC LIMIT 1)
		  FROM audit_events WHERE hash_version = 2`).Scan(&headSeq, &headHash)
	if err != nil {
		return fmt.Errorf("audit chain head: %w", err)
	}
	row.Seq = headSeq + 1
	row.PreviousHash = headHash
	row.EventHash = HashRowV2(row)

	metaJSON, err := json.Marshal(row.Metadata)
	if err != nil {
		return fmt.Errorf("audit metadata marshal: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_events
			(id, seq, hash_version, occurred_at, created_at, actor_type,
			 actor_user_id, actor_label, action, resource_type, resource_id,
			 facility_id, facility_label, request_id, ip_hash, user_agent_hash,
			 metadata, previous_hash, event_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
		row.ID, row.Seq, row.HashVersion, row.OccurredAt, row.CreatedAt, row.ActorType,
		row.ActorUserID, row.ActorLabel, row.Action, row.ResourceType, row.ResourceID,
		row.FacilityID, row.FacilityLabel, row.RequestID, row.IPHash, row.UserAgentHash,
		metaJSON, row.PreviousHash, row.EventHash)
	if err != nil {
		return fmt.Errorf("audit insert seq %d: %w", row.Seq, err)
	}
	return nil
}

// idAndLabel splits a caller-supplied identifier into the UUID column
// value (nil when empty or not a UUID) and the label snapshot (the
// caller's label, or the raw identifier when it could not be stored as a
// UUID so the actor/facility is still named in the record).
func idAndLabel(id, label string) (*string, *string) {
	var labelPtr *string
	if label != "" {
		labelPtr = &label
	}
	if id == "" {
		return nil, labelPtr
	}
	if _, err := uuid.Parse(id); err != nil {
		if labelPtr == nil {
			labelPtr = &id
		}
		return nil, labelPtr
	}
	return &id, labelPtr
}

func lookupLabel(ctx context.Context, tx pgx.Tx, query, id string) *string {
	var label *string
	if err := tx.QueryRow(ctx, query, id).Scan(&label); err != nil {
		// Missing row (deleted facility, dev user) is not an audit
		// failure: the id column still records who/where, the label is
		// simply absent.
		return nil
	}
	return label
}

// computeHash is the LEGACY v1 digest, kept only so the format of
// pre-0022 rows stays documented and testable. New rows never use it:
// it covered neither facility_id, request_id, the ip/user-agent hashes,
// nor the row id, and omitempty made "absent" and "empty" collide.
// occurredAt is supplied by the caller (the stored value) — see the
// F-3 note in git history for why the function must not stamp its own.
func computeHash(e Event, previousHash string, occurredAt time.Time) string {
	payload := struct {
		Action       string         `json:"action"`
		ResourceType string         `json:"resource_type"`
		ResourceID   string         `json:"resource_id,omitempty"`
		ActorType    string         `json:"actor_type"`
		ActorUserID  string         `json:"actor_user_id,omitempty"`
		Metadata     map[string]any `json:"metadata"`
		PreviousHash string         `json:"previous_hash,omitempty"`
		At           time.Time      `json:"at"`
	}{
		Action:       e.Action,
		ResourceType: e.ResourceType,
		ResourceID:   e.ResourceID,
		ActorType:    e.ActorType,
		ActorUserID:  e.ActorUserID,
		Metadata:     e.Metadata,
		PreviousHash: previousHash,
		At:           occurredAt,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte("{}")
	}
	return sha256Hash(string(b))
}

func sha256Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// forbidList contains substrings that — when found in a metadata key — cause
// the key/value pair to be removed. This is a defense-in-depth privacy guard.
var forbidList = []string{
	"patient", "pasien", // citizen identity
	"phone", "telepon", // contact
	"nik", "ktp", // national ID
	"name", "nama", // personal name
	"address", "alamat", // location
	"email", // contact
}

// sanitizeEvent removes any metadata keys that might carry PII.
func sanitizeEvent(e Event) Event {
	if e.Metadata == nil {
		e.Metadata = map[string]any{}
		return e
	}
	clean := make(map[string]any, len(e.Metadata))
	for k, v := range e.Metadata {
		lower := strings.ToLower(k)
		forbidden := false
		for _, f := range forbidList {
			if strings.Contains(lower, f) {
				forbidden = true
				break
			}
		}
		if forbidden {
			clean[k] = "[REDACTED]"
			continue
		}
		clean[k] = v
	}
	e.Metadata = clean
	return e
}

// SanitizeMetadata is a standalone helper for callers that want to clean a
// metadata map before constructing an Event.
func SanitizeMetadata(m map[string]any) map[string]any {
	e := Event{Metadata: m}
	return sanitizeEvent(e).Metadata
}
