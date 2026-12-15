package notification

import (
	"bytes"
	"context"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

// Fase 3 slice 2: legacy plain-SHA-256 contact hashes are rehashed to
// the keyed form only where the source contact provably survives
// (appointment-linked patient row whose sealed phone hashes, under the
// legacy scheme, to the stored value). Everything else stays legacy
// and is counted, never silently rewritten.
func TestRehashLegacyContactHashes_ProvableOnly(t *testing.T) {
	pool := newNotificationPool(t)
	ctx := context.Background()
	ring := testRing(t)

	var facilityID, unitID, appointmentID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ('Puskesmas Uji', 'puskesmas', 'Jl. Uji 1', 'Uji', 'Kota Uji', 'Jawa Barat', '0215550100', 'UJI')
		RETURNING id`).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO service_units (facility_id, name) VALUES ($1, 'Poli Umum') RETURNING id`,
		facilityID).Scan(&unitID); err != nil {
		t.Fatal(err)
	}
	phoneEnc, err := ring.Encrypt("appointments", "patient_phone", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	nameEnc, err := ring.Encrypt("appointments", "patient_display_name", "Siti Rahayu")
	if err != nil {
		t.Fatal(err)
	}
	codeEnc, err := ring.Encrypt("appointments", "checkin_code", "AB12CD")
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO appointments (facility_id, service_unit_id, appointment_time, status,
		                          patient_display_name_enc, patient_phone_enc, patient_phone_blind,
		                          checkin_code_enc, checkin_code_blind)
		VALUES ($1, $2, NOW() + INTERVAL '1 day', 'scheduled', $3, $4, $5, $6, $7)
		RETURNING id`,
		facilityID, unitID, nameEnc, phoneEnc,
		ring.Blind(fieldcrypto.DomainPhone, "+6281234567890"),
		codeEnc, ring.Blind(fieldcrypto.DomainCheckin, "AB12CD")).Scan(&appointmentID); err != nil {
		t.Fatal(err)
	}

	insertLegacy := func(recipientType, relatedID string, hash []byte) string {
		t.Helper()
		var id string
		err := pool.QueryRow(ctx, `
			INSERT INTO notification_outbox
			    (facility_id, channel, template_key, subject, body_template,
			     recipient_type, recipient_contact_masked, recipient_contact_hash,
			     status, related_resource_type, related_resource_id)
			VALUES ($1, 'dev', 'appointment.booked.confirmation', 'Konfirmasi',
			        'Janji temu Anda berhasil dicatat.', $2, '+62••••7890', $3,
			        'pending', 'appointment', $4)
			RETURNING id`,
			facilityID, recipientType, hash, relatedID).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Provable: legacy hash of the appointment's phone.
	provableID := insertLegacy("patient", appointmentID, legacyHashContact("+6281234567890"))
	// Unprovable: legacy hash of a DIFFERENT number than the source.
	unprovableID := insertLegacy("patient", appointmentID, legacyHashContact("+6289999999999"))
	// No source: staff row.
	staffID := insertLegacy("staff", appointmentID, legacyHashContact("petugas@example.com"))

	report, err := RehashLegacyContactHashes(ctx, pool, ring)
	if err != nil {
		t.Fatal(err)
	}
	if report.Rehashed != 1 || report.LegacyRemaining != 2 {
		t.Fatalf("report = %+v, want rehashed=1 legacy_remaining=2", report)
	}

	var hash []byte
	var kid *string
	if err := pool.QueryRow(ctx,
		`SELECT recipient_contact_hash, recipient_contact_hash_kid FROM notification_outbox WHERE id = $1`,
		provableID).Scan(&hash, &kid); err != nil {
		t.Fatal(err)
	}
	wantHash, wantKID := KeyedHashContact(ring, "+6281234567890")
	if !bytes.Equal(hash, wantHash) || kid == nil || *kid != wantKID {
		t.Fatalf("provable row not keyed: kid=%v", kid)
	}
	for _, id := range []string{unprovableID, staffID} {
		var k *string
		if err := pool.QueryRow(ctx,
			`SELECT recipient_contact_hash_kid FROM notification_outbox WHERE id = $1`, id).Scan(&k); err != nil {
			t.Fatal(err)
		}
		if k != nil {
			t.Fatalf("row %s was rehashed without proof (kid=%s)", id, *k)
		}
	}

	// Idempotent: second run rehashes nothing.
	again, err := RehashLegacyContactHashes(ctx, pool, ring)
	if err != nil {
		t.Fatal(err)
	}
	if again.Rehashed != 0 || again.LegacyRemaining != 2 {
		t.Fatalf("second run = %+v, want rehashed=0 legacy_remaining=2", again)
	}
}
