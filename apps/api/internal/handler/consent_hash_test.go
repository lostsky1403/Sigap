package handler

// Fase 3 slice 5: a new booking consent records the SHA-256 of the
// canonical text it agreed to (internal/consent/text.go), the purpose,
// the grantee facility, and an expiry 30 days after the appointment —
// not just the 'v1' label. Withdrawal keeps working on the same row.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sigap/sigap/apps/api/internal/consent"
)

func TestCreateAppointmentRecord_ConsentHashGranteeExpiry(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	fac, unit, sched, aptTime := seedCapacitySchedule(t, pool, 3)

	phone := fmt.Sprintf("+62815%08d", time.Now().UnixNano()%100000000)
	req := BookAppointmentRequest{
		FacilityID:             fac,
		ServiceUnitID:          unit,
		PractitionerScheduleID: sched,
		PatientDisplayName:     "Siti Consent",
		PatientPhone:           phone,
		AppointmentTime:        aptTime,
		ConsentGiven:           true,
		ConsentTextVersion:     "v1",
	}
	result, createErr := createAppointmentRecord(ctx, pool, req, phone, nil)
	if createErr != nil {
		t.Fatalf("create: %v", createErr)
	}

	var purpose, version string
	var textHash, granteeType, granteeID *string
	var expiresAt *time.Time
	var apptTime time.Time
	if err := pool.QueryRow(ctx,
		`SELECT c.purpose, c.text_version, c.text_hash, c.grantee_type, c.grantee_id::text,
		        c.expires_at, a.appointment_time
		   FROM patient_consents c JOIN appointments a ON a.id = c.appointment_id
		  WHERE c.appointment_id = $1`, result.ID).
		Scan(&purpose, &version, &textHash, &granteeType, &granteeID, &expiresAt, &apptTime); err != nil {
		t.Fatal(err)
	}
	if purpose != consent.AppointmentPurpose {
		t.Fatalf("purpose = %q, want %q", purpose, consent.AppointmentPurpose)
	}
	if version != "v1" {
		t.Fatalf("text_version = %q, want v1", version)
	}
	wantHash, ok := consent.TextHash("v1")
	if !ok {
		t.Fatal("canonical v1 hash missing")
	}
	if textHash == nil || *textHash != wantHash {
		t.Fatalf("text_hash = %v, want canonical v1 hash %s", textHash, wantHash)
	}
	if result.ConsentTextHash != wantHash {
		t.Fatalf("result hash = %q, want %q", result.ConsentTextHash, wantHash)
	}
	if granteeType == nil || *granteeType != consent.GranteeFacility {
		t.Fatalf("grantee_type = %v, want facility", granteeType)
	}
	if granteeID == nil || *granteeID != fac {
		t.Fatalf("grantee_id = %v, want facility %s", granteeID, fac)
	}
	if expiresAt == nil {
		t.Fatal("expires_at NULL on new consent, want appointment+30d")
	}
	if want := consent.AppointmentExpiry(apptTime); !expiresAt.Equal(want) {
		t.Fatalf("expires_at = %v, want %v (appointment+30d)", expiresAt, want)
	}

	// Withdrawal still flips the same row in place.
	if _, err := pool.Exec(ctx,
		`UPDATE patient_consents SET withdrawn_at = NOW(), withdrawn_via = 'citizen'
		  WHERE appointment_id = $1 AND withdrawn_at IS NULL`, result.ID); err != nil {
		t.Fatal(err)
	}
	var withdrawnAt *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT withdrawn_at FROM patient_consents WHERE appointment_id=$1`, result.ID).
		Scan(&withdrawnAt); err != nil {
		t.Fatal(err)
	}
	if withdrawnAt == nil {
		t.Fatal("withdrawal did not record withdrawn_at")
	}
}
