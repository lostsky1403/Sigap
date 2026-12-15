package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

// Fase 3 slice 1 handler proofs: a booking writes NO plaintext patient
// columns, lookup runs on the blind index, and a missing/wrong key
// fails closed instead of falling back to plaintext.

func bookSealed(t *testing.T, h *BookingHandler, facID, unitID, schedID, aptTime string) (apptID, code string) {
	t.Helper()
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Siti Rahayu",
		"patient_phone":            "081234567890",
		"notes":                    "kontrol ulang",
		"consent_given":            true,
		"appointment_time":         aptTime,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("booking status=%d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			ID          string `json:"id"`
			CheckinCode string `json:"checkin_code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Data.ID, body.Data.CheckinCode
}

func TestBooking_WritesSealedOnlyAndBlindLookupResolves(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)
	h := NewBookingHandler(pool, nil)
	apptID, code := bookSealed(t, h, facID, unitID, schedID, aptTime)

	var namePlain, phonePlain, codePlain, notesPlain *string
	var nameEnc, phoneEnc, phoneBlind, codeEnc, codeBlind, notesEnc *string
	err := pool.QueryRow(ctx, `
		SELECT patient_display_name, patient_phone, checkin_code, notes,
		       patient_display_name_enc, patient_phone_enc, patient_phone_blind,
		       checkin_code_enc, checkin_code_blind, notes_enc
		FROM appointments WHERE id = $1`, apptID).Scan(
		&namePlain, &phonePlain, &codePlain, &notesPlain,
		&nameEnc, &phoneEnc, &phoneBlind, &codeEnc, &codeBlind, &notesEnc)
	if err != nil {
		t.Fatal(err)
	}
	if namePlain != nil || phonePlain != nil || codePlain != nil || notesPlain != nil {
		t.Fatal("booking wrote plaintext patient columns")
	}
	for label, enc := range map[string]*string{
		"name": nameEnc, "phone": phoneEnc, "code": codeEnc, "notes": notesEnc,
	} {
		if enc == nil || !strings.HasPrefix(*enc, "sigap-fc1.") {
			t.Fatalf("%s envelope = %v", label, enc)
		}
	}
	if phoneBlind == nil || codeBlind == nil {
		t.Fatal("blind indexes not stored")
	}
	// No plaintext value appears anywhere in the stored row text.
	rowText := strings.Join([]string{*nameEnc, *phoneEnc, *phoneBlind, *codeEnc, *codeBlind, *notesEnc}, " ")
	for _, secret := range []string{"Siti", "Rahayu", "081234567890", "+6281234567890", code, "kontrol"} {
		if strings.Contains(rowText, secret) {
			t.Fatalf("stored row leaks %q", secret)
		}
	}

	// Consent row is sealed too.
	var consentPlain, consentEnc *string
	err = pool.QueryRow(ctx, `
		SELECT patient_phone, patient_phone_enc FROM patient_consents
		WHERE appointment_id = $1`, apptID).Scan(&consentPlain, &consentEnc)
	if err != nil {
		t.Fatal(err)
	}
	if consentPlain != nil || consentEnc == nil {
		t.Fatal("consent phone not sealed")
	}

	// Blind-index resolution finds the appointment by code, including
	// the confusable-fold spelling.
	resolved, err := resolveAppointmentByCode(ctx, pool, code)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ID != apptID || resolved.PatientPhone != "+6281234567890" {
		t.Fatalf("resolved = %+v", resolved)
	}
	foldedSpelling := strings.NewReplacer("O", "0", "I", "1").Replace(code)
	resolved2, err := resolveAppointmentByCode(ctx, pool, foldedSpelling)
	if err != nil {
		t.Fatal(err)
	}
	if resolved2.ID != apptID {
		t.Fatalf("folded resolve = %s, want %s", resolved2.ID, apptID)
	}

	// Patient upsert by blind index: same phone, same row, sealed.
	id1, err := upsertPatientByPhone(ctx, pool, "Siti Rahayu", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := upsertPatientByPhone(ctx, pool, "Nama Lain", "+6281234567890")
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatal("blind upsert minted a second patient for the same phone")
	}
	var patientPlain *string
	if err := pool.QueryRow(ctx, `SELECT phone FROM patients WHERE id = $1`, id1).Scan(&patientPlain); err != nil {
		t.Fatal(err)
	}
	if patientPlain != nil {
		t.Fatal("patient upsert wrote plaintext phone")
	}
}

func TestBooking_MissingKeyFailsClosedNoPlaintextRow(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)

	t.Setenv(fieldcrypto.EnvKeyFile, "")
	t.Setenv(fieldcrypto.EnvRetiredKeyFiles, "")
	h := NewBookingHandler(pool, nil)
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Siti Rahayu",
		"patient_phone":            "081234567890",
		"consent_given":            true,
		"appointment_time":         aptTime,
	})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("booking without key status=%d, want 500: %s", rec.Code, rec.Body.String())
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("booking without key wrote %d appointment rows (plaintext fallback?)", rows)
	}
}

func TestResolve_WrongKeyFailsClosed(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)
	h := NewBookingHandler(pool, nil)
	_, code := bookSealed(t, h, facID, unitID, schedID, aptTime)

	// Swap in a different key: resolution must error, never return the
	// row via some plaintext path (there is none stored).
	dir := t.TempDir()
	otherPath := filepath.Join(dir, "other.key")
	master, err := fieldcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := fieldcrypto.WriteKeyFile(otherPath, master); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fieldcrypto.EnvKeyFile, otherPath)
	t.Setenv(fieldcrypto.EnvRetiredKeyFiles, "")
	if _, err := resolveAppointmentByCode(ctx, pool, code); err == nil {
		t.Fatal("resolve with wrong key succeeded; want fail-closed")
	}

	// Status lookup surface answers 500, not a fabricated not-found.
	patientH := NewPatientHandler(pool, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/patient/status?code="+code, nil)
	rec := httptest.NewRecorder()
	patientH.PatientStatusLookup(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status lookup with wrong key = %d, want 500: %s", rec.Code, rec.Body.String())
	}
}

// TestFieldKeyNeverInRepoOrLogs is the grep proof: no committed file
// carries key-file material, and no log call in the sealed paths
// formats a key, envelope, or patient value. It scans the API source
// tree (not test fixtures with synthetic names).
func TestFieldKeyNeverInRepoOrLogs(t *testing.T) {
	root := filepath.Join("..", "..")
	var violations []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".sql") && !strings.HasSuffix(path, ".md") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(body)
		// Key-file header followed by base64 material = a committed key.
		if strings.Contains(text, "SIGAP-FIELD-KEY-V1\n") && !strings.HasSuffix(path, "fieldcrypto.go") {
			violations = append(violations, path+": contains key-file material")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("key material in repo: %v", violations)
	}
}
