package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// P-03 slot availability: pure slot builder + public endpoint + booking
// window validation.
//
// The builder tests run without a database. The handler tests use the
// throwaway test_scope schema (newScopeTestPool) and skip when DATABASE_URL
// is unset, like the other scope suites.
// ---------------------------------------------------------------------------

func TestParseDayMinutes(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"09:00:00", 540, true},
		{"09:30", 570, true},
		{"00:00:00", 0, true},
		{"23:59:00", 1439, true},
		// Go's parser accepts a one-digit hour; harmless here, because
		// Postgres TIME::text always emits zero-padded "09:00:00".
		{"9:00", 540, true},
		{"25:00:00", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, err := parseDayMinutes(c.in)
		if c.ok && (err != nil || got != c.want) {
			t.Errorf("parseDayMinutes(%q) = %d, %v; want %d, nil", c.in, got, err, c.want)
		}
		if !c.ok && err == nil {
			t.Errorf("parseDayMinutes(%q) = %d, nil; want an error", c.in, got)
		}
	}
}

func TestBuildAvailabilitySlots(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, serviceDayWIB)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) // before the day

	rows := []scheduleSlotRow{
		{ID: "sched-a", StartMin: 9 * 60, EndMin: 12 * 60, SlotMin: 30, Capacity: 3},
	}
	slots := buildAvailabilitySlots(day, rows, nil, now)
	if len(slots) != 6 {
		t.Fatalf("expected 6 slots for 09:00-12:00 at 30 min, got %d", len(slots))
	}
	if slots[0].StartTime != "09:00" || slots[0].EndTime != "09:30" {
		t.Errorf("first slot = %s-%s, want 09:00-09:30", slots[0].StartTime, slots[0].EndTime)
	}
	if slots[5].StartTime != "11:30" || slots[5].EndTime != "12:00" {
		t.Errorf("last slot = %s-%s, want 11:30-12:00", slots[5].StartTime, slots[5].EndTime)
	}
	for _, s := range slots {
		if s.Capacity != 3 || s.Booked != 0 || s.Remaining != 3 || !s.Available || s.ScheduleID != "sched-a" {
			t.Errorf("slot %+v: want capacity 3, remaining 3, available, schedule sched-a", s)
		}
	}
}

func TestBuildAvailabilitySlots_MergesOverlappingRows(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, serviceDayWIB)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	// Two rows covering the same window: one slot per grid step, capacities
	// added, and the submitted id is the row that still has room.
	rows := []scheduleSlotRow{
		{ID: "sched-a", StartMin: 9 * 60, EndMin: 10 * 60, SlotMin: 30, Capacity: 1},
		{ID: "sched-b", StartMin: 9 * 60, EndMin: 10 * 60, SlotMin: 30, Capacity: 2},
	}
	booked := map[string]map[int]int{
		"sched-a": {9 * 60: 1}, // row A full at 09:00
	}
	slots := buildAvailabilitySlots(day, rows, booked, now)
	if len(slots) != 2 {
		t.Fatalf("expected 2 merged slots, got %d", len(slots))
	}
	first := slots[0]
	if first.Capacity != 3 || first.Booked != 1 || first.Remaining != 2 {
		t.Errorf("09:00 slot = capacity %d booked %d remaining %d, want 3/1/2",
			first.Capacity, first.Booked, first.Remaining)
	}
	if first.ScheduleID != "sched-b" {
		t.Errorf("09:00 schedule_id = %q, want sched-b (the row with room)", first.ScheduleID)
	}
	if !first.Available {
		t.Errorf("09:00 slot should be available")
	}
}

func TestBuildAvailabilitySlots_FullSlotHasNoScheduleID(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, serviceDayWIB)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	rows := []scheduleSlotRow{
		{ID: "sched-a", StartMin: 9 * 60, EndMin: 10 * 60, SlotMin: 30, Capacity: 1},
	}
	booked := map[string]map[int]int{
		"sched-a": {9 * 60: 1, 9*60 + 30: 1},
	}
	slots := buildAvailabilitySlots(day, rows, booked, now)
	if len(slots) != 2 {
		t.Fatalf("expected 2 slots, got %d", len(slots))
	}
	for _, s := range slots {
		if s.Available || s.Remaining != 0 || s.ScheduleID != "" {
			t.Errorf("full slot %+v: want unavailable, remaining 0, no schedule_id", s)
		}
	}
}

func TestBuildAvailabilitySlots_PastSlotsUnavailable(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, serviceDayWIB)
	// 09:45 WIB on the day itself: 09:00 and 09:30 have started, 10:00 has not.
	now := time.Date(2026, 12, 1, 9, 45, 0, 0, serviceDayWIB)

	rows := []scheduleSlotRow{
		{ID: "sched-a", StartMin: 9 * 60, EndMin: 12 * 60, SlotMin: 30, Capacity: 3},
	}
	slots := buildAvailabilitySlots(day, rows, nil, now)
	if len(slots) != 6 {
		t.Fatalf("expected 6 slots, got %d", len(slots))
	}
	for _, s := range slots {
		switch s.StartTime {
		case "09:00", "09:30":
			if s.Available {
				t.Errorf("slot %s should be unavailable (already started)", s.StartTime)
			}
		case "10:00", "10:30", "11:00", "11:30":
			if !s.Available {
				t.Errorf("slot %s should be available", s.StartTime)
			}
		}
	}
}

func TestBuildAvailabilitySlots_SkipsDegenerateRows(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, serviceDayWIB)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	rows := []scheduleSlotRow{
		{ID: "bad-zero", StartMin: 9 * 60, EndMin: 10 * 60, SlotMin: 0, Capacity: 3},
		{ID: "bad-empty", StartMin: 10 * 60, EndMin: 10 * 60, SlotMin: 30, Capacity: 3},
		{ID: "good", StartMin: 9 * 60, EndMin: 10 * 60, SlotMin: 30, Capacity: 2},
	}
	slots := buildAvailabilitySlots(day, rows, nil, now)
	if len(slots) != 2 {
		t.Fatalf("expected 2 slots from the one valid row, got %d: %+v", len(slots), slots)
	}
}

func TestListPublicSchedules_ReturnsSlots(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	schedID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Availability Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Availability Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, _ := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)

	h := NewCatalogHandler(pool)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/public/schedules?facility_id="+facID+"&service_unit_id="+unitID+"&date="+date, nil)
	rec := httptest.NewRecorder()
	h.ListPublicSchedules(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data publicAvailability `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if resp.Data.Date != date || resp.Data.FacilityID != facID || resp.Data.ServiceUnitID != unitID {
		t.Fatalf("unexpected availability header: %+v", resp.Data)
	}
	if len(resp.Data.Slots) != 6 {
		t.Fatalf("expected 6 slots, got %d: %+v", len(resp.Data.Slots), resp.Data.Slots)
	}
	for _, s := range resp.Data.Slots {
		if s.Capacity != 3 || s.Remaining != 3 || !s.Available || s.ScheduleID != schedID {
			t.Errorf("slot %+v: want capacity 3, remaining 3, available, schedule %s", s, schedID)
		}
	}
}

func TestListPublicSchedules_BookedReducesRemaining(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	schedID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Availability Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Availability Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)

	// Two active appointments at 10:00 WIB tomorrow, different phones (the
	// per-patient-per-day unique index forbids the same phone twice).
	for i, phone := range []string{"085511110001", "085511110002"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO appointments (id, facility_id, service_unit_id, practitioner_schedule_id,
			        appointment_time, status, patient_display_name, patient_phone, checkin_code, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, 'scheduled', 'Pasien Uji', $6, 'CODE12', NOW(), NOW())`,
			uuid.NewString(), facID, unitID, schedID, aptTime, phone); err != nil {
			t.Fatalf("seed appointment %d: %v", i, err)
		}
	}

	h := NewCatalogHandler(pool)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/public/schedules?facility_id="+facID+"&service_unit_id="+unitID+"&date="+date, nil)
	rec := httptest.NewRecorder()
	h.ListPublicSchedules(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data publicAvailability `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for i := range resp.Data.Slots {
		if resp.Data.Slots[i].StartTime == "10:00" {
			s := resp.Data.Slots[i]
			if s.Booked != 2 || s.Remaining != 1 || !s.Available {
				t.Errorf("10:00 slot = booked %d remaining %d available %v, want 2/1/true",
					s.Booked, s.Remaining, s.Available)
			}
		}
		if resp.Data.Slots[i].StartTime == "09:00" {
			if resp.Data.Slots[i].Booked != 0 {
				t.Errorf("09:00 slot booked = %d, want 0", resp.Data.Slots[i].Booked)
			}
		}
	}
}

func TestListPublicSchedules_NoSchedulesMeansClosed(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Availability Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Availability Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	// No schedule seeded: the service is closed that day (Q2).
	date, _ := tomorrowSlot()

	h := NewCatalogHandler(pool)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/public/schedules?facility_id="+facID+"&service_unit_id="+unitID+"&date="+date, nil)
	rec := httptest.NewRecorder()
	h.ListPublicSchedules(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data publicAvailability `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.Slots == nil || len(resp.Data.Slots) != 0 {
		t.Errorf("expected an empty slots array for a closed day, got %+v", resp.Data.Slots)
	}
}

func TestListPublicSchedules_Validation(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	h := NewCatalogHandler(pool)

	// The "valid date" cases must use a date that is always in the future:
	// a hardcoded date becomes a past date the day after it is written and
	// then trips the past-date validation (400) before the lookup under test
	// (2026-12-01 did exactly that on 2026-12-02). tomorrowSlot is the
	// existing helper for this in this package.
	tomorrow, _ := tomorrowSlot()

	cases := []struct {
		name string
		url  string
		want int
	}{
		{"bad facility uuid", "/api/v1/public/schedules?facility_id=x&service_unit_id=" + uuid.NewString() + "&date=" + tomorrow, http.StatusBadRequest},
		{"bad unit uuid", "/api/v1/public/schedules?facility_id=" + uuid.NewString() + "&service_unit_id=x&date=" + tomorrow, http.StatusBadRequest},
		{"bad date", "/api/v1/public/schedules?facility_id=" + uuid.NewString() + "&service_unit_id=" + uuid.NewString() + "&date=01-12-2026", http.StatusBadRequest},
		{"past date", "/api/v1/public/schedules?facility_id=" + uuid.NewString() + "&service_unit_id=" + uuid.NewString() + "&date=2000-01-01", http.StatusBadRequest},
		{"unknown facility", "/api/v1/public/schedules?facility_id=" + uuid.NewString() + "&service_unit_id=" + uuid.NewString() + "&date=" + tomorrow, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.url, nil)
			rec := httptest.NewRecorder()
			h.ListPublicSchedules(rec, req)
			if rec.Code != c.want {
				t.Errorf("status=%d want %d: %s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// --- DB-backed booking window validation ----------------------------------

func bookViaHandler(t *testing.T, h *BookingHandler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/appointments", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.BookAppointment(rec, req)
	return rec
}

func TestBookAppointment_RequiresSchedule(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Booking Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Booking Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	_, aptTime := tomorrowSlot()

	h := NewBookingHandler(pool, nil)
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":          facID,
		"service_unit_id":      unitID,
		"patient_display_name": "Andi",
		"patient_phone":        "081234567890",
		"consent_given":        true,
		"appointment_time":     aptTime,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("schedule-less booking status=%d want 400: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("Jadwal wajib dipilih")) {
		t.Errorf("expected 'Jadwal wajib dipilih', got %s", rec.Body.String())
	}
}

func TestBookAppointment_WindowValidation(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	schedID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Booking Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Booking Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)

	h := NewBookingHandler(pool, nil)
	base := func() map[string]any {
		return map[string]any{
			"facility_id":              facID,
			"service_unit_id":          unitID,
			"practitioner_schedule_id": schedID,
			"patient_display_name":     "Andi",
			"patient_phone":            "081234567890",
			"consent_given":            true,
			"appointment_time":         aptTime,
		}
	}

	// Valid: tomorrow 10:00 WIB on the grid.
	if rec := bookViaHandler(t, h, base()); rec.Code != http.StatusOK {
		t.Fatalf("valid booking status=%d want 200: %s", rec.Code, rec.Body.String())
	}

	// Wrong date: same clock time, the day after the schedule.
	dayAfter := time.Now().In(serviceDayWIB).AddDate(0, 0, 2)
	wrongDate := time.Date(dayAfter.Year(), dayAfter.Month(), dayAfter.Day(), 10, 0, 0, 0, serviceDayWIB)
	b := base()
	b["appointment_time"] = wrongDate.Format(time.RFC3339)
	b["patient_phone"] = "081234567891"
	if rec := bookViaHandler(t, h, b); rec.Code != http.StatusBadRequest {
		t.Errorf("wrong-date booking status=%d want 400: %s", rec.Code, rec.Body.String())
	}

	// 03:00 on the scheduled date: outside the 09:00-12:00 window.
	day := time.Now().In(serviceDayWIB).AddDate(0, 0, 1)
	early := time.Date(day.Year(), day.Month(), day.Day(), 3, 0, 0, 0, serviceDayWIB)
	b = base()
	b["appointment_time"] = early.Format(time.RFC3339)
	b["patient_phone"] = "081234567892"
	if rec := bookViaHandler(t, h, b); rec.Code != http.StatusBadRequest {
		t.Errorf("03:00 booking status=%d want 400: %s", rec.Code, rec.Body.String())
	}

	// Off-grid: 09:15 is inside the hours but not a slot start.
	offGrid := time.Date(day.Year(), day.Month(), day.Day(), 9, 15, 0, 0, serviceDayWIB)
	b = base()
	b["appointment_time"] = offGrid.Format(time.RFC3339)
	b["patient_phone"] = "081234567893"
	if rec := bookViaHandler(t, h, b); rec.Code != http.StatusBadRequest {
		t.Errorf("off-grid booking status=%d want 400: %s", rec.Code, rec.Body.String())
	}

	// Unknown schedule id.
	b = base()
	b["practitioner_schedule_id"] = uuid.NewString()
	b["patient_phone"] = "081234567894"
	if rec := bookViaHandler(t, h, b); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown-schedule booking status=%d want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestBookAppointment_ScheduleFromAnotherFacilityRejected(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facA := uuid.NewString()
	facB := uuid.NewString()
	unitA := uuid.NewString()
	schedB := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Booking Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facA, "Booking Facility A", orgID)
	seedOrgFacility(ctx, pool, facB, "Booking Facility B", orgID)
	seedOrgServiceUnit(ctx, pool, unitA, facA, "Poli Umum", "PU")
	unitB := uuid.NewString()
	seedOrgServiceUnit(ctx, pool, unitB, facB, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedB, facB, unitB, date)

	h := NewBookingHandler(pool, nil)
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facA,
		"service_unit_id":          unitA,
		"practitioner_schedule_id": schedB,
		"patient_display_name":     "Andi",
		"patient_phone":            "081234567890",
		"consent_given":            true,
		"appointment_time":         aptTime,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-facility schedule status=%d want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestBookAppointment_FullSlotReturns409(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	orgID := uuid.NewString()
	facID := uuid.NewString()
	unitID := uuid.NewString()
	schedID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Booking Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Booking Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)

	h := NewBookingHandler(pool, nil)
	// Capacity is 3: three distinct phones fill the 10:00 slot.
	for i := 0; i < 3; i++ {
		phone := "08551112000" + string(rune('1'+i))
		rec := bookViaHandler(t, h, map[string]any{
			"facility_id":              facID,
			"service_unit_id":          unitID,
			"practitioner_schedule_id": schedID,
			"patient_display_name":     "Andi",
			"patient_phone":            phone,
			"consent_given":            true,
			"appointment_time":         aptTime,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("fill booking %d status=%d want 200: %s", i, rec.Code, rec.Body.String())
		}
	}
	// Fourth booking at the same slot: 409.
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Budi",
		"patient_phone":            "085511120099",
		"consent_given":            true,
		"appointment_time":         aptTime,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("over-capacity booking status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("Slot jadwal sudah penuh")) {
		t.Errorf("expected 'Slot jadwal sudah penuh', got %s", rec.Body.String())
	}
}
