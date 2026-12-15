package fieldcrypto

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/migrate"
)

// DB-backed backfill tests. Same harness shape as the seal DB tests:
// own database from DATABASE_URL, skip when unset. In CI the api job
// always sets DATABASE_URL, so these run there.

func backfillPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("DATABASE_URL not set; skipping backfill DB test")
	}
	base, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to server: %v", err)
	}
	t.Cleanup(admin.Close)
	name := "sigap_field_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
	if _, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatalf("create isolated database: %v", err)
	}
	child := *base
	child.Path = "/" + name
	pool, err := pgxpool.New(ctx, child.String())
	if err != nil {
		t.Fatalf("connect to isolated database: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dcancel()
		_, _ = admin.Exec(dctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
	})
	dir, err := migrate.MigrateDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Run(context.Background(), pool, dir); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return pool
}

func seedLegacyRows(t *testing.T, pool *pgxpool.Pool) (patientID, appointmentID string) {
	t.Helper()
	ctx := context.Background()
	var facilityID, unitID string
	err := pool.QueryRow(ctx, `
		INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ('Puskesmas Uji', 'puskesmas', 'Jl. Uji 1', 'Uji', 'Kota Uji', 'Jawa Barat', '0215550100', 'UJI')
		RETURNING id`).Scan(&facilityID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO service_units (facility_id, name) VALUES ($1, 'Poli Umum') RETURNING id`,
		facilityID).Scan(&unitID)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy patient: pre-P-17 digits-only phone spelling, gender + DOB set.
	err = pool.QueryRow(ctx, `
		INSERT INTO patients (full_name, phone, gender, date_of_birth)
		VALUES ('Siti Rahayu', '081234567890', 'P', '1990-05-17') RETURNING id`).Scan(&patientID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO appointments (facility_id, service_unit_id, appointment_time, status,
		                          patient_display_name, patient_phone, checkin_code, notes)
		VALUES ($1, $2, NOW() + INTERVAL '1 day', 'scheduled',
		        'Siti Rahayu', '+6281234567890', 'AB12CD', 'kontrol ulang')
		RETURNING id`, facilityID, unitID).Scan(&appointmentID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO patient_consents (appointment_id, patient_phone, purpose, text_version)
		VALUES ($1, '+6281234567890', 'appointment', 'v1')`, appointmentID)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy medical record (slice 2): plaintext phone link, keyed HMAC
	// signature as the engine writes it.
	_, err = pool.Exec(ctx, `
		INSERT INTO medical_records (patient_phone, facility_id, queue_number, formatted_number, signature)
		VALUES ('+6281234567890', $1, 7, 'UJI-0007', 'deadbeef')`, facilityID)
	if err != nil {
		t.Fatal(err)
	}
	return patientID, appointmentID
}

func TestBackfill_SealsNullsIdempotentAndVerifies(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	patientID, appointmentID := seedLegacyRows(t, pool)

	masterA, _ := GenerateMasterKey()
	ringA, err := NewKeyring(masterA)
	if err != nil {
		t.Fatal(err)
	}

	// Verify before backfill must report plaintext remaining.
	before, err := ringA.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if before.OK() {
		t.Fatal("verify OK before backfill; plaintext should remain")
	}

	report, err := ringA.Backfill(ctx, pool, BackfillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.PatientsSealed != 1 || report.AppointmentsSealed != 1 || report.ConsentsSealed != 1 || report.MedicalRecordsSealed != 1 {
		t.Fatalf("backfill report = %+v, want 1/1/1/1", report)
	}

	// Plaintext is gone everywhere; ciphertext decrypts to the original.
	var plainName, plainPhone, nameEnc, phoneEnc, phoneBlind *string
	err = pool.QueryRow(ctx, `
		SELECT full_name, phone, full_name_enc, phone_enc, phone_blind
		FROM patients WHERE id = $1`, patientID).Scan(&plainName, &plainPhone, &nameEnc, &phoneEnc, &phoneBlind)
	if err != nil {
		t.Fatal(err)
	}
	if plainName != nil || plainPhone != nil {
		t.Fatal("patient plaintext not nulled after backfill")
	}
	if got, err := ringA.Decrypt("patients", "full_name", *nameEnc); err != nil || got != "Siti Rahayu" {
		t.Fatalf("decrypt name = %q, %v", got, err)
	}
	// The stored phone value is preserved as-is (digits-only legacy
	// spelling); the blind index is over the canonical form so lookup
	// by +62 finds the row.
	if got, err := ringA.Decrypt("patients", "phone", *phoneEnc); err != nil || got != "081234567890" {
		t.Fatalf("decrypt phone = %q, %v", got, err)
	}
	if *phoneBlind != ringA.Blind(DomainPhone, "+6281234567890") {
		t.Fatalf("phone blind = %s, want canonical blind", *phoneBlind)
	}

	var apptPlain, notesPlain, codeEnc, codeBlind *string
	err = pool.QueryRow(ctx, `
		SELECT patient_display_name, notes, checkin_code_enc, checkin_code_blind
		FROM appointments WHERE id = $1`, appointmentID).Scan(&apptPlain, &notesPlain, &codeEnc, &codeBlind)
	if err != nil {
		t.Fatal(err)
	}
	if apptPlain != nil || notesPlain != nil {
		t.Fatal("appointment plaintext not nulled after backfill")
	}
	if got, err := ringA.Decrypt("appointments", "checkin_code", *codeEnc); err != nil || got != "AB12CD" {
		t.Fatalf("decrypt code = %q, %v", got, err)
	}
	if *codeBlind != ringA.Blind(DomainCheckin, FoldCheckinCode("ab12cd")) {
		t.Fatalf("checkin blind = %s", *codeBlind)
	}

	// Medical record: plaintext phone nulled, envelope decrypts under
	// the medical_records AAD (and NOT under the patients AAD), blind
	// index in the shared phone domain so history lookup matches the
	// patient row's blind index.
	var mrPlain, mrEnc, mrBlind *string
	err = pool.QueryRow(ctx, `
		SELECT patient_phone, patient_phone_enc, patient_phone_blind
		FROM medical_records`).Scan(&mrPlain, &mrEnc, &mrBlind)
	if err != nil {
		t.Fatal(err)
	}
	if mrPlain != nil {
		t.Fatal("medical record plaintext phone not nulled after backfill")
	}
	if got, err := ringA.Decrypt("medical_records", "patient_phone", *mrEnc); err != nil || got != "+6281234567890" {
		t.Fatalf("decrypt medical phone = %q, %v", got, err)
	}
	if _, err := ringA.Decrypt("patients", "phone", *mrEnc); err == nil {
		t.Fatal("medical envelope decrypted under patients AAD; column binding broken")
	}
	if *mrBlind != ringA.Blind(DomainPhone, "+6281234567890") {
		t.Fatalf("medical blind = %s, want canonical phone blind", *mrBlind)
	}

	after, err := ringA.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !after.OK() {
		t.Fatalf("verify after backfill = %+v", after)
	}

	// Idempotent: second run seals nothing.
	again, err := ringA.Backfill(ctx, pool, BackfillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if again.PatientsSealed != 0 || again.AppointmentsSealed != 0 || again.ConsentsSealed != 0 || again.MedicalRecordsSealed != 0 {
		t.Fatalf("second backfill = %+v, want all zero", again)
	}

	// Rotation A→B: old rows readable with B active + A retired; new
	// blind candidates still find them; reencrypt moves every envelope
	// and blind index onto B, after which B alone verifies.
	masterB, _ := GenerateMasterKey()
	ringB, err := NewKeyring(masterB, masterA)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ringB.Decrypt("patients", "full_name", *nameEnc); err != nil || got != "Siti Rahayu" {
		t.Fatalf("old row under rotated ring = %q, %v", got, err)
	}
	rot, err := ringB.Backfill(ctx, pool, BackfillOptions{Reencrypt: true})
	if err != nil {
		t.Fatal(err)
	}
	if rot.RowsReencrypted == 0 {
		t.Fatalf("reencrypt report = %+v, want reencrypted rows", rot)
	}
	ringOnlyB, _ := NewKeyring(masterB)
	verified, err := ringOnlyB.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !verified.OK() {
		t.Fatalf("verify with only key B after reencrypt = %+v", verified)
	}
	var newBlind string
	if err := pool.QueryRow(ctx, `SELECT phone_blind FROM patients WHERE id = $1`, patientID).Scan(&newBlind); err != nil {
		t.Fatal(err)
	}
	if newBlind != ringOnlyB.Blind(DomainPhone, "+6281234567890") {
		t.Fatalf("blind after reencrypt = %s, want B blind", newBlind)
	}
}

func TestBackfill_DiscrepancyFailsClosedAndLeavesPlaintext(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	patientID, _ := seedLegacyRows(t, pool)
	master, _ := GenerateMasterKey()
	ring, _ := NewKeyring(master)

	// Plant a ciphertext that decrypts to a DIFFERENT name than the
	// plaintext beside it. Backfill must refuse and leave the row as-is.
	other, err := ring.Encrypt("patients", "full_name", "Orang Lain")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE patients SET full_name_enc = $1 WHERE id = $2`, other, patientID); err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Backfill(ctx, pool, BackfillOptions{}); err == nil {
		t.Fatal("backfill sealed over a ciphertext/plaintext discrepancy")
	}
	var plain *string
	if err := pool.QueryRow(ctx, `SELECT full_name FROM patients WHERE id = $1`, patientID).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	if plain == nil || *plain != "Siti Rahayu" {
		t.Fatal("plaintext was nulled despite the discrepancy")
	}
}
