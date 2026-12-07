package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------------------------------------------------------------------------
// P-16: booking capacity must be atomic.
//
// The old BookAppointment did COUNT then INSERT with no transaction, so two
// concurrent submits for the last seat both saw count < capacity and both
// inserted. The fix holds a row lock on the schedule (SELECT ... FOR UPDATE)
// inside one transaction covering the count and the insert. These tests fire
// parallel submits at the same slot and assert exactly capacity wins.
//
// They run against a throwaway test_scope schema (newScopeTestPool) and skip
// when DATABASE_URL is unset, like the other scope suites. Every goroutine
// uses a distinct patient phone: uq_active_booking_per_patient_day allows
// only one active booking per patient per facility per WIB day, so a shared
// phone would measure that index instead of the slot capacity.
// ---------------------------------------------------------------------------

// seedCapacitySchedule seeds org + facility + unit + one schedule row for
// tomorrow 09:00–12:00 WIB, 30-minute slots, with the given per-slot
// capacity. Returns the ids and the RFC3339 instant of the 10:00 WIB slot.
func seedCapacitySchedule(t *testing.T, pool *pgxpool.Pool, capacity int) (facID, unitID, schedID, aptTime string) {
	t.Helper()
	ctx := context.Background()
	orgID := uuid.NewString()
	facID = uuid.NewString()
	unitID = uuid.NewString()
	schedID = uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Capacity Org (synthetic)", "Jawa Barat")
	seedOrgFacility(ctx, pool, facID, "Capacity Facility", orgID)
	seedOrgServiceUnit(ctx, pool, unitID, facID, "Poli Umum", "PU")
	date, aptTime := tomorrowSlot()
	seedOrgSchedule(ctx, pool, schedID, facID, unitID, date)
	if capacity != 3 {
		if _, err := pool.Exec(ctx,
			`UPDATE practitioner_schedules SET capacity_per_slot = $1 WHERE id = $2`,
			capacity, schedID); err != nil {
			t.Fatalf("set capacity: %v", err)
		}
	}
	return facID, unitID, schedID, aptTime
}

// countActiveInSlot counts non-cancelled appointments for a schedule in the
// 30-minute window starting at the given RFC3339 instant.
func countActiveInSlot(t *testing.T, pool *pgxpool.Pool, schedID, aptRFC3339 string) int {
	t.Helper()
	slotFrom, err := time.Parse(time.RFC3339, aptRFC3339)
	if err != nil {
		t.Fatalf("parse slot start: %v", err)
	}
	slotTo := slotFrom.Add(30 * time.Minute)
	var count int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM appointments
		  WHERE practitioner_schedule_id = $1
		    AND appointment_time >= $2
		    AND appointment_time < $3
		    AND status NOT IN ('cancelled', 'no_show')`,
		schedID, slotFrom, slotTo).Scan(&count); err != nil {
		t.Fatalf("count slot: %v", err)
	}
	return count
}

// runConcurrentBookings fires n parallel BookAppointment submits for the
// same slot (distinct phones) through one shared start gate, so the
// requests overlap instead of running sequentially. Returns the number of
// 200s, the number of 409s that say the slot is full, and the number of
// any other response.
func runConcurrentBookings(t *testing.T, h *BookingHandler, facID, unitID, schedID, aptTime string, n int) (ok, full, other int) {
	t.Helper()
	var okCount, fullCount, otherCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			rec := bookViaHandler(t, h, map[string]any{
				"facility_id":              facID,
				"service_unit_id":          unitID,
				"practitioner_schedule_id": schedID,
				"patient_display_name":     "Pasien Uji",
				"patient_phone":            fmt.Sprintf("08120000%04d", idx),
				"consent_given":            true,
				"appointment_time":         aptTime,
			})
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				var body map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				if body["error"] == "Slot jadwal sudah penuh. Silakan pilih jadwal lain." {
					fullCount.Add(1)
				} else {
					otherCount.Add(1)
					t.Logf("goroutine %d: 409 with unexpected error %v", idx, body["error"])
				}
			default:
				otherCount.Add(1)
				t.Logf("goroutine %d: unexpected status %d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	close(start)
	wg.Wait()
	return int(okCount.Load()), int(fullCount.Load()), int(otherCount.Load())
}

func TestBookAppointment_ConcurrentCapacityOne_ExactlyOneWins(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 1)
	h := NewBookingHandler(pool, nil)

	const n = 10
	ok, full, other := runConcurrentBookings(t, h, facID, unitID, schedID, aptTime, n)
	if ok != 1 {
		t.Errorf("expected exactly 1 success for capacity 1, got %d of %d", ok, n)
	}
	if full != n-1 {
		t.Errorf("expected %d slot-full 409s, got %d", n-1, full)
	}
	if other != 0 {
		t.Errorf("expected 0 other responses, got %d", other)
	}
	if got := countActiveInSlot(t, pool, schedID, aptTime); got != 1 {
		t.Errorf("expected exactly 1 active appointment in the slot, got %d", got)
	}
}

func TestBookAppointment_ConcurrentCapacityTwo_ExactlyTwoWin(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 2)
	h := NewBookingHandler(pool, nil)

	const n = 10
	ok, full, other := runConcurrentBookings(t, h, facID, unitID, schedID, aptTime, n)
	if ok != 2 {
		t.Errorf("expected exactly 2 successes for capacity 2, got %d of %d", ok, n)
	}
	if full != n-2 {
		t.Errorf("expected %d slot-full 409s, got %d", n-2, full)
	}
	if other != 0 {
		t.Errorf("expected 0 other responses, got %d", other)
	}
	if got := countActiveInSlot(t, pool, schedID, aptTime); got != 2 {
		t.Errorf("expected exactly 2 active appointments in the slot, got %d", got)
	}
}

// Two slots on the same schedule keep their own seats: the row lock
// serializes the bookings but the capacity is enforced per slot window, so
// one full 10:00 slot must not consume the 10:30 slot (and vice versa).
func TestBookAppointment_ConcurrentTwoSlots_EachSlotGetsItsSeat(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 1)
	slot2, err := time.Parse(time.RFC3339, aptTime)
	if err != nil {
		t.Fatalf("parse slot start: %v", err)
	}
	aptTime2 := slot2.Add(30 * time.Minute).Format(time.RFC3339)
	h := NewBookingHandler(pool, nil)

	var okCount, fullCount, otherCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	const perSlot = 5
	wg.Add(2 * perSlot)
	for s, slot := range []string{aptTime, aptTime2} {
		for i := 0; i < perSlot; i++ {
			go func(slotIdx, idx int, slotTime string) {
				defer wg.Done()
				<-start
				rec := bookViaHandler(t, h, map[string]any{
					"facility_id":              facID,
					"service_unit_id":          unitID,
					"practitioner_schedule_id": schedID,
					"patient_display_name":     "Pasien Uji",
					"patient_phone":            fmt.Sprintf("08120001%02d%01d", slotIdx, idx),
					"consent_given":            true,
					"appointment_time":         slotTime,
				})
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusConflict:
					var body map[string]any
					_ = json.Unmarshal(rec.Body.Bytes(), &body)
					if body["error"] == "Slot jadwal sudah penuh. Silakan pilih jadwal lain." {
						fullCount.Add(1)
					} else {
						otherCount.Add(1)
						t.Logf("slot %d goroutine %d: 409 with unexpected error %v", slotIdx, idx, body["error"])
					}
				default:
					otherCount.Add(1)
					t.Logf("slot %d goroutine %d: unexpected status %d: %s", slotIdx, idx, rec.Code, rec.Body.String())
				}
			}(s, i, slot)
		}
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 2 {
		t.Errorf("expected exactly 2 successes (one per slot), got %d", okCount.Load())
	}
	if fullCount.Load() != 2*perSlot-2 {
		t.Errorf("expected %d slot-full 409s, got %d", 2*perSlot-2, fullCount.Load())
	}
	if otherCount.Load() != 0 {
		t.Errorf("expected 0 other responses, got %d", otherCount.Load())
	}
	if got := countActiveInSlot(t, pool, schedID, aptTime); got != 1 {
		t.Errorf("10:00 slot: expected 1 active appointment, got %d", got)
	}
	if got := countActiveInSlot(t, pool, schedID, aptTime2); got != 1 {
		t.Errorf("10:30 slot: expected 1 active appointment, got %d", got)
	}
}

// The same patient booking twice on the same facility-day hits
// uq_active_booking_per_patient_day. Serialized by the schedule lock, the
// second insert deterministically fails the unique index; it must be
// answered 409 (a user error), not 500.
func TestBookAppointment_DuplicateSamePatientSameDay_Returns409(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)
	h := NewBookingHandler(pool, nil)

	body := map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Andi",
		"patient_phone":            "081234567890",
		"consent_given":            true,
		"appointment_time":         aptTime,
	}
	if rec := bookViaHandler(t, h, body); rec.Code != http.StatusOK {
		t.Fatalf("first booking status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	rec := bookViaHandler(t, h, body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second booking status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("Anda sudah memiliki janji temu di fasilitas ini pada hari tersebut.")) {
		t.Errorf("expected duplicate-patient message, got %s", rec.Body.String())
	}
	if got := countActiveInSlot(t, pool, schedID, aptTime); got != 1 {
		t.Errorf("expected exactly 1 active appointment in the slot, got %d", got)
	}
}
