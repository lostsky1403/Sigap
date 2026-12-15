package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

// Fase 3 slice 1 wiring: every read/write of a sealed column goes
// through these helpers so the fail-closed contract lives in one place.
//
//   - Writes seal with the active key and store NULL plaintext. There
//     is no code path that writes a new plaintext patient value.
//   - Reads prefer ciphertext. A legacy plaintext value is read only
//     when its ciphertext is absent (a pre-backfill row). A present
//     ciphertext that does not decrypt is an ERROR — the plaintext
//     beside it is never used as a fallback, because that fallback is
//     exactly how a wrong key would silently resurrect plaintext
//     reads after the operator believed them gone.
//   - A missing key configuration fails the operation. Booking,
//     check-in and admin appointment reads answer 500 with a generic
//     message; the log line names the configuration problem. Serving
//     plaintext because the key file is missing is never an option.

func fieldRing() (*fieldcrypto.Keyring, error) {
	return fieldcrypto.FromEnv()
}

// encField seals one required value for storage.
func encField(table, column, value string) (string, error) {
	ring, err := fieldRing()
	if err != nil {
		return "", err
	}
	return ring.Encrypt(table, column, value)
}

// encFieldPtr seals an optional value; nil and empty stay nil (an
// absent note is not an encrypted empty string).
func encFieldPtr(table, column string, value *string) (*string, error) {
	if value == nil || *value == "" {
		return nil, nil
	}
	sealed, err := encField(table, column, *value)
	if err != nil {
		return nil, err
	}
	return &sealed, nil
}

// decField opens one required sealed value. enc is the ciphertext
// column, legacy the pre-backfill plaintext column.
func decField(table, column string, enc, legacy *string) (string, error) {
	if enc != nil {
		ring, err := fieldRing()
		if err != nil {
			return "", err
		}
		return ring.Decrypt(table, column, *enc)
	}
	if legacy != nil {
		return *legacy, nil
	}
	return "", fmt.Errorf("fieldcrypto: %s.%s has neither ciphertext nor legacy plaintext", table, column)
}

// decFieldPtr opens an optional sealed value; both absent means nil.
func decFieldPtr(table, column string, enc, legacy *string) (*string, error) {
	if enc == nil && legacy == nil {
		return nil, nil
	}
	value, err := decField(table, column, enc, legacy)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// phoneBlind is the active blind index for a canonical phone.
func phoneBlind(canonicalPhone string) (string, error) {
	ring, err := fieldRing()
	if err != nil {
		return "", err
	}
	return ring.Blind(fieldcrypto.DomainPhone, canonicalPhone), nil
}

// checkinBlind is the active blind index for a check-in code (folded).
func checkinBlind(code string) (string, error) {
	ring, err := fieldRing()
	if err != nil {
		return "", err
	}
	return ring.Blind(fieldcrypto.DomainCheckin, fieldcrypto.FoldCheckinCode(code)), nil
}

// appointmentCandidate is one appointment row resolved by check-in
// code, with its sealed fields already opened. It carries every field
// the code-keyed surfaces need (status lookup, cancel, check-in by
// code, claim, consent withdrawal) so they share ONE resolution path
// instead of five near-identical queries drifting apart.
type appointmentCandidate struct {
	ID              string
	FacilityID      string
	FacilityName    string
	ServiceUnitName *string
	Status          string
	OwnerAccountID  *string
	CheckinCode     string // decrypted stored code, canonical spelling
	PatientPhone    string // decrypted stored phone
	PatientName     string // decrypted stored display name
	AppointmentTime time.Time
	QueueNumber     *int
	QueueFormatted  *string
	QueueStatus     *string
}

// checkBlindKidsCovered fails loudly when stored blind indexes carry a
// kid outside the configured ring. Without it, a wrong-but-valid key
// file would make every citizen lookup answer an indistinguishable
// "not found" and every patient upsert mint a duplicate identity —
// silent data corruption wearing a fail-closed costume. With it, the
// first lookup under the wrong key errors with the cause named (kids
// only, never values). table/column are internal constants, never
// request input.
// rowQuerier is satisfied by both *pgxpool.Pool and pgx.Tx, so the
// patient upsert can run inside the booking transaction (slice 3:
// the appointment, its consent and the patients row they point at
// commit or roll back together) as well as standalone.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func checkBlindKidsCovered(ctx context.Context, pool rowQuerier, ring *fieldcrypto.Keyring, table, column string) error {
	var uncovered bool
	err := pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM %s
			WHERE %s IS NOT NULL AND split_part(%s, ':', 2) <> ALL($1)
		)`, table, column, column), ring.KIDs()).Scan(&uncovered)
	if err != nil {
		return err
	}
	if uncovered {
		return fmt.Errorf("field key ring %v does not cover stored %s.%s blind indexes (wrong or missing key file); refusing to guess", ring.KIDs(), table, column)
	}
	return nil
}

// resolveAppointmentByCode finds the appointment for a citizen-supplied
// check-in code, preserving the pre-encryption resolution contract
// exactly: exact match decides on its own; the confusable fold (O/0,
// I/1) is a fallback accepted only when unique; ambiguity fails closed
// as errAmbiguousCode (callers answer an indistinguishable 404).
//
// The database only ever sees the blind index: candidates are rows
// whose checkin_code_blind matches any ring key's index of the folded
// code, plus pre-backfill rows matched on their legacy plaintext fold.
// Candidates are decrypted here and the exact/folded decision is made
// on the real codes, so two codes differing by a confusable pair still
// resolve exactly as they did when the column was plaintext.
func resolveAppointmentByCode(ctx context.Context, pool *pgxpool.Pool, code string) (*appointmentCandidate, error) {
	ring, err := fieldRing()
	if err != nil {
		return nil, err
	}
	folded := fieldcrypto.FoldCheckinCode(code)
	candidates := ring.BlindCandidates(fieldcrypto.DomainCheckin, folded)
	rows, err := pool.Query(ctx, `
		SELECT a.id, a.facility_id, f.name, su.name, a.status, a.patient_account_id,
		       a.checkin_code, a.checkin_code_enc, a.patient_phone, a.patient_phone_enc,
		       a.patient_display_name, a.patient_display_name_enc,
		       a.appointment_time, qt.queue_number, qt.formatted_number, qt.status
		FROM appointments a
		JOIN facilities f ON f.id = a.facility_id
		LEFT JOIN service_units su ON su.id = a.service_unit_id
		LEFT JOIN queue_tickets qt ON qt.id = a.queue_ticket_id
		WHERE a.checkin_code_blind = ANY($1)
		   OR (a.checkin_code_blind IS NULL
		       AND translate(upper(a.checkin_code), '01', 'OI') = $2)
		LIMIT 100`, candidates, folded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var exact, foldedMatches []*appointmentCandidate
	for rows.Next() {
		var c appointmentCandidate
		var codePlain, codeEnc, phonePlain, phoneEnc, namePlain, nameEnc *string
		var queueStatus *string
		if err := rows.Scan(&c.ID, &c.FacilityID, &c.FacilityName, &c.ServiceUnitName,
			&c.Status, &c.OwnerAccountID, &codePlain, &codeEnc, &phonePlain, &phoneEnc,
			&namePlain, &nameEnc,
			&c.AppointmentTime, &c.QueueNumber, &c.QueueFormatted, &queueStatus); err != nil {
			return nil, err
		}
		c.QueueStatus = queueStatus
		storedCode, err := decField("appointments", "checkin_code", codeEnc, codePlain)
		if err != nil {
			return nil, err
		}
		c.CheckinCode = storedCode
		storedPhone, err := decField("appointments", "patient_phone", phoneEnc, phonePlain)
		if err != nil {
			return nil, err
		}
		c.PatientPhone = storedPhone
		storedName, err := decField("appointments", "patient_display_name", nameEnc, namePlain)
		if err != nil {
			return nil, err
		}
		c.PatientName = storedName
		if strings.EqualFold(storedCode, code) {
			exact = append(exact, &c)
		} else if fieldcrypto.FoldCheckinCode(storedCode) == folded {
			foldedMatches = append(foldedMatches, &c)
		}
		// A candidate whose decrypted code matches neither exactly nor
		// folded can only be a blind-index collision or a corrupted
		// row; it is ignored here and surfaced by field-encrypt verify.
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) > 1:
		return nil, errAmbiguousCode
	case len(foldedMatches) == 1:
		return foldedMatches[0], nil
	case len(foldedMatches) > 1:
		return nil, errAmbiguousCode
	default:
		// No candidate: either the code is genuinely unknown, or the
		// ring cannot see sealed rows at all (wrong key). Only the
		// first may answer "not found".
		if err := checkBlindKidsCovered(ctx, pool, ring, "appointments", "checkin_code_blind"); err != nil {
			return nil, err
		}
		return nil, pgx.ErrNoRows
	}
}

// upsertPatientByPhone returns the patients row for a canonical phone,
// creating it sealed when absent. First recorded name wins (P-17): an
// existing row is returned untouched. Lookup runs on the blind index
// (any ring key, so a pre-rotation row is found) with a legacy
// plaintext fallback for pre-backfill rows in any historical phone
// spelling. The insert's ON CONFLICT arbitrates same-kid races on the
// partial unique blind index.
func upsertPatientByPhone(ctx context.Context, pool rowQuerier, fullName, canonicalPhone string) (string, error) {
	ring, err := fieldRing()
	if err != nil {
		return "", err
	}
	candidates := ring.BlindCandidates(fieldcrypto.DomainPhone, canonicalPhone)
	// Historical spellings a pre-P-17 / pre-backfill row may carry.
	digits := strings.TrimPrefix(canonicalPhone, "+")
	local := "0" + strings.TrimPrefix(digits, "62")
	var id string
	err = pool.QueryRow(ctx, `
		SELECT id FROM patients
		WHERE phone_blind = ANY($1)
		   OR (phone_blind IS NULL AND phone IN ($2, $3, $4))
		ORDER BY (phone_blind IS NOT NULL) DESC
		LIMIT 1`, candidates, canonicalPhone, digits, local).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// No match: before minting a new patient identity, prove the ring
	// can actually see the sealed rows already stored. Under a wrong
	// key every existing patient would otherwise be duplicated.
	if err := checkBlindKidsCovered(ctx, pool, ring, "patients", "phone_blind"); err != nil {
		return "", err
	}
	nameEnc, err := ring.Encrypt("patients", "full_name", fullName)
	if err != nil {
		return "", err
	}
	phoneEnc, err := ring.Encrypt("patients", "phone", canonicalPhone)
	if err != nil {
		return "", err
	}
	// The legacy fallback insert this replaces wrote a placeholder
	// date_of_birth ('2000-01-01'); keep the same placeholder, sealed,
	// so downstream readers see no behaviour change in this slice.
	dobEnc, err := ring.Encrypt("patients", "date_of_birth", "2000-01-01")
	if err != nil {
		return "", err
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO patients (full_name_enc, phone_enc, phone_blind, date_of_birth_enc)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (phone_blind) WHERE phone_blind IS NOT NULL
		DO UPDATE SET full_name_enc = patients.full_name_enc
		RETURNING id`,
		nameEnc, phoneEnc, ring.Blind(fieldcrypto.DomainPhone, canonicalPhone), dobEnc).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, nil
}
