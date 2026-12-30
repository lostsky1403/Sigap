// Package satusehatsync is the wired SATUSEHAT caller (Fase 4): the
// external_identifiers write path, the Encounter sync outbox, and its
// worker. It exists only behind SIGAP_SATUSEHAT_ENABLED — main wires
// it (and the enqueue hooks in the admin handlers) solely when the
// flag is on, so flag-off deployments run none of this code.
//
// Identifier values are sealed with the fieldcrypto envelope and
// indexed by the keyed blind index (migration 0027 contract). A value
// exists in plaintext only inside the call that records or uses it:
// never in a log line, an audit metadata map, an error, or a response
// body. Audit rows name the system and outcome, never the value.
package satusehatsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
	"github.com/sigap/sigap/apps/api/internal/satusehat"
)

var (
	// ErrInvalidIdentifier: the value does not match the system's
	// shape (NIK exactly 16 digits; IHS 6-32 alphanumerics).
	ErrInvalidIdentifier = errors.New("satusehatsync: invalid identifier value")
	// ErrIdentifierConflict: the same value is already recorded for a
	// different patient. The error deliberately carries nothing about
	// that patient.
	ErrIdentifierConflict = errors.New("satusehatsync: identifier already recorded for another patient")
	// ErrPatientNotFound: no such patient row.
	ErrPatientNotFound = errors.New("satusehatsync: patient not found")
)

// IdentifierStatus is what an admin may see about a recorded
// identifier: that it exists, its verification state and source.
// Never the value, not even masked — masking would require decrypting
// on a read path, and no workflow needs it.
type IdentifierStatus struct {
	System             string    `json:"system"`
	VerificationStatus string    `json:"verification_status"`
	Source             string    `json:"source"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Service bundles the outbox, identifier store and worker over one
// pool. Registry may be nil only in tests of the identifier path; the
// worker and enqueue treat nil as "no facility configured".
type Service struct {
	pool     *pgxpool.Pool
	audit    *audit.Service
	registry *satusehat.Registry

	// DiagnosisFor returns a recorded diagnosis for a visit, or nil
	// when none exists. SIGAP has no clinical module yet, so
	// production wiring leaves this nil and every synced Encounter
	// stays 'arrived' (awaiting_diagnosis) rather than being
	// finished on fabricated content. Tests inject a diagnosis to
	// prove the Condition sequence.
	DiagnosisFor func(ctx context.Context, visit Visit) (*Diagnosis, error)
	// MaxAttempts bounds worker retries before dead-letter. Zero
	// means DefaultMaxAttempts.
	MaxAttempts int
	// Now is injectable for tests.
	Now func() time.Time
}

// Diagnosis is a recorded diagnosis ready to become a Condition.
type Diagnosis struct {
	ICD10Code  string
	Display    string
	RecordedAt time.Time
}

// NewService constructs the sync service. audit may be nil (audit
// writes become no-ops, the repo-wide best-effort posture), except
// the identifier write, which audits inside its transaction when an
// audit service is present and fails the write if that audit append
// fails — recording a NIK without its audit row must not succeed
// silently.
func NewService(pool *pgxpool.Pool, auditSvc *audit.Service, registry *satusehat.Registry) *Service {
	return &Service{pool: pool, audit: auditSvc, registry: registry, Now: time.Now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ValidateIdentifier checks a raw value against its system's shape
// and returns the normalised form that gets sealed. NIK is exactly
// 16 digits (Dukcapil). IHS numbers are opaque MPI identifiers; the
// check is deliberately loose (6-32 alphanumerics after separator
// removal) because the authoritative format is the MPI's, and a
// strict local guess would reject real values at onboarding — the
// same reasoning as fieldcrypto.NormalizeExternalIdentifier.
func ValidateIdentifier(system, raw string) (string, error) {
	if system != fieldcrypto.SystemNIK && system != fieldcrypto.SystemIHSNumber {
		return "", fmt.Errorf("%w: unknown system", ErrInvalidIdentifier)
	}
	normalised, err := fieldcrypto.NormalizeExternalIdentifier(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	switch system {
	case fieldcrypto.SystemNIK:
		if len(normalised) != 16 || !isAllDigits(normalised) {
			return "", fmt.Errorf("%w: NIK must be exactly 16 digits", ErrInvalidIdentifier)
		}
	case fieldcrypto.SystemIHSNumber:
		if len(normalised) < 6 || len(normalised) > 32 {
			return "", fmt.Errorf("%w: Nomor IHS must be 6-32 characters", ErrInvalidIdentifier)
		}
	}
	return normalised, nil
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// RecordIdentifierInput is one operator recording. FacilityID anchors
// the audit row (and the handler's facility-scoped permission check);
// the identifier itself belongs to the patient, not the facility.
type RecordIdentifierInput struct {
	PatientID  string
	FacilityID string
	System     string
	Value      string
	ActorType  string
	ActorID    string
	RequestID  string
}

// RecordIdentifier seals and stores one identifier for a patient.
//
// Semantics (migration 0027 partial uniques):
//   - Same value already live for THIS patient: idempotent, returns
//     the existing status untouched (a verified row stays verified).
//   - Different value for this patient+system: the live row is
//     updated in place, source=operator, verification back to
//     unverified — the new value has not been proven against
//     Dukcapil/MPI yet.
//   - Value live for ANOTHER patient: ErrIdentifierConflict, with no
//     hint about who holds it. Blind-index candidates cover retired
//     keys, so a value sealed before a key rotation still conflicts.
//   - A rejected row never blocks: recording beside it inserts a new
//     live row and keeps the rejected history.
//
// The audit append runs in the same transaction (LogEventTx) with
// metadata {system, source, outcome} only.
func (s *Service) RecordIdentifier(ctx context.Context, in RecordIdentifierInput) (IdentifierStatus, error) {
	normalised, err := ValidateIdentifier(in.System, in.Value)
	if err != nil {
		return IdentifierStatus{}, err
	}
	if _, err := uuid.Parse(in.PatientID); err != nil {
		return IdentifierStatus{}, ErrPatientNotFound
	}
	ring, err := fieldcrypto.FromEnv()
	if err != nil {
		return IdentifierStatus{}, fmt.Errorf("satusehatsync: field key unavailable: %w", err)
	}
	enc, blind, err := ring.SealExternalIdentifier(in.System, normalised)
	if err != nil {
		return IdentifierStatus{}, err
	}
	candidates := ring.BlindCandidates(fieldcrypto.DomainExternalIdentifier, in.System+"|"+normalised)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return IdentifierStatus{}, err
	}
	defer tx.Rollback(ctx)

	var patientExists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM patients WHERE id=$1)`, in.PatientID).Scan(&patientExists); err != nil {
		return IdentifierStatus{}, err
	}
	if !patientExists {
		return IdentifierStatus{}, ErrPatientNotFound
	}

	// Conflict check across all patients on every blind candidate
	// (active + retired keys). FOR UPDATE serialises against a
	// concurrent record of the same value; the partial unique index
	// is the backstop and its violation maps to the same conflict.
	var holderID string
	err = tx.QueryRow(ctx, `
		SELECT patient_id::text FROM external_identifiers
		 WHERE system=$1 AND value_blind = ANY($2)
		   AND verification_status <> 'rejected'
		 LIMIT 1 FOR UPDATE`, in.System, candidates).Scan(&holderID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return IdentifierStatus{}, err
	}
	if holderID != "" && holderID != in.PatientID {
		return IdentifierStatus{}, ErrIdentifierConflict
	}

	// This patient's live row for the system, if any.
	var rowID, rowBlind, rowStatus, rowSource string
	var rowUpdated time.Time
	err = tx.QueryRow(ctx, `
		SELECT id::text, value_blind, verification_status, source, updated_at
		  FROM external_identifiers
		 WHERE patient_id=$1 AND system=$2 AND verification_status <> 'rejected'
		 FOR UPDATE`, in.PatientID, in.System).Scan(&rowID, &rowBlind, &rowStatus, &rowSource, &rowUpdated)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return IdentifierStatus{}, err
	}

	outcome := "created"
	status := IdentifierStatus{System: in.System, VerificationStatus: "unverified", Source: "operator"}
	switch {
	case rowID != "" && contains(candidates, rowBlind):
		// Same value already recorded: no write, no status reset.
		outcome = "unchanged"
		status.VerificationStatus = rowStatus
		status.Source = rowSource
		status.UpdatedAt = rowUpdated
	case rowID != "":
		outcome = "updated"
		err = tx.QueryRow(ctx, `
			UPDATE external_identifiers
			   SET value_enc=$1, value_blind=$2, source='operator',
			       verification_status='unverified', verified_at=NULL,
			       updated_at=NOW()
			 WHERE id=$3
			RETURNING updated_at`, enc, blind, rowID).Scan(&status.UpdatedAt)
		if err != nil {
			return IdentifierStatus{}, mapUniqueViolation(err)
		}
	default:
		err = tx.QueryRow(ctx, `
			INSERT INTO external_identifiers
				(patient_id, system, value_enc, value_blind, verification_status, source)
			VALUES ($1, $2, $3, $4, 'unverified', 'operator')
			RETURNING id::text, updated_at`, in.PatientID, in.System, enc, blind).Scan(&rowID, &status.UpdatedAt)
		if err != nil {
			return IdentifierStatus{}, mapUniqueViolation(err)
		}
	}

	if s.audit != nil {
		if err := s.audit.LogEventTx(ctx, tx, audit.Event{
			Action:       "patient.identifier.recorded",
			ResourceType: "patient_identifier",
			ResourceID:   rowID,
			FacilityID:   in.FacilityID,
			ActorType:    in.ActorType,
			ActorUserID:  in.ActorID,
			RequestID:    in.RequestID,
			Metadata: audit.SanitizeMetadata(map[string]any{
				"system":  in.System,
				"source":  "operator",
				"outcome": outcome,
			}),
		}); err != nil {
			return IdentifierStatus{}, fmt.Errorf("satusehatsync: audit identifier record: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return IdentifierStatus{}, mapUniqueViolation(err)
	}
	return status, nil
}

// IdentifierStatuses lists a patient's recorded identifiers (status
// only, never values). Rejected rows are included: an admin resolving
// a mismatch needs to see the rejected history exists.
func (s *Service) IdentifierStatuses(ctx context.Context, patientID string) ([]IdentifierStatus, error) {
	if _, err := uuid.Parse(patientID); err != nil {
		return nil, ErrPatientNotFound
	}
	var patientExists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM patients WHERE id=$1)`, patientID).Scan(&patientExists); err != nil {
		return nil, err
	}
	if !patientExists {
		return nil, ErrPatientNotFound
	}
	rows, err := s.pool.Query(ctx, `
		SELECT system, verification_status, source, updated_at
		  FROM external_identifiers
		 WHERE patient_id=$1
		 ORDER BY system, updated_at DESC`, patientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IdentifierStatus{}
	for rows.Next() {
		var st IdentifierStatus
		if err := rows.Scan(&st.System, &st.VerificationStatus, &st.Source, &st.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// storeResolvedIHS records an MPI-resolved IHS number: sealed,
// source=satusehat, verified. It shares RecordIdentifier's conflict
// rules but not its operator semantics: a value the MPI just proved
// for this patient's NIK is verified by construction, and replacing
// a different operator-entered IHS with the MPI answer is the point
// of the lookup. A blind conflict with another patient is returned
// as ErrIdentifierConflict for the worker to dead-letter honestly.
func (s *Service) storeResolvedIHS(ctx context.Context, patientID, ihs string) error {
	normalised, err := ValidateIdentifier(fieldcrypto.SystemIHSNumber, ihs)
	if err != nil {
		return err
	}
	ring, err := fieldcrypto.FromEnv()
	if err != nil {
		return err
	}
	enc, blind, err := ring.SealExternalIdentifier(fieldcrypto.SystemIHSNumber, normalised)
	if err != nil {
		return err
	}
	candidates := ring.BlindCandidates(fieldcrypto.DomainExternalIdentifier, fieldcrypto.SystemIHSNumber+"|"+normalised)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var holderID string
	err = tx.QueryRow(ctx, `
		SELECT patient_id::text FROM external_identifiers
		 WHERE system='ihs_number' AND value_blind = ANY($1)
		   AND verification_status <> 'rejected'
		 LIMIT 1 FOR UPDATE`, candidates).Scan(&holderID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if holderID != "" && holderID != patientID {
		return ErrIdentifierConflict
	}

	var rowID, rowBlind string
	err = tx.QueryRow(ctx, `
		SELECT id::text, value_blind FROM external_identifiers
		 WHERE patient_id=$1 AND system='ihs_number'
		   AND verification_status <> 'rejected'
		 FOR UPDATE`, patientID).Scan(&rowID, &rowBlind)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	switch {
	case rowID != "" && contains(candidates, rowBlind):
		// Already the MPI value; make sure it reads verified.
		_, err = tx.Exec(ctx, `
			UPDATE external_identifiers
			   SET source='satusehat', verification_status='verified',
			       verified_at=COALESCE(verified_at, NOW()), updated_at=NOW()
			 WHERE id=$1`, rowID)
	case rowID != "":
		_, err = tx.Exec(ctx, `
			UPDATE external_identifiers
			   SET value_enc=$1, value_blind=$2, source='satusehat',
			       verification_status='verified', verified_at=NOW(),
			       updated_at=NOW()
			 WHERE id=$3`, enc, blind, rowID)
	default:
		_, err = tx.Exec(ctx, `
			INSERT INTO external_identifiers
				(patient_id, system, value_enc, value_blind,
				 verification_status, verified_at, source)
			VALUES ($1, 'ihs_number', $2, $3, 'verified', NOW(), 'satusehat')`,
			patientID, enc, blind)
	}
	if err != nil {
		return mapUniqueViolation(err)
	}
	if s.audit != nil {
		if err := s.audit.LogEventTx(ctx, tx, audit.Event{
			Action:       "patient.identifier.recorded",
			ResourceType: "patient_identifier",
			ResourceID:   rowID,
			ActorType:    "system",
			Metadata: audit.SanitizeMetadata(map[string]any{
				"system":  "ihs_number",
				"source":  "satusehat",
				"outcome": "verified",
			}),
		}); err != nil {
			return err
		}
	}
	return mapUniqueViolation(tx.Commit(ctx))
}

// liveIdentifier decrypts a patient's live identifier of one system.
// ok=false when none is recorded. The plaintext never leaves the
// caller; errors carry no value.
func (s *Service) liveIdentifier(ctx context.Context, patientID, system string) (string, bool, error) {
	var enc string
	err := s.pool.QueryRow(ctx, `
		SELECT value_enc FROM external_identifiers
		 WHERE patient_id=$1 AND system=$2 AND verification_status <> 'rejected'`,
		patientID, system).Scan(&enc)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	ring, err := fieldcrypto.FromEnv()
	if err != nil {
		return "", false, err
	}
	value, err := ring.Decrypt("external_identifiers", "value", enc)
	if err != nil {
		return "", false, fmt.Errorf("satusehatsync: open sealed identifier: %w", err)
	}
	return strings.TrimSpace(value), true, nil
}

// hasLiveIdentifier reports existence without decrypting (enqueue
// precondition check).
func (s *Service) hasLiveIdentifier(ctx context.Context, patientID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM external_identifiers
		 WHERE patient_id=$1 AND verification_status <> 'rejected')`,
		patientID).Scan(&exists)
	return exists, err
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func mapUniqueViolation(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrIdentifierConflict
	}
	return err
}
