package handler

// Fase 3 slice 3: new writes fill patient_id (0026). Booking (and the
// admin-create path sharing createAppointmentRecord) mints/resolves
// the patients row inside the booking transaction and stamps both
// the appointment and its consent; a verified claim stamps a legacy
// appointment + consent that predate the FK. The app_users link is
// the patient_account_id on the same row — no email/name guessing.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestCreateAppointmentRecord_FillsPatientID: a fresh booking for a
// phone with no patients row creates exactly one, and appointment +
// consent both point at it. A second booking (another day/facility
// slot would trip the per-day guard, so: same phone, cancelled
// first) reuses the same patient instead of minting a duplicate.
func TestCreateAppointmentRecord_FillsPatientID(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	fac, unit, sched, aptTime := seedCapacitySchedule(t, pool, 3)

	phone := fmt.Sprintf("+62813%08d", time.Now().UnixNano()%100000000)
	req := BookAppointmentRequest{
		FacilityID:             fac,
		ServiceUnitID:          unit,
		PractitionerScheduleID: sched,
		PatientDisplayName:     "Siti Identitas",
		PatientPhone:           phone,
		AppointmentTime:        aptTime,
		ConsentGiven:           true,
	}
	result, createErr := createAppointmentRecord(ctx, pool, req, phone, nil)
	if createErr != nil {
		t.Fatalf("create: %v", createErr)
	}

	var apptPatient, consentPatient *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, result.ID).Scan(&apptPatient); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM patient_consents WHERE appointment_id=$1`, result.ID).Scan(&consentPatient); err != nil {
		t.Fatal(err)
	}
	if apptPatient == nil {
		t.Fatal("appointment patient_id NULL after booking, want filled")
	}
	if consentPatient == nil || *consentPatient != *apptPatient {
		t.Fatalf("consent patient_id = %v, want same as appointment %s", consentPatient, *apptPatient)
	}
	// The patients row is the blind-index match for the booking phone.
	blind, err := phoneBlind(phone)
	if err != nil {
		t.Fatal(err)
	}
	var blindPatient string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM patients WHERE phone_blind=$1`, blind).Scan(&blindPatient); err != nil {
		t.Fatalf("patient by blind: %v", err)
	}
	if blindPatient != *apptPatient {
		t.Fatalf("appointment patient %s != blind-matched patient %s", *apptPatient, blindPatient)
	}

	// Cancel and rebook the same phone: same patient, no duplicate.
	if _, err := pool.Exec(ctx, `UPDATE appointments SET status='cancelled' WHERE id=$1`, result.ID); err != nil {
		t.Fatal(err)
	}
	result2, createErr := createAppointmentRecord(ctx, pool, req, phone, nil)
	if createErr != nil {
		t.Fatalf("rebook: %v", createErr)
	}
	var appt2Patient *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, result2.ID).Scan(&appt2Patient); err != nil {
		t.Fatal(err)
	}
	if appt2Patient == nil || *appt2Patient != *apptPatient {
		t.Fatalf("rebook patient_id = %v, want reuse of %s", appt2Patient, *apptPatient)
	}
	var patientRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM patients WHERE phone_blind=$1`, blind).Scan(&patientRows); err != nil {
		t.Fatal(err)
	}
	if patientRows != 1 {
		t.Fatalf("patients rows for phone = %d, want exactly 1", patientRows)
	}
}

// TestClaimAppointment_FillsPatientID: a legacy anonymous appointment
// (patient_id NULL, no patients row) claimed with code + phone gets
// patient_id stamped on appointment and consent from the proven
// phone, alongside patient_account_id — the proven account↔patient
// link. A wrong-phone claim stamps nothing.
func TestClaimAppointment_FillsPatientID(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()
	facilityID, unitID, cleanup := seedListFixture(t, ctx, pool)
	defer cleanup()

	ownerID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM app_users WHERE id=$1`, ownerID) })

	phone := fmt.Sprintf("+62814%08d", time.Now().UnixNano()%100000000)
	code := "ID26AA"
	apptID, err := seedClaimAppointment(ctx, pool, facilityID, unitID, code, phone, nil, time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("seed claim appointment: %v", err)
	}
	// Legacy consent row, also unlinked.
	if _, err := pool.Exec(ctx, `
		INSERT INTO patient_consents (appointment_id, patient_phone, purpose, text_version)
		VALUES ($1, $2, 'appointment', 'v1')`, apptID, phone); err != nil {
		t.Fatal(err)
	}

	actor := citizenActor(ownerID)
	// Wrong phone first: 403 and nothing stamped.
	rec := dispatchClaim(h, actor, fmt.Sprintf(`{"checkin_code":%q,"patient_phone":"+6281400000000"}`, code))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong-phone claim: got %d want 403: %s", rec.Code, rec.Body.String())
	}
	var patientID *string
	if err := pool.QueryRow(ctx, `SELECT patient_id::text FROM appointments WHERE id=$1`, apptID).Scan(&patientID); err != nil {
		t.Fatal(err)
	}
	if patientID != nil {
		t.Fatalf("patient_id stamped on denied claim: %s", *patientID)
	}

	rec = dispatchClaim(h, actor, fmt.Sprintf(`{"checkin_code":%q,"patient_phone":%q}`, code, phone))
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var accountID, consentPatient *string
	if err := pool.QueryRow(ctx,
		`SELECT patient_account_id::text, patient_id::text FROM appointments WHERE id=$1`, apptID).
		Scan(&accountID, &patientID); err != nil {
		t.Fatal(err)
	}
	if accountID == nil || *accountID != ownerID {
		t.Fatalf("patient_account_id = %v, want %s", accountID, ownerID)
	}
	if patientID == nil {
		t.Fatal("patient_id NULL after verified claim, want filled")
	}
	if err := pool.QueryRow(ctx,
		`SELECT patient_id::text FROM patient_consents WHERE appointment_id=$1`, apptID).Scan(&consentPatient); err != nil {
		t.Fatal(err)
	}
	if consentPatient == nil || *consentPatient != *patientID {
		t.Fatalf("consent patient_id = %v, want %s", consentPatient, *patientID)
	}
	// The minted patient is the blind match for the proven phone.
	blind, err := phoneBlind(phone)
	if err != nil {
		t.Fatal(err)
	}
	var blindPatient string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM patients WHERE phone_blind=$1`, blind).Scan(&blindPatient); err != nil {
		t.Fatalf("patient by blind: %v", err)
	}
	if blindPatient != *patientID {
		t.Fatalf("claim patient %s != blind-matched patient %s", *patientID, blindPatient)
	}
}
