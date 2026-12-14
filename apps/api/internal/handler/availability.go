package handler

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
)

// Public slot availability (P-03).
//
// A citizen books by choosing a SLOT, not by typing a free time (Q1: slot
// mandatory, Q2: no schedule on a date means the service is closed that day,
// Q3: slots are merged per service unit + clock time, with no practitioner
// name — the practitioner catalog, P-12, does not exist yet). This file owns
// both halves of that contract: the read path (GET /api/v1/public/schedules)
// and the pure slot builder the read path and the tests share.
//
// Timezone: schedule_date is a WIB calendar day and start_time/end_time are
// wall-clock times in WIB (migration 0012 defines the service day in WIB,
// serviceDayWIB). The endpoint answers in WIB "HH:MM" strings and the slot
// start instant is computed in WIB, so a citizen in WIB sees the same clock
// the operator wrote. The booking handler converts the submitted RFC3339
// instant into WIB before comparing it against the same values.
//
// Merging: two schedule rows for the same unit that cover the same slot
// window (same start, same slot length) are ONE slot to the citizen, with
// their capacities added. That is the only merge that is honest — rows with
// different slot lengths produce different windows and stay separate slots.
// The response carries one `schedule_id` per slot: the first row (ordered by
// start_time, id) that still has room in that window, which is the id the
// client submits. The booking handler validates capacity against exactly
// that row, so a slot the display calls available can only 409 on a race
// (P-16, the non-atomic COUNT-then-INSERT — a follow-up, not this PR).
//
// P-12 note: the merge is per service unit, not per practitioner, and the
// response carries no practitioner field. When the practitioner catalog
// lands, a slot can gain an optional practitioner label without changing the
// slot identity (unit + start + length) or the booking contract.

// publicSlot is one bookable window on a WIB service day.
type publicSlot struct {
	StartTime  string `json:"start_time"`  // "09:00", WIB wall clock
	EndTime    string `json:"end_time"`    // "09:30", WIB wall clock
	Capacity   int    `json:"capacity"`    // summed capacity_per_slot of the merged rows
	Booked     int    `json:"booked"`      // active appointments inside the window
	Remaining  int    `json:"remaining"`   // capacity - booked, never negative on the wire
	Available  bool   `json:"available"`   // remaining > 0 and the slot has not started yet
	ScheduleID string `json:"schedule_id"` // row to submit; "" when no row has room
}

// publicAvailability is the GET /api/v1/public/schedules payload.
type publicAvailability struct {
	FacilityID    string       `json:"facility_id"`
	ServiceUnitID string       `json:"service_unit_id"`
	Date          string       `json:"date"` // YYYY-MM-DD, WIB service day
	Slots         []publicSlot `json:"slots"`
}

// scheduleSlotRow is one practitioner_schedules row projected for slot
// building, with its wall-clock times already reduced to minutes after WIB
// midnight.
type scheduleSlotRow struct {
	ID       string
	StartMin int
	EndMin   int
	SlotMin  int
	Capacity int
}

// parseDayMinutes parses a Postgres TIME text ("09:00:00", "09:00") into
// minutes after midnight. A malformed value is a data fault, reported as an
// error rather than silently read as midnight.
func parseDayMinutes(s string) (int, error) {
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Hour()*60 + t.Minute(), nil
		}
	}
	return 0, fmt.Errorf("invalid time of day %q", s)
}

// formatDayMinutes renders minutes after midnight as "HH:MM".
func formatDayMinutes(min int) string {
	return fmt.Sprintf("%02d:%02d", min/60, min%60)
}

// buildAvailabilitySlots merges schedule rows into display slots.
//
// rows arrive in SQL order (start_time, id); slots are returned sorted by
// start then length. booked maps schedule id -> slot-start minutes -> active
// appointment count inside that row's window. now is the instant to compare
// slot starts against (a slot that already started is not bookable); day is
// the WIB-midnight instant of the service day, so slot starts are computed
// in WIB even when now is UTC.
//
// Rows with a non-positive slot length or an empty window are skipped: the
// database CHECKs forbid them, so reaching one means corrupt data, and a
// corrupt row must not invent slots.
func buildAvailabilitySlots(day time.Time, rows []scheduleSlotRow, booked map[string]map[int]int, now time.Time) []publicSlot {
	type slotKey struct {
		start int
		dur   int
	}
	merged := map[slotKey]*publicSlot{}
	// scheduleID candidates per slot, in row order, for the "first row with
	// room" pick below. A map iteration would randomise it.
	candidates := map[slotKey][]scheduleSlotRow{}
	// Per-row remaining, computed once so the pick is consistent with the
	// merged remaining shown to the citizen.
	type rowSlotKey struct {
		id    string
		start int
	}
	rowRemaining := map[rowSlotKey]int{}

	for _, row := range rows {
		if row.SlotMin <= 0 || row.EndMin <= row.StartMin {
			continue
		}
		for start := row.StartMin; start+row.SlotMin <= row.EndMin; start += row.SlotMin {
			count := 0
			if byStart, ok := booked[row.ID]; ok {
				count = byStart[start]
			}
			remaining := row.Capacity - count
			rowRemaining[rowSlotKey{id: row.ID, start: start}] = remaining

			key := slotKey{start: start, dur: row.SlotMin}
			slot, ok := merged[key]
			if !ok {
				slot = &publicSlot{
					StartTime: formatDayMinutes(start),
					EndTime:   formatDayMinutes(start + row.SlotMin),
				}
				merged[key] = slot
			}
			slot.Capacity += row.Capacity
			slot.Booked += count
			candidates[key] = append(candidates[key], row)
		}
	}

	keys := make([]slotKey, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].start != keys[j].start {
			return keys[i].start < keys[j].start
		}
		return keys[i].dur < keys[j].dur
	})

	slots := make([]publicSlot, 0, len(keys))
	for _, k := range keys {
		slot := merged[k]
		slot.Remaining = slot.Capacity - slot.Booked
		if slot.Remaining < 0 {
			slot.Remaining = 0
		}
		// First row (in SQL order) that still has room in this window is
		// the id the client submits. A row that is full contributes its
		// capacity to the merged total but can never be the submitted id —
		// otherwise the display would promise a slot the booking then 409s.
		for _, row := range candidates[k] {
			if rowRemaining[rowSlotKey{id: row.ID, start: k.start}] > 0 {
				slot.ScheduleID = row.ID
				break
			}
		}
		slotStart := day.Add(time.Duration(k.start) * time.Minute)
		slot.Available = slot.Remaining > 0 && slotStart.After(now)
		slots = append(slots, *slot)
	}
	return slots
}

// ListPublicSchedules returns the bookable slots for one facility + service
// unit on one WIB service day: GET /api/v1/public/schedules?facility_id=…
// &service_unit_id=…&date=YYYY-MM-DD. No authentication required.
//
// An empty `slots` array is a real answer, not an error: it means the service
// is closed that day (Q2, fail-closed) and the client shows the closed-day
// message. A missing facility or unit, or a malformed date, is a 400/404.
// A past date is a 400 — the client never asks for one (its date picker has
// min=today) and a past day has no bookable slots by construction.
func (h *CatalogHandler) ListPublicSchedules(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	facilityID := r.URL.Query().Get("facility_id")
	serviceUnitID := r.URL.Query().Get("service_unit_id")
	if _, err := uuid.Parse(facilityID); err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		return
	}
	if _, err := uuid.Parse(serviceUnitID); err != nil {
		writeError(w, http.StatusBadRequest, "ID unit layanan tidak valid.")
		return
	}

	// The service day, defaulting to today in WIB. resolveServiceDay is the
	// same resolver the admin queue board uses, so "today" means the same
	// day on both surfaces.
	dayStart, dayEnd, err := resolveServiceDay(r.URL.Query().Get("date"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "Format tanggal tidak valid. Gunakan format tahun-bulan-tanggal, contoh 2026-12-14.")
		return
	}
	if dayStart.Before(serviceDayStart(time.Now())) {
		writeError(w, http.StatusBadRequest, "Tanggal sudah lewat.")
		return
	}
	date := dayStart.Format("2006-01-02")

	// The facility must be a real, active, non-demo facility, and the unit
	// must belong to it — the same visibility rule as the public catalog.
	// A demo facility's schedules are demo data and must never be bookable
	// through the public surface.
	var facilityOK, unitOK bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM facilities WHERE id = $1 AND is_active = true AND NOT is_demo),
		        EXISTS(SELECT 1 FROM service_units WHERE id = $2 AND facility_id = $1 AND is_active = true)`,
		facilityID, serviceUnitID).Scan(&facilityOK, &unitOK); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memverifikasi fasilitas.")
		return
	}
	if !facilityOK {
		writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
		return
	}
	if !unitOK {
		writeError(w, http.StatusNotFound, "Unit layanan tidak ditemukan.")
		return
	}

	rows, err := h.pool.Query(ctx,
		`SELECT id, start_time::text, end_time::text, slot_minutes, capacity_per_slot
		 FROM practitioner_schedules
		 WHERE facility_id = $1 AND service_unit_id = $2
		   AND schedule_date = $3 AND is_active = true
		 ORDER BY start_time, id`,
		facilityID, serviceUnitID, date)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data jadwal.")
		return
	}
	defer rows.Close()

	var schedRows []scheduleSlotRow
	var schedIDs []string
	for rows.Next() {
		var row scheduleSlotRow
		var startText, endText string
		if err := rows.Scan(&row.ID, &startText, &endText, &row.SlotMin, &row.Capacity); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data jadwal.")
			return
		}
		startMin, err := parseDayMinutes(startText)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data jadwal.")
			return
		}
		endMin, err := parseDayMinutes(endText)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data jadwal.")
			return
		}
		row.StartMin, row.EndMin = startMin, endMin
		schedRows = append(schedRows, row)
		schedIDs = append(schedIDs, row.ID)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membaca data jadwal.")
		return
	}

	// Active appointments on these schedules inside the service day, counted
	// per (schedule, slot window) in Go: the window a legacy off-grid
	// appointment falls into is the one it overlaps, so the count a citizen
	// sees can only overstate how full a slot is, never understate it.
	booked := map[string]map[int]int{}
	if len(schedIDs) > 0 {
		apptRows, err := h.pool.Query(ctx,
			`SELECT practitioner_schedule_id, appointment_time
			 FROM appointments
			 WHERE practitioner_schedule_id = ANY($1)
			   AND appointment_time >= $2 AND appointment_time < $3
			   AND status NOT IN ('cancelled', 'no_show')`,
			schedIDs, dayStart, dayEnd)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal memeriksa ketersediaan slot.")
			return
		}
		defer apptRows.Close()
		byID := map[string]scheduleSlotRow{}
		for _, row := range schedRows {
			byID[row.ID] = row
		}
		for apptRows.Next() {
			var schedID string
			var aptTime time.Time
			if err := apptRows.Scan(&schedID, &aptTime); err != nil {
				writeError(w, http.StatusInternalServerError, "Gagal memeriksa ketersediaan slot.")
				return
			}
			row, ok := byID[schedID]
			if !ok || row.SlotMin <= 0 {
				continue
			}
			wib := aptTime.In(serviceDayWIB)
			aptMin := wib.Hour()*60 + wib.Minute()
			if aptMin < row.StartMin || aptMin >= row.EndMin {
				continue
			}
			slotStart := row.StartMin + ((aptMin-row.StartMin)/row.SlotMin)*row.SlotMin
			if booked[schedID] == nil {
				booked[schedID] = map[int]int{}
			}
			booked[schedID][slotStart]++
		}
		if err := apptRows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal memeriksa ketersediaan slot.")
			return
		}
	}

	slots := buildAvailabilitySlots(dayStart, schedRows, booked, time.Now())
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": publicAvailability{
			FacilityID:    facilityID,
			ServiceUnitID: serviceUnitID,
			Date:          date,
			Slots:         slots,
		},
	})
}

// serviceDayStart returns the WIB-midnight instant of the service day
// containing t. serviceDayRange is the canonical definition; this is only
// its first element, named so the past-date comparison reads as one.
func serviceDayStart(t time.Time) time.Time {
	start, _ := serviceDayRange(t)
	return start
}
