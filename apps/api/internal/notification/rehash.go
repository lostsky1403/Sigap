package notification

import (
	"bytes"
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

// RehashReport counts what a legacy-hash rehash run did. Safe to print:
// counts only, never contacts or hashes.
type RehashReport struct {
	Rehashed        int // legacy rows replaced with the keyed hash
	LegacyRemaining int // legacy rows with no provable source, left as-is
}

// RehashLegacyContactHashes upgrades pre-slice-2 notification_outbox
// rows whose recipient_contact_hash is still plain SHA-256
// (recipient_contact_hash_kid IS NULL) to the keyed HMAC form — but
// only where a source contact survives AND provably belongs to the
// row:
//
//   - the row is a patient notification linked to an appointment
//     (related_resource_type='appointment'), the only shape the
//     booking callers enqueue, and
//   - that appointment's sealed phone decrypts under the ring, and
//   - the legacy plain SHA-256 of that phone equals the stored hash.
//
// The equality proof is the point: without it, rehashing would bind a
// row to a contact it may never have had. Rows failing any step are
// counted and left untouched — the raw contact was never stored, so
// no tool can rehash them; they stay guessable until deleted, which
// the operations doc states plainly. Idempotent and resumable: each
// row updates on its own, guarded on the hash as read.
func RehashLegacyContactHashes(ctx context.Context, pool *pgxpool.Pool, ring *fieldcrypto.Keyring) (RehashReport, error) {
	var report RehashReport
	rows, err := pool.Query(ctx, `
		SELECT o.id::text, o.recipient_contact_hash, a.patient_phone_enc, a.patient_phone
		FROM notification_outbox o
		LEFT JOIN appointments a
		  ON o.related_resource_type = 'appointment'
		 AND o.related_resource_id = a.id
		WHERE o.recipient_contact_hash_kid IS NULL
		  AND o.recipient_type = 'patient'
		ORDER BY o.id`)
	if err != nil {
		return report, fmt.Errorf("notification: rehash scan: %w", err)
	}
	type candidate struct {
		id         string
		hash       []byte
		phoneEnc   *string
		phonePlain *string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.hash, &c.phoneEnc, &c.phonePlain); err != nil {
			rows.Close()
			return report, fmt.Errorf("notification: rehash scan row: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return report, fmt.Errorf("notification: rehash scan: %w", err)
	}
	rows.Close()

	for _, c := range candidates {
		phone := ""
		switch {
		case c.phoneEnc != nil:
			plain, err := ring.Decrypt("appointments", "patient_phone", *c.phoneEnc)
			if err != nil {
				// Undecryptable source: leave the row legacy and
				// count it; the field-encrypt verify surface reports
				// the envelope problem itself.
				report.LegacyRemaining++
				continue
			}
			phone = plain
		case c.phonePlain != nil:
			phone = *c.phonePlain
		default:
			report.LegacyRemaining++
			continue
		}
		if !bytes.Equal(legacyHashContact(phone), c.hash) {
			report.LegacyRemaining++
			continue
		}
		keyed, kid := KeyedHashContact(ring, phone)
		ct, err := pool.Exec(ctx, `
			UPDATE notification_outbox
			SET recipient_contact_hash = $1, recipient_contact_hash_kid = $2
			WHERE id = $3::uuid
			  AND recipient_contact_hash_kid IS NULL
			  AND recipient_contact_hash = $4`,
			keyed, kid, c.id, c.hash)
		if err != nil {
			return report, fmt.Errorf("notification: rehash update row %s: %w", c.id, err)
		}
		if ct.RowsAffected() == 0 {
			report.LegacyRemaining++
			continue
		}
		report.Rehashed++
	}

	// Legacy rows outside the patient/appointment shape (staff email,
	// unlinked rows) have no source by construction; count them so the
	// report is the whole residual, not just the attempted subset.
	var other int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_outbox
		WHERE recipient_contact_hash_kid IS NULL
		  AND recipient_type <> 'patient'`).Scan(&other); err != nil {
		return report, fmt.Errorf("notification: rehash legacy count: %w", err)
	}
	report.LegacyRemaining += other
	return report, nil
}
