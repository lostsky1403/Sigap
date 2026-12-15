package fieldcrypto

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Backfill seals legacy plaintext rows in patients, appointments,
// medical_records and patient_consents, then nulls the plaintext — in that order, per row,
// and only after the ciphertext has been decrypted back and compared
// with the plaintext it replaces. The properties an operator relies on
// during the deploy window:
//
//   - Idempotent: a second run finds no plaintext and changes nothing.
//   - Resumable: each row commits on its own, so a crash or a bad row
//     mid-run leaves finished rows finished; re-running continues.
//   - Honest ordering: plaintext is nulled in the same UPDATE that
//     stores the verified ciphertext, never before it. There is no
//     moment where a value exists only as unverified ciphertext.
//   - Fail-closed per row: a row whose existing ciphertext does not
//     decrypt, or decrypts to something other than the plaintext beside
//     it, is reported by id and left untouched; the run stops so the
//     operator investigates instead of sealing over a discrepancy.
//   - No values in output: reports carry counts and row ids only. Key
//     material never touches the database or the report.
//
// With Reencrypt set, rows already sealed under a retired kid are
// re-sealed under the active key and their blind indexes rewritten —
// the second half of a rotation, after which the retired key file may
// be retired for real. Without it, backfill only touches rows that
// still carry plaintext or a missing blind index.
type BackfillOptions struct {
	Reencrypt bool
	BatchSize int
}

// BackfillReport counts what a run did. Safe to print and log.
type BackfillReport struct {
	PatientsSealed       int
	AppointmentsSealed   int
	ConsentsSealed       int
	MedicalRecordsSealed int
	RowsReencrypted      int
	RowsSkipped          int // concurrent change won the row; re-run picks it up
}

// NormalizePhoneID canonicalises an Indonesian phone number to E.164
// (+62...) form. It mirrors handler.normalizePhone (P-17) — the two
// must stay in lock-step, because the blind index is computed over
// this canonical form and lookup canonicalises the same way. It lives
// here as well because the backfill CLI cannot import the handler
// package without dragging the HTTP surface into an operator tool.
func NormalizePhoneID(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", fmt.Errorf("fieldcrypto: empty phone")
	}
	plus := strings.HasPrefix(t, "+")
	if plus {
		t = t[1:]
	}
	if strings.Contains(t, "+") {
		return "", fmt.Errorf("fieldcrypto: phone contains '+' in the middle")
	}
	var digits strings.Builder
	for _, c := range t {
		switch {
		case c >= '0' && c <= '9':
			digits.WriteRune(c)
		case c == ' ' || c == '-' || c == '.' || c == '(' || c == ')':
		default:
			return "", fmt.Errorf("fieldcrypto: phone contains invalid character %q", c)
		}
	}
	d := digits.String()
	if plus {
		if !strings.HasPrefix(d, "62") {
			return "", fmt.Errorf("fieldcrypto: phone is not an Indonesian +62 number")
		}
	} else if rest, ok := strings.CutPrefix(d, "0"); ok {
		d = "62" + rest
	} else if !strings.HasPrefix(d, "62") {
		return "", fmt.Errorf("fieldcrypto: phone is not an Indonesian number")
	}
	if len(d) < 10 || len(d) > 15 {
		return "", fmt.Errorf("fieldcrypto: phone has %d canonical digits, want 10-15", len(d))
	}
	return "+" + d, nil
}

// fieldSpec describes one sealed column pair.
type fieldSpec struct {
	table     string
	column    string // logical column name used in the AAD
	plainCol  string
	encCol    string
	blindCol  string // "" when the field has no blind index
	blindKind string // DomainPhone / DomainCheckin / ""
}

// sealValue returns the envelope to store for one field, given the
// stored plaintext and ciphertext (either may be nil). It verifies
// before it trusts: an existing envelope must decrypt, and must agree
// with the plaintext beside it when both exist.
func (r *Keyring) sealValue(spec fieldSpec, plain, enc *string, reencrypt bool) (newEnc *string, value string, changed bool, err error) {
	switch {
	case enc != nil:
		value, err = r.Decrypt(spec.table, spec.column, *enc)
		if err != nil {
			return nil, "", false, err
		}
		if plain != nil && *plain != value {
			return nil, "", false, fmt.Errorf("fieldcrypto: %s.%s ciphertext decrypts to a different value than the plaintext beside it; refusing to seal over the discrepancy", spec.table, spec.column)
		}
		if reencrypt && !strings.HasPrefix(*enc, EnvelopePrefix+"."+r.ActiveKID()+".") {
			sealed, err := r.Encrypt(spec.table, spec.column, value)
			if err != nil {
				return nil, "", false, err
			}
			if back, err := r.Decrypt(spec.table, spec.column, sealed); err != nil || back != value {
				return nil, "", false, fmt.Errorf("fieldcrypto: re-encryption verify failed for %s.%s", spec.table, spec.column)
			}
			return &sealed, value, true, nil
		}
		return enc, value, plain != nil, nil
	case plain != nil:
		sealed, err := r.Encrypt(spec.table, spec.column, *plain)
		if err != nil {
			return nil, "", false, err
		}
		back, err := r.Decrypt(spec.table, spec.column, sealed)
		if err != nil || back != *plain {
			return nil, "", false, fmt.Errorf("fieldcrypto: seal verify failed for %s.%s; plaintext left untouched", spec.table, spec.column)
		}
		return &sealed, *plain, true, nil
	default:
		return nil, "", false, nil
	}
}

// blindFor computes the blind index to store for a sealed field value.
func (r *Keyring) blindFor(spec fieldSpec, value string) (string, error) {
	switch spec.blindKind {
	case DomainPhone:
		canonical, err := NormalizePhoneID(value)
		if err != nil {
			return "", err
		}
		return r.Blind(DomainPhone, canonical), nil
	case DomainCheckin:
		return r.Blind(DomainCheckin, FoldCheckinCode(value)), nil
	default:
		return "", nil
	}
}

type tableSpec struct {
	table  string
	fields []fieldSpec
	// needsWork is the WHERE fragment selecting rows backfill must
	// visit (plaintext present, or a required blind index missing).
	// With Reencrypt every row is visited instead.
	needsWork string
}

var backfillTables = []tableSpec{
	{
		table: "patients",
		fields: []fieldSpec{
			{table: "patients", column: "full_name", plainCol: "full_name", encCol: "full_name_enc"},
			{table: "patients", column: "phone", plainCol: "phone", encCol: "phone_enc", blindCol: "phone_blind", blindKind: DomainPhone},
			{table: "patients", column: "gender", plainCol: "gender", encCol: "gender_enc"},
			{table: "patients", column: "date_of_birth", plainCol: "date_of_birth", encCol: "date_of_birth_enc"},
		},
		needsWork: "full_name IS NOT NULL OR phone IS NOT NULL OR gender IS NOT NULL OR date_of_birth IS NOT NULL OR phone_blind IS NULL",
	},
	{
		table: "appointments",
		fields: []fieldSpec{
			{table: "appointments", column: "patient_display_name", plainCol: "patient_display_name", encCol: "patient_display_name_enc"},
			{table: "appointments", column: "patient_phone", plainCol: "patient_phone", encCol: "patient_phone_enc", blindCol: "patient_phone_blind", blindKind: DomainPhone},
			{table: "appointments", column: "checkin_code", plainCol: "checkin_code", encCol: "checkin_code_enc", blindCol: "checkin_code_blind", blindKind: DomainCheckin},
			{table: "appointments", column: "notes", plainCol: "notes", encCol: "notes_enc"},
		},
		needsWork: "patient_display_name IS NOT NULL OR patient_phone IS NOT NULL OR checkin_code IS NOT NULL OR notes IS NOT NULL OR patient_phone_blind IS NULL OR checkin_code_blind IS NULL",
	},
	{
		table: "medical_records",
		fields: []fieldSpec{
			{table: "medical_records", column: "patient_phone", plainCol: "patient_phone", encCol: "patient_phone_enc", blindCol: "patient_phone_blind", blindKind: DomainPhone},
		},
		needsWork: "patient_phone IS NOT NULL OR patient_phone_blind IS NULL",
	},
	{
		table: "patient_consents",
		fields: []fieldSpec{
			{table: "patient_consents", column: "patient_phone", plainCol: "patient_phone", encCol: "patient_phone_enc", blindCol: "patient_phone_blind", blindKind: DomainPhone},
		},
		needsWork: "patient_phone IS NOT NULL OR patient_phone_blind IS NULL",
	},
}

// Backfill runs the seal-and-null pass over the four tables.
func (r *Keyring) Backfill(ctx context.Context, pool *pgxpool.Pool, opts BackfillOptions) (BackfillReport, error) {
	var report BackfillReport
	batch := opts.BatchSize
	if batch <= 0 {
		batch = 500
	}
	for _, ts := range backfillTables {
		sealed, reencrypted, skipped, err := r.backfillTable(ctx, pool, ts, opts.Reencrypt, batch)
		if err != nil {
			return report, err
		}
		switch ts.table {
		case "patients":
			report.PatientsSealed = sealed
		case "appointments":
			report.AppointmentsSealed = sealed
		case "patient_consents":
			report.ConsentsSealed = sealed
		case "medical_records":
			report.MedicalRecordsSealed = sealed
		}
		report.RowsReencrypted += reencrypted
		report.RowsSkipped += skipped
	}
	if opts.Reencrypt {
		// Rotation must cover external_identifiers too (0027), or
		// identifiers sealed under the retired kid would be stranded
		// when that key file is retired for real.
		n, err := r.reencryptExternalIdentifiers(ctx, pool)
		if err != nil {
			return report, err
		}
		report.RowsReencrypted += n
	}
	return report, nil
}

func (r *Keyring) backfillTable(ctx context.Context, pool *pgxpool.Pool, ts tableSpec, reencrypt bool, batch int) (sealed, reencrypted, skipped int, err error) {
	cols := []string{"id::text"}
	for _, f := range ts.fields {
		cols = append(cols, f.plainCol, f.encCol)
		if f.blindCol != "" {
			cols = append(cols, f.blindCol)
		}
	}
	where := ts.needsWork
	if reencrypt {
		where = "TRUE"
	}
	// Keyset pagination on id: rows leave the needs-work set as they
	// are sealed, so OFFSET would skip rows; id > last is stable
	// whether or not a row changed.
	lastID := "00000000-0000-0000-0000-000000000000"
	for {
		query := fmt.Sprintf("SELECT %s FROM %s WHERE (%s) AND id > $1::uuid ORDER BY id LIMIT $2",
			strings.Join(cols, ", "), ts.table, where)
		rows, err := pool.Query(ctx, query, lastID, batch)
		if err != nil {
			return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill scan %s: %w", ts.table, err)
		}
		type rowData struct {
			id    string
			plain []*string
			enc   []*string
			blind []*string
		}
		var batchRows []rowData
		for rows.Next() {
			rd := rowData{
				plain: make([]*string, len(ts.fields)),
				enc:   make([]*string, len(ts.fields)),
				blind: make([]*string, len(ts.fields)),
			}
			dest := []any{&rd.id}
			for i, f := range ts.fields {
				dest = append(dest, &rd.plain[i], &rd.enc[i])
				if f.blindCol != "" {
					dest = append(dest, &rd.blind[i])
				}
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill scan %s row: %w", ts.table, err)
			}
			batchRows = append(batchRows, rd)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill scan %s: %w", ts.table, err)
		}
		rows.Close()
		if len(batchRows) == 0 {
			return sealed, reencrypted, skipped, nil
		}

		for _, rd := range batchRows {
			lastID = rd.id
			sets := []string{}
			args := []any{}
			guards := []string{}
			rowChanged := false
			rowReencrypted := false
			for i, f := range ts.fields {
				newEnc, value, changed, err := r.sealValue(f, rd.plain[i], rd.enc[i], reencrypt)
				if err != nil {
					return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill %s row %s: %w", ts.table, rd.id, err)
				}
				if newEnc != nil && (rd.enc[i] == nil || *newEnc != *rd.enc[i]) {
					args = append(args, *newEnc)
					sets = append(sets, fmt.Sprintf("%s = $%d", f.encCol, len(args)))
					rowChanged = true
					if rd.enc[i] != nil {
						rowReencrypted = true
					}
				}
				if rd.plain[i] != nil {
					// Plaintext is nulled only now: the ciphertext
					// above has been decrypted and compared.
					sets = append(sets, f.plainCol+" = NULL")
					rowChanged = true
				}
				if f.blindCol != "" && newEnc != nil {
					blind, err := r.blindFor(f, value)
					if err != nil {
						return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill %s row %s: %w", ts.table, rd.id, err)
					}
					if rd.blind[i] == nil || *rd.blind[i] != blind {
						// Only rewrite the blind index when it is
						// missing, or when reencrypting (rotation).
						// A blind under a retired kid is still found
						// via candidates; rewriting it outside a
						// rotation would churn the unique index.
						if rd.blind[i] == nil || reencrypt {
							args = append(args, blind)
							sets = append(sets, fmt.Sprintf("%s = $%d", f.blindCol, len(args)))
							rowChanged = true
						}
					}
				}
				// Optimistic guard: only update the row as read.
				args = append(args, rd.plain[i])
				guards = append(guards, fmt.Sprintf("%s IS NOT DISTINCT FROM $%d", f.plainCol, len(args)))
				args = append(args, rd.enc[i])
				guards = append(guards, fmt.Sprintf("%s IS NOT DISTINCT FROM $%d", f.encCol, len(args)))
				_ = changed
			}
			if !rowChanged {
				continue
			}
			args = append(args, rd.id)
			update := fmt.Sprintf("UPDATE %s SET %s WHERE id = $%d::uuid AND %s",
				ts.table, strings.Join(sets, ", "), len(args), strings.Join(guards, " AND "))
			ct, err := pool.Exec(ctx, update, args...)
			if err != nil {
				return sealed, reencrypted, skipped, fmt.Errorf("fieldcrypto: backfill update %s row %s: %w", ts.table, rd.id, err)
			}
			if ct.RowsAffected() == 0 {
				skipped++
				continue
			}
			sealed++
			if rowReencrypted {
				reencrypted++
			}
		}
	}
}

// VerifyReport is the post-backfill proof an operator records before
// starting the new API. Counts only, never values.
type VerifyReport struct {
	PlaintextRemaining map[string]int // "table.column" -> non-null count
	Undecryptable      int            // envelopes that fail to open
	BlindMismatch      int            // blind index not among candidates for its value
	RowsChecked        int
	// LegacyNotifyHashes counts notification_outbox rows whose contact
	// hash is still plain SHA-256 (recipient_contact_hash_kid IS NULL,
	// Fase 3 slice 2). Reported, never blocking: the raw contact was
	// never stored, so a row without a surviving source cannot be
	// rehashed by any tool — blocking the deploy on it would brick the
	// upgrade without making those rows safer. The count is the honest
	// residual exposure; it only falls when rows are rehashed from a
	// source or deleted.
	LegacyNotifyHashes int
	// Identity is the patient_id link state (Fase 3 slice 3, 0026):
	// linked / ambiguous / no-match / no-blind per table, plus
	// duplicate patient blind indexes. Reported, never blocking, for
	// the same reason as LegacyNotifyHashes: an ambiguous or
	// no-match row legitimately stays patient_id NULL, and blocking
	// the deploy on it would brick the upgrade without linking
	// anything. OK() deliberately ignores it.
	Identity IdentityCounts
	// ExternalIdentifiers is the external_identifiers state (Fase 3
	// slice 4, 0027): counts by system/status, expected all zero
	// until SATUSEHAT onboarding. The rows themselves ARE blocking
	// when undecryptable or blind-mismatched (counted in
	// Undecryptable/BlindMismatch like every sealed field); the
	// counts alone never block.
	ExternalIdentifiers ExternalIdentifierCounts
	// ConsentLegacy is the patient_consents residue (slice 5):
	// pre-0027 rows with text_hash/expires_at NULL, declared legacy
	// and never reconstructed. Reported, never blocking.
	ConsentLegacy ConsentLegacyCounts
}

// OK reports whether the database is safe to serve with the new API:
// no plaintext left, every envelope opens, every blind index matches.
func (v VerifyReport) OK() bool {
	if v.Undecryptable != 0 || v.BlindMismatch != 0 {
		return false
	}
	for _, n := range v.PlaintextRemaining {
		if n != 0 {
			return false
		}
	}
	return true
}

// Verify checks every sealed row: plaintext counts, decryptability of
// every envelope, and blind-index agreement (the stored index must be
// one of the ring's candidates for the decrypted value — a retired-kid
// index passes, a wrong one does not).
func (r *Keyring) Verify(ctx context.Context, pool *pgxpool.Pool) (VerifyReport, error) {
	report := VerifyReport{PlaintextRemaining: map[string]int{}}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM notification_outbox WHERE recipient_contact_hash_kid IS NULL`,
	).Scan(&report.LegacyNotifyHashes); err != nil {
		return report, fmt.Errorf("fieldcrypto: verify legacy notify hash count: %w", err)
	}
	identity, err := CountIdentityLinks(ctx, pool)
	if err != nil {
		return report, err
	}
	report.Identity = identity
	ext, con, err := countExternalAndConsent(ctx, pool)
	if err != nil {
		return report, err
	}
	report.ExternalIdentifiers = ext
	report.ConsentLegacy = con
	extChecked, err := r.verifyExternalIdentifiers(ctx, pool, &report)
	if err != nil {
		return report, err
	}
	report.RowsChecked += extChecked
	for _, ts := range backfillTables {
		for _, f := range ts.fields {
			var n int
			q := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s IS NOT NULL", ts.table, f.plainCol)
			if err := pool.QueryRow(ctx, q).Scan(&n); err != nil {
				return report, fmt.Errorf("fieldcrypto: verify count %s.%s: %w", ts.table, f.plainCol, err)
			}
			report.PlaintextRemaining[ts.table+"."+f.plainCol] = n
		}
		cols := []string{"id::text"}
		for _, f := range ts.fields {
			cols = append(cols, f.encCol)
			if f.blindCol != "" {
				cols = append(cols, f.blindCol)
			}
		}
		rows, err := pool.Query(ctx, fmt.Sprintf("SELECT %s FROM %s", strings.Join(cols, ", "), ts.table))
		if err != nil {
			return report, fmt.Errorf("fieldcrypto: verify scan %s: %w", ts.table, err)
		}
		for rows.Next() {
			var id string
			encs := make([]*string, len(ts.fields))
			blinds := make([]*string, len(ts.fields))
			dest := []any{&id}
			for i, f := range ts.fields {
				dest = append(dest, &encs[i])
				if f.blindCol != "" {
					dest = append(dest, &blinds[i])
				}
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return report, fmt.Errorf("fieldcrypto: verify scan %s row: %w", ts.table, err)
			}
			report.RowsChecked++
			for i, f := range ts.fields {
				if encs[i] == nil {
					continue
				}
				value, err := r.Decrypt(f.table, f.column, *encs[i])
				if err != nil {
					report.Undecryptable++
					continue
				}
				if f.blindCol != "" {
					if blinds[i] == nil {
						report.BlindMismatch++
						continue
					}
					normalised := value
					if f.blindKind == DomainPhone {
						canonical, err := NormalizePhoneID(value)
						if err != nil {
							report.BlindMismatch++
							continue
						}
						normalised = canonical
					} else if f.blindKind == DomainCheckin {
						normalised = FoldCheckinCode(value)
					}
					found := false
					for _, cand := range r.BlindCandidates(f.blindKind, normalised) {
						if cand == *blinds[i] {
							found = true
							break
						}
					}
					if !found {
						report.BlindMismatch++
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return report, fmt.Errorf("fieldcrypto: verify scan %s: %w", ts.table, err)
		}
		rows.Close()
	}
	return report, nil
}
