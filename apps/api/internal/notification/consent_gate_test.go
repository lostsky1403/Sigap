package notification

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// P-18 consent gate (finding #4 L5.2): Enqueue refuses an appointment-
// linked send when the booking consent for that appointment was withdrawn.
// A missing ledger row is grandfathered (pre-P-18 appointments); an
// active consent and a non-appointment send pass through.
// Requires DATABASE_URL; skips when unset (same harness as
// enqueue_db_test.go).
// ---------------------------------------------------------------------------

func TestEnqueue_ConsentWithdrawnRefusesSend(t *testing.T) {
	pool := newNotificationPool(t)
	svc := NewService(pool)
	ctx := context.Background()

	facID := uuid.NewString()
	unitID := uuid.NewString()
	apptID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		 VALUES ($1, 'Gate Fac', 'puskesmas', 'Addr', 'Kec', 'Kab', 'Prov', '000', 'GF')`,
		facID); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name, code, is_active)
		 VALUES ($1, $2, 'Poli Umum', 'PU', true)`, unitID, facID); err != nil {
		t.Fatalf("seed service unit: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO appointments
		   (id, facility_id, service_unit_id, patient_display_name,
		    patient_phone, appointment_time, status, checkin_code)
		 VALUES ($1, $2, $3, 'Gate Patient', '+6281234567890', NOW() + interval '2 days', 'scheduled', 'GATE01')`,
		apptID, facID, unitID); err != nil {
		t.Fatalf("seed appointment: %v", err)
	}

	enqueue := func() error {
		facUUID, err := uuid.Parse(facID)
		if err != nil {
			t.Fatalf("parse facility uuid: %v", err)
		}
		_, err = svc.Enqueue(ctx, EnqueueInput{
			FacilityID:          &facUUID,
			Channel:             ChannelDev,
			TemplateKey:         "appointment.checked_in.confirmation",
			Subject:             "Status Check-in Sigap",
			BodyTemplate:        "Check-in Anda berhasil. Nomor antrean: {queue_number}.",
			TemplateVars:        map[string]string{"queue_number": "FSK-0001"},
			RecipientType:       RecipientPatient,
			RecipientContact:    "+6281234567890",
			RelatedResourceType: "appointment",
			RelatedResourceID:   apptID,
		})
		return err
	}

	// No ledger row yet (pre-P-18 shape): grandfathered, the send goes
	// through.
	if err := enqueue(); err != nil {
		t.Fatalf("enqueue without consent row: %v, want success (grandfathered)", err)
	}

	// Active consent: the send goes through.
	if _, err := pool.Exec(ctx,
		`INSERT INTO patient_consents (appointment_id, patient_phone, purpose, text_version)
		 VALUES ($1, '+6281234567890', 'appointment', 'v1')`, apptID); err != nil {
		t.Fatalf("seed active consent: %v", err)
	}
	if err := enqueue(); err != nil {
		t.Fatalf("enqueue with active consent: %v, want success", err)
	}

	// Withdrawn consent: the send is refused, and nothing lands in the
	// outbox.
	if _, err := pool.Exec(ctx,
		`UPDATE patient_consents SET withdrawn_at = NOW(), withdrawn_via = 'citizen'
		  WHERE appointment_id = $1`, apptID); err != nil {
		t.Fatalf("withdraw consent: %v", err)
	}
	if err := enqueue(); !errors.Is(err, ErrConsentWithdrawn) {
		t.Fatalf("enqueue with withdrawn consent: err=%v, want ErrConsentWithdrawn", err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM notification_outbox WHERE related_resource_id = $1`, apptID).
		Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox rows for appointment=%d, want 2 (the two allowed sends), err=%v", n, err)
	}

	// A non-appointment send is untouched by the gate even with a
	// withdrawn consent in the ledger.
	if _, err := svc.Enqueue(ctx, EnqueueInput{
		Channel:          ChannelDev,
		TemplateKey:      "appointment.booked.confirmation",
		Subject:          "Konfirmasi",
		BodyTemplate:     "Anda terdaftar.",
		RecipientType:    RecipientPatient,
		RecipientContact: "+6281234567890",
	}); err != nil {
		t.Fatalf("non-appointment enqueue: %v, want success", err)
	}
}

// TestEnqueue_ConsentLedgerTableMissing_AllowsSend pins the 42P01 path:
// a database that has not applied migration 0020 has no patient_consents
// table at all, and the gate must treat that exactly like a pre-P-18
// appointment (grandfathered), not fail closed. The migration-0011
// transition test Enqueues against such a schema, and this is the unit
// that says the allow is deliberate, not an accident of the error path.
func TestEnqueue_ConsentLedgerTableMissing_AllowsSend(t *testing.T) {
	pool := newNotificationPool(t)
	svc := NewService(pool)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `DROP TABLE patient_consents`); err != nil {
		t.Fatalf("drop ledger table: %v", err)
	}
	if _, err := svc.Enqueue(ctx, EnqueueInput{
		Channel:             ChannelDev,
		TemplateKey:         "appointment.booked.confirmation",
		Subject:             "Konfirmasi",
		BodyTemplate:        "Anda terdaftar.",
		RecipientType:       RecipientPatient,
		RecipientContact:    "+6281234567890",
		RelatedResourceType: "appointment",
		RelatedResourceID:   uuid.NewString(),
	}); err != nil {
		t.Fatalf("enqueue with no ledger table: %v, want success (grandfathered)", err)
	}
}

// TestEnqueue_ConsentExpiredRefusesSend (Fase 3 slice 5): a consent
// whose expires_at has passed refuses appointment sends with
// ErrConsentExpired; a future expiry and a legacy NULL expiry pass.
func TestEnqueue_ConsentExpiredRefusesSend(t *testing.T) {
	pool := newNotificationPool(t)
	svc := NewService(pool)
	ctx := context.Background()

	facID := uuid.NewString()
	unitID := uuid.NewString()
	apptID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		 VALUES ($1, 'Expiry Fac', 'puskesmas', 'Addr', 'Kec', 'Kab', 'Prov', '000', 'EF')`,
		facID); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name, code, is_active)
		 VALUES ($1, $2, 'Poli Umum', 'PU', true)`, unitID, facID); err != nil {
		t.Fatalf("seed service unit: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO appointments
		   (id, facility_id, service_unit_id, patient_display_name,
		    patient_phone, appointment_time, status, checkin_code)
		 VALUES ($1, $2, $3, 'Expiry Patient', '+6281234567891', NOW() - interval '40 days', 'completed', 'EXP001')`,
		apptID, facID, unitID); err != nil {
		t.Fatalf("seed appointment: %v", err)
	}
	// Legacy-shaped row first: no expiry recorded, send passes.
	if _, err := pool.Exec(ctx,
		`INSERT INTO patient_consents (appointment_id, patient_phone, purpose, text_version)
		 VALUES ($1, '+6281234567891', 'appointment', 'v1')`, apptID); err != nil {
		t.Fatalf("seed legacy consent: %v", err)
	}
	enqueue := func() error {
		facUUID, err := uuid.Parse(facID)
		if err != nil {
			t.Fatalf("parse facility uuid: %v", err)
		}
		_, err = svc.Enqueue(ctx, EnqueueInput{
			FacilityID:          &facUUID,
			Channel:             ChannelDev,
			TemplateKey:         "appointment.checked_in.confirmation",
			Subject:             "Status Check-in Sigap",
			BodyTemplate:        "Check-in Anda berhasil. Nomor antrean: {queue_number}.",
			TemplateVars:        map[string]string{"queue_number": "EF-0001"},
			RecipientType:       RecipientPatient,
			RecipientContact:    "+6281234567891",
			RelatedResourceType: "appointment",
			RelatedResourceID:   apptID,
		})
		return err
	}
	if err := enqueue(); err != nil {
		t.Fatalf("enqueue with legacy NULL expiry: %v, want success", err)
	}
	// Future expiry: passes.
	if _, err := pool.Exec(ctx,
		`UPDATE patient_consents SET expires_at = NOW() + interval '1 day' WHERE appointment_id=$1`, apptID); err != nil {
		t.Fatal(err)
	}
	if err := enqueue(); err != nil {
		t.Fatalf("enqueue with future expiry: %v, want success", err)
	}
	// Past expiry: refused, nothing new lands in the outbox.
	if _, err := pool.Exec(ctx,
		`UPDATE patient_consents SET expires_at = NOW() - interval '1 hour' WHERE appointment_id=$1`, apptID); err != nil {
		t.Fatal(err)
	}
	if err := enqueue(); !errors.Is(err, ErrConsentExpired) {
		t.Fatalf("enqueue with expired consent: err=%v, want ErrConsentExpired", err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM notification_outbox WHERE related_resource_id = $1`, apptID).
		Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox rows for appointment=%d, want 2 (the two allowed sends), err=%v", n, err)
	}
}
