package fieldcrypto

// Fase 3 slice 4: external_identifiers (migration 0027) — the sealed
// mapping table for NIK / Nomor IHS, created empty ahead of SATUSEHAT
// onboarding (design §3d). This file is the sealing contract for the
// future write path; it deliberately contains NO write path itself.
// There is no endpoint, no UI and no CLI command that records an
// identifier in this slice: NIK is not collected until a facility
// actually connects to SATUSEHAT, and the permission + audit action
// for recording one are that slice's decision. What exists here is
// what verify/backfill need to prove any future row is sealed
// correctly, plus the normalisation the blind index is computed over
// so the future writer cannot invent a second one.

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DomainExternalIdentifier is the blind-index domain for
// external_identifiers.value_blind. The indexed value is
// "system|normalised" so the same digits under two systems never
// share an index.
const DomainExternalIdentifier = "external_identifier"

// External identifier systems (internal codes; FHIR URI mapping is
// documented in migration 0027 and docs/operations/field-encryption.md).
const (
	SystemNIK       = "nik"
	SystemIHSNumber = "ihs_number"
)

// NormalizeExternalIdentifier canonicalises an identifier value for
// sealing and blind indexing: surrounding/internal spaces and
// hyphens (the ways people transcribe NIK/IHS numbers) are removed,
// letters upper-cased. It validates shape only loosely — digits and
// letters, non-empty — because the authoritative format check is
// the issuing system (Dukcapil/MPI) at verification time, and a
// strict local guess would reject real values at onboarding.
func NormalizeExternalIdentifier(raw string) (string, error) {
	var b strings.Builder
	for _, c := range strings.TrimSpace(raw) {
		switch {
		case c == ' ' || c == '-' || c == '\t':
			// transcription separators, dropped
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c >= 'a' && c <= 'z':
			b.WriteRune(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z':
			b.WriteRune(c)
		default:
			return "", fmt.Errorf("fieldcrypto: external identifier contains invalid character %q", c)
		}
	}
	v := b.String()
	if v == "" {
		return "", fmt.Errorf("fieldcrypto: empty external identifier")
	}
	return v, nil
}

func validExternalSystem(system string) bool {
	return system == SystemNIK || system == SystemIHSNumber
}

// SealExternalIdentifier produces the (value_enc, value_blind) pair
// for one identifier under the active key. AAD is
// external_identifiers|value, so the envelope cannot be transplanted
// into another column. For the future SATUSEHAT bridge writer; no
// caller records identifiers yet.
func (r *Keyring) SealExternalIdentifier(system, raw string) (enc, blind string, err error) {
	if !validExternalSystem(system) {
		return "", "", fmt.Errorf("fieldcrypto: unknown external identifier system %q", system)
	}
	normalised, err := NormalizeExternalIdentifier(raw)
	if err != nil {
		return "", "", err
	}
	enc, err = r.Encrypt("external_identifiers", "value", normalised)
	if err != nil {
		return "", "", err
	}
	return enc, r.Blind(DomainExternalIdentifier, system+"|"+normalised), nil
}

// ExternalIdentifierCounts is the external_identifiers state verify
// reports: total plus per-system/per-status counts. Counts only,
// never values. Expected to be all zero until SATUSEHAT onboarding.
type ExternalIdentifierCounts struct {
	Total      int
	NIK        int
	IHSNumber  int
	Unverified int
	Verified   int
	Rejected   int
}

// ConsentLegacyCounts is the patient_consents residue verify reports
// (slice 5): rows granted before 0027 carry no text_hash and no
// expires_at, declared legacy and never reconstructed. Reported,
// never blocking — the same posture as LegacyNotifyHashes.
type ConsentLegacyCounts struct {
	Total        int
	NoTextHash   int // legacy: hash was never recorded
	NoExpiry     int // legacy: no expiry was recorded
	NoGrantee    int // appointment gone or pre-0027 writer; backfill provable ones
	WithTextHash int
	Expired      int // expires_at in the past (grant lapsed)
	Withdrawn    int
}

// countExternalAndConsent reads both count sets for Verify.
func countExternalAndConsent(ctx context.Context, pool *pgxpool.Pool) (ExternalIdentifierCounts, ConsentLegacyCounts, error) {
	var ext ExternalIdentifierCounts
	if err := pool.QueryRow(ctx, `
		SELECT count(*),
		  count(*) FILTER (WHERE system='nik'),
		  count(*) FILTER (WHERE system='ihs_number'),
		  count(*) FILTER (WHERE verification_status='unverified'),
		  count(*) FILTER (WHERE verification_status='verified'),
		  count(*) FILTER (WHERE verification_status='rejected')
		FROM external_identifiers`).Scan(&ext.Total, &ext.NIK, &ext.IHSNumber, &ext.Unverified, &ext.Verified, &ext.Rejected); err != nil {
		return ext, ConsentLegacyCounts{}, fmt.Errorf("fieldcrypto: verify external_identifiers counts: %w", err)
	}
	var con ConsentLegacyCounts
	if err := pool.QueryRow(ctx, `
		SELECT count(*),
		  count(*) FILTER (WHERE text_hash IS NULL),
		  count(*) FILTER (WHERE expires_at IS NULL),
		  count(*) FILTER (WHERE grantee_id IS NULL),
		  count(*) FILTER (WHERE text_hash IS NOT NULL),
		  count(*) FILTER (WHERE expires_at IS NOT NULL AND expires_at <= NOW()),
		  count(*) FILTER (WHERE withdrawn_at IS NOT NULL)
		FROM patient_consents`).Scan(&con.Total, &con.NoTextHash, &con.NoExpiry, &con.NoGrantee, &con.WithTextHash, &con.Expired, &con.Withdrawn); err != nil {
		return ext, con, fmt.Errorf("fieldcrypto: verify consent legacy counts: %w", err)
	}
	return ext, con, nil
}

// verifyExternalIdentifiers decrypts every external_identifiers row
// and checks its blind index, feeding the same Undecryptable /
// BlindMismatch counters as the sealed columns. An identifier that
// does not open under the ring is exactly as blocking as any other
// sealed field: serving with it would strand that patient's identity
// mapping. Returns rows checked.
func (r *Keyring) verifyExternalIdentifiers(ctx context.Context, pool *pgxpool.Pool, report *VerifyReport) (int, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, system, value_enc, value_blind FROM external_identifiers`)
	if err != nil {
		return 0, fmt.Errorf("fieldcrypto: verify scan external_identifiers: %w", err)
	}
	defer rows.Close()
	checked := 0
	for rows.Next() {
		var id, system, enc, blind string
		if err := rows.Scan(&id, &system, &enc, &blind); err != nil {
			return checked, fmt.Errorf("fieldcrypto: verify scan external_identifiers row: %w", err)
		}
		checked++
		value, err := r.Decrypt("external_identifiers", "value", enc)
		if err != nil {
			report.Undecryptable++
			continue
		}
		normalised, err := NormalizeExternalIdentifier(value)
		if err != nil || normalised != value {
			// Sealed value is not in canonical form: the blind index
			// cannot be trusted to match future lookups.
			report.BlindMismatch++
			continue
		}
		found := false
		for _, cand := range r.BlindCandidates(DomainExternalIdentifier, system+"|"+normalised) {
			if cand == blind {
				found = true
				break
			}
		}
		if !found {
			report.BlindMismatch++
		}
	}
	if err := rows.Err(); err != nil {
		return checked, fmt.Errorf("fieldcrypto: verify scan external_identifiers: %w", err)
	}
	return checked, nil
}

// reencryptExternalIdentifiers is the rotation half for
// external_identifiers: rows sealed under a retired kid are re-sealed
// under the active key and their blind indexes rewritten, each row
// verified decryptable before its UPDATE, optimistic-guarded like
// backfillTable. Without this, rotating the field key after
// identifiers exist would strand them under the retired key.
func (r *Keyring) reencryptExternalIdentifiers(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, system, value_enc, value_blind FROM external_identifiers ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("fieldcrypto: backfill scan external_identifiers: %w", err)
	}
	type row struct{ id, system, enc, blind string }
	var all []row
	for rows.Next() {
		var rw row
		if err := rows.Scan(&rw.id, &rw.system, &rw.enc, &rw.blind); err != nil {
			rows.Close()
			return 0, fmt.Errorf("fieldcrypto: backfill scan external_identifiers row: %w", err)
		}
		all = append(all, rw)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("fieldcrypto: backfill scan external_identifiers: %w", err)
	}
	rows.Close()

	reencrypted := 0
	activePrefix := EnvelopePrefix + "." + r.ActiveKID() + "."
	for _, rw := range all {
		value, err := r.Decrypt("external_identifiers", "value", rw.enc)
		if err != nil {
			return reencrypted, fmt.Errorf("fieldcrypto: backfill external_identifiers row %s: %w", rw.id, err)
		}
		if strings.HasPrefix(rw.enc, activePrefix) {
			continue
		}
		enc, blind, err := r.SealExternalIdentifier(rw.system, value)
		if err != nil {
			return reencrypted, fmt.Errorf("fieldcrypto: backfill external_identifiers row %s: %w", rw.id, err)
		}
		if back, err := r.Decrypt("external_identifiers", "value", enc); err != nil || back != value {
			return reencrypted, fmt.Errorf("fieldcrypto: re-encryption verify failed for external_identifiers row %s", rw.id)
		}
		ct, err := pool.Exec(ctx,
			`UPDATE external_identifiers SET value_enc=$1, value_blind=$2, updated_at=NOW()
			  WHERE id=$3::uuid AND value_enc=$4 AND value_blind=$5`,
			enc, blind, rw.id, rw.enc, rw.blind)
		if err != nil {
			return reencrypted, fmt.Errorf("fieldcrypto: backfill update external_identifiers row %s: %w", rw.id, err)
		}
		if ct.RowsAffected() == 1 {
			reencrypted++
		}
	}
	return reencrypted, nil
}
