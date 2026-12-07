package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/limiter"
	"github.com/sigap/sigap/apps/api/internal/service"
)

// ---------------------------------------------------------------------------
// P-15: check-in of a pre-existing appointment must still work when the
// facility was deactivated after the appointment was made, while new
// bookings against an inactive facility stay rejected.
//
// The engineRuleQueueService below mimics the Rust engine's P-15 rule: it
// refuses generation for an inactive facility UNLESS the request carries
// CheckInExistingAppointment (the flag the two check-in handlers set only
// after atomically verifying id + code + status='scheduled'). It also
// persists the ticket row it mints, like the real engine commit, so
// verifyQueueTicketVisible passes.
// ---------------------------------------------------------------------------

type engineRuleQueueService struct {
	pool           *pgxpool.Pool
	facilityActive bool
	alwaysReject   bool
	sawFlag        bool
	calls          int
}

func (s *engineRuleQueueService) Generate(ctx context.Context, input service.GenerateInput) (service.GenerateResult, error) {
	s.calls++
	s.sawFlag = input.CheckInExistingAppointment
	if s.alwaysReject || (!s.facilityActive && !input.CheckInExistingAppointment) {
		return service.GenerateResult{}, service.ErrFacilityInactive
	}
	ticketID := uuid.NewString()
	now := time.Now().UTC()
	dayStart, dayEnd := serviceDayRange(now)
	if _, err := s.pool.Exec(ctx,
		`WITH p AS (
		    INSERT INTO patients (id, full_name, phone, date_of_birth)
		    VALUES ($1::uuid, $2, $3, '2000-01-01')
		    ON CONFLICT (phone) DO UPDATE SET full_name = EXCLUDED.full_name
		    RETURNING id
		)
		INSERT INTO queue_tickets (id, facility_id, patient_id, queue_number, formatted_number, status, registered_at, service_date)
		SELECT $4::uuid, $5::uuid, p.id,
		       (SELECT COALESCE(MAX(qt.queue_number), 0) + 1 FROM queue_tickets qt
		         WHERE qt.facility_id = $5::uuid AND qt.registered_at >= $7 AND qt.registered_at < $8),
		       $6, 'waiting', $9, $10
		FROM p
		ON CONFLICT (id) DO NOTHING`,
		uuid.NewString(), input.Patient.FullName, input.Patient.Phone,
		ticketID, input.FacilityID, "TS2-0001", dayStart, dayEnd, now, serviceDayDate(now)); err != nil {
		return service.GenerateResult{}, err
	}
	return service.GenerateResult{
		TicketID:        ticketID,
		FormattedNumber: "TS2-0001",
		Status:          "waiting",
		RegisteredAt:    now.Format(time.RFC3339),
	}, nil
}

func (s *engineRuleQueueService) Probe(ctx context.Context) error { return nil }

func checkInViaHandler(t *testing.T, h *BookingHandler, apptID, code string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"checkin_code": code})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/appointments/"+apptID+"/check-in", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "10.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.CheckIn(rec, req)
	return rec
}

// TestCheckIn_InactiveFacility_ExistingAppointment_Succeeds (P-15a): an
// appointment made while the facility was active must still check in after
// the facility is deactivated. The handler must pass
// CheckInExistingAppointment=true to the queue service, so an engine that
// enforces the P-15 rule mints the number instead of refusing.
//
// Negative control: on the old code the handler never sets the flag, so
// this stub returns ErrFacilityInactive and the check-in fails — the test
// fails there and passes here.
func TestCheckIn_InactiveFacility_ExistingAppointment_Succeeds(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	apptID, code, facID, cleanup := seedCheckinDataV2(t, pool)
	defer cleanup()

	// Deactivate the facility AFTER the appointment was made.
	if _, err := pool.Exec(context.Background(),
		`UPDATE facilities SET is_active = false WHERE id = $1`, facID); err != nil {
		t.Fatalf("deactivate facility: %v", err)
	}

	stub := &engineRuleQueueService{pool: pool, facilityActive: false}
	h := NewBookingHandler(pool, nil).
		WithQueueService(stub).
		WithCheckinLimiter(limiter.NewRateLimiter(10, 1*time.Minute))

	rec := checkInViaHandler(t, h, apptID, code)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !stub.sawFlag {
		t.Errorf("expected the queue request to carry CheckInExistingAppointment=true")
	}
	if stub.calls != 1 {
		t.Errorf("expected exactly 1 queue generation call, got %d", stub.calls)
	}

	var status string
	var ticketID *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, queue_ticket_id FROM appointments WHERE id = $1`, apptID,
	).Scan(&status, &ticketID); err != nil {
		t.Fatalf("read appointment: %v", err)
	}
	if status != "queued" {
		t.Errorf("expected status 'queued', got %q", status)
	}
	if ticketID == nil || *ticketID == "" {
		t.Errorf("expected a queue ticket to be attached, got nil")
	}
}

// TestCheckIn_InactiveFacility_EngineRejection_MapsTo409 (P-15c): if the
// engine still refuses generation for an inactive facility (e.g. a future
// caller that does not carry the check-in flag), the handler must answer
// 409 with an honest message — never a generic 500 — and the appointment
// must roll back to 'scheduled' so the citizen can retry.
func TestCheckIn_InactiveFacility_EngineRejection_MapsTo409(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	apptID, code, facID, cleanup := seedCheckinDataV2(t, pool)
	defer cleanup()

	if _, err := pool.Exec(context.Background(),
		`UPDATE facilities SET is_active = false WHERE id = $1`, facID); err != nil {
		t.Fatalf("deactivate facility: %v", err)
	}

	stub := &engineRuleQueueService{pool: pool, facilityActive: false, alwaysReject: true}
	h := NewBookingHandler(pool, nil).
		WithQueueService(stub).
		WithCheckinLimiter(limiter.NewRateLimiter(10, 1*time.Minute))

	rec := checkInViaHandler(t, h, apptID, code)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["error"] != "Fasilitas tidak aktif. Nomor antrean tidak dapat dibuat untuk fasilitas ini." {
		t.Errorf("expected honest inactive-facility message, got %v", body["error"])
	}

	var status string
	var ticketID *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, queue_ticket_id FROM appointments WHERE id = $1`, apptID,
	).Scan(&status, &ticketID); err != nil {
		t.Fatalf("read appointment: %v", err)
	}
	if status != "scheduled" {
		t.Errorf("expected rollback to 'scheduled', got %q", status)
	}
	if ticketID != nil {
		t.Errorf("expected no queue ticket attached, got %q", *ticketID)
	}
}

// TestBookAppointment_InactiveFacility_Rejected (P-15b): a NEW booking
// against a deactivated facility must stay rejected, even by a direct POST
// with a known schedule id — the citizen catalog/availability filter alone
// is bypassable, so the write path enforces it too. Control: the same
// booking succeeds while the facility is active.
func TestBookAppointment_InactiveFacility_Rejected(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	schedID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Inactive Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Inactive Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)
	defer func() {
		pool.Exec(ctx, `DELETE FROM appointments WHERE practitioner_schedule_id = $1`, schedID)
		pool.Exec(ctx, `DELETE FROM practitioner_schedules WHERE id = $1`, schedID)
		pool.Exec(ctx, `DELETE FROM service_units WHERE id = $1`, unitID)
		pool.Exec(ctx, `DELETE FROM facilities WHERE id = $1`, facID)
		pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
	}()

	h := NewBookingHandler(pool, nil)
	book := func(phone string) *httptest.ResponseRecorder {
		return bookViaHandler(t, h, map[string]any{
			"facility_id":              facID,
			"service_unit_id":          unitID,
			"practitioner_schedule_id": schedID,
			"patient_display_name":     "Pasien Uji",
			"patient_phone":            phone,
			"consent_given":            true,
			"appointment_time":         aptTime,
		})
	}

	// Control: booking succeeds while the facility is active.
	rec := book("081200001001")
	if rec.Code != http.StatusOK {
		t.Fatalf("control: expected 200 while active, got %d: %s", rec.Code, rec.Body.String())
	}

	// Deactivate the facility; the same booking must now be refused.
	if _, err := pool.Exec(ctx,
		`UPDATE facilities SET is_active = false WHERE id = $1`, facID); err != nil {
		t.Fatalf("deactivate facility: %v", err)
	}
	rec = book("081200001002")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for inactive facility, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["error"] != "Fasilitas tidak aktif." {
		t.Errorf("expected honest inactive-facility message, got %v", body["error"])
	}
}
