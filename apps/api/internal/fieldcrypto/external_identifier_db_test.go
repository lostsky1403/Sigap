package fieldcrypto

// DB-backed external_identifiers + legacy-consent verify tests
// (Fase 3 slices 4+5, 0027). Same harness as the backfill DB tests:
// own database from DATABASE_URL, skip when unset; CI always sets it.
//
// The identifier values below are synthetic fixtures, never a real
// NIK/IHS. There is no production write path to test — these inserts
// use SealExternalIdentifier directly, the contract the future
// SATUSEHAT bridge writer must use.

import (
	"context"
	"strings"
	"testing"
)

func TestExternalIdentifiers_UniqueSystemBlindAndPatientFK(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()

	mkPatient := func(name, phone string) string {
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO patients (full_name, phone) VALUES ($1,$2) RETURNING id`, name, phone).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	patientA := mkPatient("Pasien A", "+6281200000001")
	patientB := mkPatient("Pasien B", "+6281200000002")

	master, _ := GenerateMasterKey()
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	enc, blind, err := ring.SealExternalIdentifier(SystemNIK, "3201 0101-0101 0001")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, "3201010101010001") || strings.Contains(blind, "3201010101010001") {
		t.Fatal("sealed/blind form leaks the plaintext identifier")
	}
	insert := func(patientID, system, enc, blind, status string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO external_identifiers
			   (patient_id, system, value_enc, value_blind, verification_status, source)
			 VALUES ($1,$2,$3,$4,$5,'operator')`,
			patientID, system, enc, blind, status)
		return err
	}
	if err := insert(patientA, SystemNIK, enc, blind, "unverified"); err != nil {
		t.Fatalf("first identifier insert: %v", err)
	}
	// Same system+blind for another patient: refused — one NIK can
	// never point at two patients.
	if err := insert(patientB, SystemNIK, enc, blind, "unverified"); err == nil {
		t.Fatal("duplicate system+blind for second patient accepted, want unique violation")
	}
	// Same patient, same system, different value: refused — one live
	// NIK per patient.
	enc2, blind2, err := ring.SealExternalIdentifier(SystemNIK, "3201010101010002")
	if err != nil {
		t.Fatal(err)
	}
	if err := insert(patientA, SystemNIK, enc2, blind2, "unverified"); err == nil {
		t.Fatal("second live NIK for same patient accepted, want unique violation")
	}
	// Different system, same digits: allowed, different blind index.
	encIHS, blindIHS, err := ring.SealExternalIdentifier(SystemIHSNumber, "3201010101010001")
	if err != nil {
		t.Fatal(err)
	}
	if blindIHS == blind {
		t.Fatal("blind index must differ across systems for the same digits")
	}
	if err := insert(patientA, SystemIHSNumber, encIHS, blindIHS, "unverified"); err != nil {
		t.Fatalf("ihs_number insert: %v", err)
	}
	// FK RESTRICT: a patient carrying identifiers cannot be deleted.
	if _, err := pool.Exec(ctx, `DELETE FROM patients WHERE id=$1`, patientA); err == nil {
		t.Fatal("deleting patient with external identifiers accepted, want FK RESTRICT")
	}
	// Plaintext into value_enc is refused by the shape CHECK.
	if err := insert(patientB, SystemNIK, "3201010101010003", blind2, "unverified"); err == nil {
		t.Fatal("plaintext value_enc accepted, want shape CHECK violation")
	}
	// Rejected rows leave the uniqueness space: reject A's NIK, then
	// the corrected value can be recorded for A.
	if _, err := pool.Exec(ctx,
		`UPDATE external_identifiers SET verification_status='rejected'
		  WHERE patient_id=$1 AND system='nik'`, patientA); err != nil {
		t.Fatal(err)
	}
	if err := insert(patientA, SystemNIK, enc2, blind2, "unverified"); err != nil {
		t.Fatalf("replacement NIK after rejection: %v", err)
	}

	// Verify: counts by system/status, rows decrypt, blinds match.
	report, err := ring.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	ext := report.ExternalIdentifiers
	if ext.Total != 3 || ext.NIK != 2 || ext.IHSNumber != 1 || ext.Unverified != 2 || ext.Rejected != 1 || ext.Verified != 0 {
		t.Fatalf("external counts = %+v, want total=3 nik=2 ihs=1 unverified=2 rejected=1 verified=0", ext)
	}
	if report.Undecryptable != 0 || report.BlindMismatch != 0 {
		t.Fatalf("verify undecryptable=%d blind_mismatch=%d, want 0/0", report.Undecryptable, report.BlindMismatch)
	}
}

// TestVerify_LegacyConsentCounts: a pre-0027-shaped consent row
// (text_hash/expires_at/grantee NULL) is reported as legacy and does
// not block verify once sealed; nothing reconstructs its hash.
func TestVerify_LegacyConsentCounts(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	_, appointmentID := seedLegacyRows(t, pool)

	master, _ := GenerateMasterKey()
	ring, err := NewKeyring(master)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Backfill(ctx, pool, BackfillOptions{}); err != nil {
		t.Fatal(err)
	}
	report, err := ring.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	con := report.ConsentLegacy
	if con.Total != 1 || con.NoTextHash != 1 || con.NoExpiry != 1 || con.WithTextHash != 0 {
		t.Fatalf("consent legacy counts = %+v, want total=1 no_hash=1 no_expiry=1 with_hash=0", con)
	}
	if !report.OK() {
		t.Fatalf("verify must not block on legacy consent: %+v", report)
	}
	// Backfill did not invent a hash or expiry for the legacy row.
	var textHash, expiresAt *string
	if err := pool.QueryRow(ctx,
		`SELECT text_hash, expires_at::text FROM patient_consents WHERE appointment_id=$1`,
		appointmentID).Scan(&textHash, &expiresAt); err != nil {
		t.Fatal(err)
	}
	if textHash != nil || expiresAt != nil {
		t.Fatalf("legacy row gained text_hash=%v expires_at=%v; must stay NULL", textHash, expiresAt)
	}
	// External identifiers start empty.
	if report.ExternalIdentifiers.Total != 0 {
		t.Fatalf("external_identifiers total = %d, want 0 (empty until SATUSEHAT)", report.ExternalIdentifiers.Total)
	}
}

// TestExternalIdentifiers_ReencryptRotation: rotation re-seals
// identifier rows under the active key and rewrites blinds, so the
// retired key can actually be retired.
func TestExternalIdentifiers_ReencryptRotation(t *testing.T) {
	pool := backfillPool(t)
	ctx := context.Background()
	var patientID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO patients (full_name, phone) VALUES ('Pasien Rotasi', '+6281200000003') RETURNING id`).Scan(&patientID); err != nil {
		t.Fatal(err)
	}
	masterA, _ := GenerateMasterKey()
	ringA, err := NewKeyring(masterA)
	if err != nil {
		t.Fatal(err)
	}
	enc, blind, err := ringA.SealExternalIdentifier(SystemIHSNumber, "1000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO external_identifiers (patient_id, system, value_enc, value_blind, source)
		 VALUES ($1,'ihs_number',$2,$3,'satusehat')`, patientID, enc, blind); err != nil {
		t.Fatal(err)
	}

	masterB, _ := GenerateMasterKey()
	ringB, err := NewKeyring(masterB, masterA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ringB.Backfill(ctx, pool, BackfillOptions{Reencrypt: true}); err != nil {
		t.Fatal(err)
	}
	var encAfter, blindAfter string
	if err := pool.QueryRow(ctx,
		`SELECT value_enc, value_blind FROM external_identifiers WHERE patient_id=$1`,
		patientID).Scan(&encAfter, &blindAfter); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encAfter, EnvelopePrefix+"."+ringB.ActiveKID()+".") {
		t.Fatalf("value_enc not re-sealed under active kid: %s", encAfter[:40])
	}
	// Active-key-only ring now verifies clean.
	ringBOnly, err := NewKeyring(masterB)
	if err != nil {
		t.Fatal(err)
	}
	report, err := ringBOnly.Verify(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if report.Undecryptable != 0 || report.BlindMismatch != 0 {
		t.Fatalf("post-rotation verify undecryptable=%d blind_mismatch=%d, want 0/0",
			report.Undecryptable, report.BlindMismatch)
	}
}
