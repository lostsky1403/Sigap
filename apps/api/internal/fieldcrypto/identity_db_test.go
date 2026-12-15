package fieldcrypto

// DB-backed patient-identity linking tests (Fase 3 slice 3, 0026).
// Same harness as the backfill DB tests: own database from
// DATABASE_URL, skip when unset; CI always sets it.

import (
	"context"
	"testing"
)

// TestLinkPatients_ExactOneMatchLinksAllTables: the legacy seed rows
// (patient + appointment + consent + medical record, one phone) seal
// via the normal backfill, then link to the one matching patient.
// A second run links nothing (idempotent) and verify counts agree.
func TestLinkPatients_ExactOneMatchLinksAllTables(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	patientID, appointmentID := seedLegacyRows(t, pool)

	master, _ := GenerateMasterKey()
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Backfill(ctx, pool, BackfillOptions{}); err != nil {
		t.Fatal(err)
	}

	// Before linking: everything unlinked but linkable (exactly one
	// blind match each), so verify-before-backfill shows the work
	// the linker will do instead of under-reporting unlinked rows.
	before, err := CountIdentityLinks(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if before.Appointments.Linked != 0 || before.Appointments.Linkable != 1 ||
		before.MedicalRecords.Linkable != 1 || before.Consents.Linkable != 1 {
		t.Fatalf("before counts = %+v, want 0 linked / 1 linkable per table", before)
	}

	report, err := LinkPatients(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if report.AppointmentsLinked != 1 || report.MedicalRecordsLinked != 1 || report.ConsentsLinked != 1 {
		t.Fatalf("link report = %+v, want 1/1/1 newly linked", report)
	}
	if report.After.Appointments.Linked != 1 || report.After.MedicalRecords.Linked != 1 || report.After.Consents.Linked != 1 {
		t.Fatalf("after counts = %+v, want 1/1/1 linked", report.After)
	}
	if report.After.DuplicatePatientBlinds != 0 {
		t.Fatalf("duplicate blinds = %d, want 0", report.After.DuplicatePatientBlinds)
	}

	var apptPatient, consentPatient, medicalPatient *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, appointmentID).Scan(&apptPatient); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM patient_consents WHERE appointment_id=$1`, appointmentID).Scan(&consentPatient); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM medical_records LIMIT 1`).Scan(&medicalPatient); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]*string{"appointment": apptPatient, "consent": consentPatient, "medical": medicalPatient} {
		if got == nil || *got != patientID {
			t.Fatalf("%s patient_id = %v, want %s", name, got, patientID)
		}
	}

	// Idempotent: second run links nothing, counts unchanged.
	again, err := LinkPatients(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if again.AppointmentsLinked != 0 || again.MedicalRecordsLinked != 0 || again.ConsentsLinked != 0 {
		t.Fatalf("second link run = %+v, want 0 newly linked", again)
	}

	// Verify carries the same counts and stays OK (identity is
	// reported, never blocking).
	verify, err := ring.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !verify.OK() {
		t.Fatalf("verify not OK after seal+link: %+v", verify)
	}
	if verify.Identity.Appointments.Linked != 1 {
		t.Fatalf("verify identity = %+v, want appointment linked", verify.Identity)
	}
}

// TestLinkPatients_NoMatchStaysNull: a booking whose phone has no
// patients row (never checked in / walked in) is NOT guessed onto
// anyone and no patient is minted by the linker; it stays NULL and
// is counted as no-match in every table it appears in.
func TestLinkPatients_NoMatchStaysNull(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	seedLegacyRows(t, pool) // facility/unit + one matched patient set

	var facilityID, unitID string
	if err := pool.QueryRow(ctx, `SELECT id FROM facilities LIMIT 1`).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM service_units LIMIT 1`).Scan(&unitID); err != nil {
		t.Fatal(err)
	}
	var orphanAppt string
	if err := pool.QueryRow(ctx, `
		INSERT INTO appointments (facility_id, service_unit_id, appointment_time, status,
		                          patient_display_name, patient_phone, checkin_code)
		VALUES ($1, $2, NOW() + INTERVAL '2 days', 'scheduled',
		        'Budi Belum Terdaftar', '+6281299998888', 'ZZ99YY')
		RETURNING id`, facilityID, unitID).Scan(&orphanAppt); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO patient_consents (appointment_id, patient_phone, purpose, text_version)
		VALUES ($1, '+6281299998888', 'appointment', 'v1')`, orphanAppt); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO medical_records (patient_phone, facility_id, queue_number, formatted_number, signature)
		VALUES ('+6281299998888', $1, 8, 'UJI-0008', 'deadbeef')`, facilityID); err != nil {
		t.Fatal(err)
	}

	master, _ := GenerateMasterKey()
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Backfill(ctx, pool, BackfillOptions{}); err != nil {
		t.Fatal(err)
	}
	report, err := LinkPatients(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	// Only the matched seed set links; the orphan set does not.
	if report.AppointmentsLinked != 1 || report.MedicalRecordsLinked != 1 || report.ConsentsLinked != 1 {
		t.Fatalf("link report = %+v, want only the matched set linked", report)
	}
	if report.After.Appointments.NoMatch != 1 || report.After.MedicalRecords.NoMatch != 1 || report.After.Consents.NoMatch != 1 {
		t.Fatalf("after counts = %+v, want 1 no-match per table", report.After)
	}
	var orphanPatient *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, orphanAppt).Scan(&orphanPatient); err != nil {
		t.Fatal(err)
	}
	if orphanPatient != nil {
		t.Fatalf("orphan appointment patient_id = %s, want NULL (never guessed)", *orphanPatient)
	}
	// The linker minted no patient for the orphan phone.
	var patients int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM patients`).Scan(&patients); err != nil {
		t.Fatal(err)
	}
	if patients != 1 {
		t.Fatalf("patients = %d, want 1 (linker must not mint identities)", patients)
	}
}

// TestLinkPatients_AmbiguousStaysNull: two patients sharing one blind
// index should be impossible (uq_patients_phone_blind) — drop the
// index to prove the linker still refuses to guess: rows matching
// the duplicated blind stay NULL, count as ambiguous, and the
// duplicate itself is reported. An already-linked row is never
// re-pointed when a duplicate appears afterwards.
func TestLinkPatients_AmbiguousStaysNull(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	patientID, appointmentID := seedLegacyRows(t, pool)

	master, _ := GenerateMasterKey()
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Backfill(ctx, pool, BackfillOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := LinkPatients(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Manufacture the duplicate the unique index normally forbids:
	// a second patients row with the seed patient's blind index.
	if _, err := pool.Exec(ctx, `DROP INDEX uq_patients_phone_blind`); err != nil {
		t.Fatal(err)
	}
	nameEnc, err := ring.Encrypt("patients", "full_name", "Siti Kembar")
	if err != nil {
		t.Fatal(err)
	}
	phoneEnc, err := ring.Encrypt("patients", "phone", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO patients (full_name_enc, phone_enc, phone_blind)
		SELECT $1, $2, phone_blind FROM patients WHERE id = $3`,
		nameEnc, phoneEnc, patientID); err != nil {
		t.Fatal(err)
	}
	// A fresh unlinked appointment for the now-duplicated phone.
	var facilityID, unitID string
	if err := pool.QueryRow(ctx, `SELECT id FROM facilities LIMIT 1`).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM service_units LIMIT 1`).Scan(&unitID); err != nil {
		t.Fatal(err)
	}
	blind := ring.Blind(DomainPhone, "+6281234567890")
	apptNameEnc, err := ring.Encrypt("appointments", "patient_display_name", "Siti Rahayu")
	if err != nil {
		t.Fatal(err)
	}
	apptPhoneEnc, err := ring.Encrypt("appointments", "patient_phone", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	codeEnc, err := ring.Encrypt("appointments", "checkin_code", "CD34EF")
	if err != nil {
		t.Fatal(err)
	}
	var dupAppt string
	if err := pool.QueryRow(ctx, `
		INSERT INTO appointments (facility_id, service_unit_id, appointment_time, status,
		                          patient_display_name_enc, patient_phone_enc, patient_phone_blind,
		                          checkin_code_enc, checkin_code_blind)
		VALUES ($1, $2, NOW() + INTERVAL '3 days', 'scheduled', $3, $4, $5, $6, $7)
		RETURNING id`,
		facilityID, unitID, apptNameEnc, apptPhoneEnc, blind, codeEnc,
		ring.Blind(DomainCheckin, FoldCheckinCode("CD34EF"))).Scan(&dupAppt); err != nil {
		t.Fatal(err)
	}

	report, err := LinkPatients(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if report.AppointmentsLinked != 0 {
		t.Fatalf("ambiguous run linked %d appointments, want 0", report.AppointmentsLinked)
	}
	if report.After.Appointments.Ambiguous != 1 {
		t.Fatalf("after counts = %+v, want 1 ambiguous appointment", report.After)
	}
	if report.After.DuplicatePatientBlinds != 1 {
		t.Fatalf("duplicate blinds = %d, want 1", report.After.DuplicatePatientBlinds)
	}
	var dupPatient, seedPatient *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, dupAppt).Scan(&dupPatient); err != nil {
		t.Fatal(err)
	}
	if dupPatient != nil {
		t.Fatalf("ambiguous appointment patient_id = %s, want NULL", *dupPatient)
	}
	// The previously linked seed appointment keeps its patient.
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, appointmentID).Scan(&seedPatient); err != nil {
		t.Fatal(err)
	}
	if seedPatient == nil || *seedPatient != patientID {
		t.Fatalf("seed appointment patient_id = %v, want %s (never re-pointed)", seedPatient, patientID)
	}
}

// TestLinkPatients_NoBlindStaysNull: a row the seal backfill has not
// reached (blind NULL) cannot be matched and is counted separately,
// so the operator sees sealing — not identity — is the blocker.
func TestLinkPatients_NoBlindStaysNull(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	seedLegacyRows(t, pool)

	// No seal backfill at all: every row is blind-less.
	report, err := LinkPatients(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if report.AppointmentsLinked != 0 || report.MedicalRecordsLinked != 0 || report.ConsentsLinked != 0 {
		t.Fatalf("link report = %+v, want nothing linked without blind indexes", report)
	}
	if report.After.Appointments.NoBlind != 1 || report.After.MedicalRecords.NoBlind != 1 || report.After.Consents.NoBlind != 1 {
		t.Fatalf("after counts = %+v, want 1 no-blind per table", report.After)
	}
}
