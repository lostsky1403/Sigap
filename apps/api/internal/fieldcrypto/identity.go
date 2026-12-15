package fieldcrypto

// Fase 3 slice 3: patient identity unification (migration 0026).
//
// appointments, medical_records and patient_consents carry a real
// patient_id FK to patients(id). New writes fill it at creation; this
// file is the legacy side: linking rows written before 0026, and
// counting what remains unlinked for the verify report.
//
// The linking rule is deliberately narrow: a row is linked only when
// its phone blind index (0024/0025, domain "phone", the same index
// space as patients.phone_blind) matches EXACTLY ONE patients row.
//   - Zero matches (the person never checked in or walked in, so no
//     patients row was ever minted for that number): the row stays
//     patient_id NULL. Minting a patient here from a sealed name
//     would fabricate an identity record the person never created
//     through a visit; a later booking/check-in/claim creates and
//     links it through the normal write paths.
//   - More than one match: impossible while uq_patients_phone_blind
//     holds, but handled anyway — the rows stay NULL and are counted
//     as ambiguous. Guessing which of two same-number patients a
//     visit belongs to is how one person's history lands on another
//     person's record; resolving duplicates is an explicit operator
//     procedure (docs/operations/field-encryption.md), never this
//     tool's silent choice.
//   - No blind index (pre-seal row): stays NULL, counted separately.
//     The seal backfill runs before linking in the same CLI run, so
//     this bucket should be empty after a full backfill; a non-empty
//     count means sealing did not reach those rows.
//
// Linking needs no field key: it compares blind indexes already in
// the database and never decrypts anything. Reports carry counts
// only, never values or phone numbers.
//
// Each table links in ONE atomic UPDATE ... WHERE patient_id IS
// NULL: a crash rolls that table back whole, finished tables stay
// finished, and a re-run links only what is still NULL — idempotent
// and resumable by construction. Rows already linked are never
// re-pointed, even if a duplicate patient appears later; re-pointing
// history is the operator merge procedure, not a backfill side
// effect.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// identityTable names one table carrying patient_id + a phone blind
// index. Internal constants, never request input.
type identityTable struct {
	table    string
	blindCol string
}

var identityTables = []identityTable{
	{"appointments", "patient_phone_blind"},
	{"medical_records", "patient_phone_blind"},
	{"patient_consents", "patient_phone_blind"},
}

// TableLinkCounts is the link state of one table. Unlinked rows are
// split by WHY they are unlinked, because each reason has a different
// operator action: Ambiguous needs the duplicate-merge procedure,
// NoMatch resolves itself when the person next books/checks in (or
// stays NULL honestly), NoBlind means the seal backfill has not
// reached the row.
type TableLinkCounts struct {
	Linked    int // patient_id NOT NULL
	Linkable  int // NULL, blind matches exactly 1 patient (backfill will link)
	Ambiguous int // NULL, blind matches >1 patient
	NoMatch   int // NULL, blind matches 0 patients
	NoBlind   int // NULL, no blind index stored
}

// Unlinked is the total still-NULL count.
func (c TableLinkCounts) Unlinked() int { return c.Linkable + c.Ambiguous + c.NoMatch + c.NoBlind }

// IdentityCounts is the whole-database link state verify reports.
// Reported, never blocking: ambiguous/no-match rows legitimately stay
// NULL, so blocking the deploy on them would brick the upgrade
// without making any row safer — the same posture as
// LegacyNotifyHashes.
type IdentityCounts struct {
	Appointments   TableLinkCounts
	MedicalRecords TableLinkCounts
	Consents       TableLinkCounts
	// DuplicatePatientBlinds counts phone blind indexes held by more
	// than one patients row. uq_patients_phone_blind makes this zero
	// by construction; a non-zero count means the index was dropped
	// or bypassed and duplicates need the operator merge procedure.
	DuplicatePatientBlinds int
}

// IdentityLinkReport is what one LinkPatients run did, plus the link
// state it left behind.
type IdentityLinkReport struct {
	AppointmentsLinked   int
	MedicalRecordsLinked int
	ConsentsLinked       int
	After                IdentityCounts
}

func tableLinkCounts(ctx context.Context, pool *pgxpool.Pool, t identityTable) (TableLinkCounts, error) {
	var c TableLinkCounts
	q := fmt.Sprintf(`
		SELECT
		  count(*) FILTER (WHERE patient_id IS NOT NULL),
		  count(*) FILTER (WHERE patient_id IS NULL AND %[1]s IS NOT NULL
		    AND (SELECT count(*) FROM patients p WHERE p.phone_blind = %[2]s.%[1]s) = 1),
		  count(*) FILTER (WHERE patient_id IS NULL AND %[1]s IS NOT NULL
		    AND (SELECT count(*) FROM patients p WHERE p.phone_blind = %[2]s.%[1]s) > 1),
		  count(*) FILTER (WHERE patient_id IS NULL AND %[1]s IS NOT NULL
		    AND (SELECT count(*) FROM patients p WHERE p.phone_blind = %[2]s.%[1]s) = 0),
		  count(*) FILTER (WHERE patient_id IS NULL AND %[1]s IS NULL)
		FROM %[2]s`, t.blindCol, t.table)
	if err := pool.QueryRow(ctx, q).Scan(&c.Linked, &c.Linkable, &c.Ambiguous, &c.NoMatch, &c.NoBlind); err != nil {
		return c, fmt.Errorf("fieldcrypto: identity counts %s: %w", t.table, err)
	}
	return c, nil
}

// CountIdentityLinks reports the current link state without changing
// anything (verify mode).
func CountIdentityLinks(ctx context.Context, pool *pgxpool.Pool) (IdentityCounts, error) {
	var out IdentityCounts
	counts := make([]TableLinkCounts, len(identityTables))
	for i, t := range identityTables {
		c, err := tableLinkCounts(ctx, pool, t)
		if err != nil {
			return out, err
		}
		counts[i] = c
	}
	out.Appointments, out.MedicalRecords, out.Consents = counts[0], counts[1], counts[2]
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM (
		  SELECT phone_blind FROM patients
		  WHERE phone_blind IS NOT NULL
		  GROUP BY phone_blind HAVING count(*) > 1
		) d`).Scan(&out.DuplicatePatientBlinds); err != nil {
		return out, fmt.Errorf("fieldcrypto: duplicate patient blind count: %w", err)
	}
	return out, nil
}

// LinkPatients links every still-NULL row whose phone blind index
// matches exactly one patients row, per table, and reports what it
// did plus the state left behind. Idempotent: a second run links 0.
func LinkPatients(ctx context.Context, pool *pgxpool.Pool) (IdentityLinkReport, error) {
	var report IdentityLinkReport
	linked := make([]int, len(identityTables))
	for i, t := range identityTables {
		q := fmt.Sprintf(`
			UPDATE %[1]s a
			SET patient_id = p.id
			FROM patients p
			WHERE a.patient_id IS NULL
			  AND a.%[2]s IS NOT NULL
			  AND p.phone_blind = a.%[2]s
			  AND (SELECT count(*) FROM patients p2 WHERE p2.phone_blind = a.%[2]s) = 1`,
			t.table, t.blindCol)
		ct, err := pool.Exec(ctx, q)
		if err != nil {
			return report, fmt.Errorf("fieldcrypto: link %s: %w", t.table, err)
		}
		linked[i] = int(ct.RowsAffected())
	}
	report.AppointmentsLinked, report.MedicalRecordsLinked, report.ConsentsLinked = linked[0], linked[1], linked[2]
	after, err := CountIdentityLinks(ctx, pool)
	if err != nil {
		return report, err
	}
	report.After = after
	return report, nil
}
