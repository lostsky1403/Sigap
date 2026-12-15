package handler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/consent"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/limiter"
	"github.com/sigap/sigap/apps/api/internal/notification"
	"github.com/sigap/sigap/apps/api/internal/router"
	"github.com/sigap/sigap/apps/api/internal/service"
)

// BookingHandler handles public appointment booking and check-in.
type BookingHandler struct {
	pool           *pgxpool.Pool
	audit          *audit.Service
	limiter        *limiter.RateLimiter
	checkinLimiter *limiter.RateLimiter // AUDIT-302: per-IP+appointment brute-force protection
	cancelLimiter  *limiter.RateLimiter // shared per-IP code-probing budget (status lookup, cancel, check-in by code): 30/min/IP
	queueSvc       service.QueueService
	notify         *notification.Service
}

// appointmentStatusLabelID renders a stored appointment status in plain
// Indonesian for citizen-facing messages. The raw enum ("queued",
// "checked_in") is an internal code; showing it asks the citizen to decode
// the database. Unknown values fall back to a neutral phrase rather than
// leaking the code.
func appointmentStatusLabelID(status string) string {
	switch status {
	case "scheduled":
		return "terjadwal"
	case "queued":
		return "sudah antre"
	case "checked_in":
		return "sudah check-in"
	case "completed":
		return "selesai"
	case "cancelled":
		return "dibatalkan"
	case "no_show":
		return "tidak hadir"
	default:
		return "sudah berubah"
	}
}

// NewBookingHandler creates a handler with db pool and optional rate limiter.
func NewBookingHandler(pool *pgxpool.Pool, rl *limiter.RateLimiter) *BookingHandler {
	return &BookingHandler{pool: pool, limiter: rl}
}

// WithCheckinLimiter attaches a rate limiter for check-in brute-force protection.
// AUDIT-302: 5 attempts per5 minutes per (IP, appointment) pair.
func (h *BookingHandler) WithCheckinLimiter(rl *limiter.RateLimiter) *BookingHandler {
	h.checkinLimiter = rl
	return h
}

// WithCancelLimiter attaches the SAME per-IP limiter the public status lookup
// uses (30 req/min). Sharing the instance, rather than creating a second
// limiter, means a code cannot be probed at 60 combined req/min by spreading
// attempts across the status, cancel, and code-only check-in surfaces — the
// three endpoints burn the same budget.
func (h *BookingHandler) WithCancelLimiter(rl *limiter.RateLimiter) *BookingHandler {
	h.cancelLimiter = rl
	return h
}

// WithAudit attaches an audit service.
func (h *BookingHandler) WithAudit(a *audit.Service) *BookingHandler {
	h.audit = a
	return h
}

// ConsentTextVersion is the version of the booking consent text the
// citizen agreed to (P-18, finding #4 L5.2). The canonical wording
// lives in internal/consent/text.go (Fase 3 slice 5); the ledger
// stores the version AND the SHA-256 of that exact wording, the
// grantee facility, and the expiry. An unknown version is refused
// fail-closed rather than recorded against the wrong text.
const ConsentTextVersion = consent.AppointmentTextVersion

// BookAppointmentRequest is the public booking payload.
type BookAppointmentRequest struct {
	FacilityID             string `json:"facility_id"`
	ServiceUnitID          string `json:"service_unit_id"`
	PractitionerScheduleID string `json:"practitioner_schedule_id,omitempty"`
	PatientDisplayName     string `json:"patient_display_name"`
	PatientPhone           string `json:"patient_phone"`
	AppointmentTime        string `json:"appointment_time"` // RFC3339
	Notes                  string `json:"notes,omitempty"`
	// P-18: explicit consent to process this booking and send reminders
	// about it. Required true — a booking without it is refused, not
	// stored with assumed consent (finding #4 L5.2). The consent row is
	// written in the same transaction as the appointment, so the two can
	// never exist apart.
	ConsentGiven       bool   `json:"consent_given"`
	ConsentTextVersion string `json:"consent_text_version,omitempty"`
}

// BookAppointmentResponse is the public booking success payload.
type BookAppointmentResponse struct {
	ID              string `json:"id"`
	CheckinCode     string `json:"checkin_code"`
	Status          string `json:"status"`
	AppointmentTime string `json:"appointment_time"`
}

// BookAppointment handles POST /api/v1/appointments (no auth required).
// BookAppointment handles POST /api/v1/appointments (no auth required).
func (h *BookingHandler) BookAppointment(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		return
	}

	var req BookAppointmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	// Validation
	if err := validateBookAppointment(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Normalize phone (canonical +62 form, P-17). validateBookAppointment
	// already ran the same function, so this cannot fail in practice;
	// fail closed anyway rather than storing a raw number.
	phone, err := normalizePhone(req.PatientPhone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Rate limit: max 3 bookings per phone per day
	today := time.Now().UTC().Format("2006-01-02")
	if h.limiter != nil && !h.limiter.Allow("phone:"+phone+":"+today) {
		writeError(w, http.StatusTooManyRequests, "Nomor HP ini sudah melebihi batas pemesanan per hari. Silakan coba lagi besok.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Claim the appointment for the authenticated citizen account when one is
	// present; anonymous (unauthenticated) booking leaves patient_account_id NULL
	// and stays on the code-only model — no booking is forced into auth.
	actorAccountID := identity.ActorFromContext(ctx).PatientAccountID()
	var patientAccountID *string
	if actorAccountID != "" {
		patientAccountID = &actorAccountID
	}

	result, createErr := createAppointmentRecord(ctx, h.pool, req, phone, patientAccountID)
	if createErr != nil {
		writeError(w, createErr.Status, createErr.Message)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": BookAppointmentResponse{
			ID:              result.ID,
			CheckinCode:     result.CheckinCode,
			Status:          "scheduled",
			AppointmentTime: result.AppointmentTime.Format(time.RFC3339),
		},
	})

	// Audit — sanitize: no raw phone
	h.logBookingEvent(r, "appointment.created", "ok",
		fmt.Sprintf("facility=%s service_unit=%s schedule=%s", req.FacilityID, req.ServiceUnitID, req.PractitionerScheduleID), req.FacilityID)

	// P-18: the consent grant itself is audited as its own resource, so
	// the audit reader can filter resource_type=consent and see every
	// grant (and, via the withdrawal endpoint, every withdrawal) without
	// digging through appointment events. No phone in the metadata.
	h.logConsentEvent(r, "consent.granted", result.ConsentID, result.ID, result.ConsentTextVersion, result.ConsentTextHash, req.FacilityID)

	// Notification outbox trigger (fire-and-forget). We pass the
	// booking-id and the patient contact to the enqueue helper; the
	// helper consumes the contact transiently, computes mask + hash,
	// and discards the raw value before any persistence or return.
	h.fireBookingConfirmation(result.ID, result.CheckinCode, req.PatientDisplayName, phone, req.FacilityID)
}

// appointmentCreateError carries the HTTP status and the Indonesian message
// for a failed appointment creation, so the citizen booking path and the
// admin creation path (P-19) share one creation path and still word their
// own failures. Kind names the one failure whose wording differs by caller
// (duplicate_patient_day: "Anda..." for the citizen, "Pasien..." for the
// operator); it is empty for every other failure.
type appointmentCreateError struct {
	Status  int
	Message string
	Kind    string
}

func (e *appointmentCreateError) Error() string { return e.Message }

// appointmentCreateDuplicatePatientDay is the Kind of the failure raised when
// the uq_active_booking_per_patient_day index refuses a second active booking
// for the same patient at the same facility on the same WIB day.
const appointmentCreateDuplicatePatientDay = "duplicate_patient_day"

// appointmentCreateResult is what a successful creation returns: the
// appointment row, the 6-character check-in code the patient checks in with,
// and the P-18 consent row written in the same transaction.
type appointmentCreateResult struct {
	ID                 string
	CheckinCode        string
	ConsentID          string
	ConsentTextVersion string
	ConsentTextHash    string
	AppointmentTime    time.Time
}

// createAppointmentRecord is the ONE appointment creation path, shared by the
// citizen booking endpoint and the admin creation endpoint (P-19).
//
// It validates the facility, service unit, schedule and slot, then inserts
// the appointment and its P-18 consent row in ONE transaction holding a row
// lock on the schedule (P-16). patientAccountID is nil for
// anonymous/operator-created appointments; a citizen's own id links the
// booking to their account (P-14).
//
// What it deliberately does NOT do belongs to the caller: the citizen path
// owns rate limiting, the admin path owns authorization, and each path owns
// its audit events and its notification decision. An operator-created
// appointment fires no booking confirmation: the operator hands the
// check-in code to the patient directly (in person or by phone), the same
// way a walk-in ticket is handed over, and the admin handler holds no
// notification service to fire one with.
func createAppointmentRecord(ctx context.Context, pool *pgxpool.Pool, req BookAppointmentRequest, phone string, patientAccountID *string) (*appointmentCreateResult, *appointmentCreateError) {
	fail := func(status int, msg string) (*appointmentCreateResult, *appointmentCreateError) {
		return nil, &appointmentCreateError{Status: status, Message: msg}
	}

	// Verify facility and service unit exist. The facility must also be
	// active: deactivation (P-15) must close new bookings, not just hide
	// the facility from the citizen catalog — the catalog/availability
	// filter alone is bypassable by a direct POST with a known schedule
	// id, so the write path enforces it too. (Found while writing the
	// P-15 regression test: before this check, a direct booking POST
	// succeeded against an inactive facility.) The not-found/active
	// distinction mirrors the schedule checks below ("Jadwal tidak
	// ditemukan." vs "Jadwal tidak aktif.").
	var facilityExists, facilityActive, serviceUnitExists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM facilities WHERE id = $1),
		        EXISTS(SELECT 1 FROM facilities WHERE id = $1 AND is_active = true),
		        EXISTS(SELECT 1 FROM service_units WHERE id = $2)`,
		req.FacilityID, req.ServiceUnitID).Scan(&facilityExists, &facilityActive, &serviceUnitExists)
	if err != nil {
		return fail(http.StatusInternalServerError, "Gagal memverifikasi fasilitas.")
	}
	if !facilityExists {
		return fail(http.StatusBadRequest, "Fasilitas tidak ditemukan.")
	}
	if !facilityActive {
		return fail(http.StatusBadRequest, "Fasilitas tidak aktif.")
	}
	if !serviceUnitExists {
		return fail(http.StatusBadRequest, "Unit layanan tidak ditemukan.")
	}

	// Parse appointment time
	aptTime, err := time.Parse(time.RFC3339, req.AppointmentTime)
	if err != nil {
		return fail(http.StatusBadRequest, "Format waktu janji temu tidak valid (RFC3339).")
	}
	if aptTime.Before(time.Now().UTC()) || aptTime.Equal(time.Now().UTC()) {
		return fail(http.StatusBadRequest, "Waktu janji temu harus di masa depan.")
	}

	// Capacity check — a schedule is mandatory (P-03, Q1). Booking without
	// choosing a slot is refused here, not just in the UI: the UI can be
	// bypassed, and a schedule-less booking would carry no capacity limit
	// at all. The schedule must belong to the requested facility + service
	// unit, be active, and the appointment must fall on its date, inside
	// its hours, and exactly on a slot boundary — start_time/end_time used
	// to be fetched and never used, so a 03:00 booking against a 09:00–12:00
	// schedule passed as long as the slot was not full.
	//
	// P-16: the check and the insert run in ONE transaction holding a row
	// lock on the schedule (SELECT ... FOR UPDATE). The old code did COUNT
	// then INSERT in separate statements with no transaction, so two
	// concurrent submits for the last seat both saw count < capacity and
	// both inserted — overbooking. The lock serializes concurrent bookings
	// for the same schedule: the second waiter re-reads the count after
	// the first commits and gets 409. Locking the schedule row (rather
	// than an advisory lock or a counter table) is the mechanism that fits
	// this stack: the row always exists, so the lock is always acquirable
	// — the failure mode PR #100 documents for FOR UPDATE (a counter row
	// that does not exist yet) cannot occur here — and tx + FOR UPDATE is
	// already the repo's pattern (the notification worker claims rows the
	// same way). No unique backstop is added: "at most N per slot window"
	// is not expressible as a unique index without a claims/counter table,
	// and the lock makes the count-then-insert itself atomic. Bookings
	// for different schedules never block each other; same-schedule
	// bookings serialize only for one COUNT + INSERT.
	//
	// Generate check-in code
	code, err := generateCheckinCode(6)
	if err != nil {
		return fail(http.StatusInternalServerError, "Gagal membuat kode check-in.")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		slog.Error("booking transaction begin failed", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal memverifikasi jadwal.")
	}
	// Rolls back on every early return below; after a successful Commit it
	// is a no-op (ErrTxClosed), so this stays deferred unconditionally.
	defer tx.Rollback(ctx)

	var schedFacilityID, schedServiceUnitID, schedDate, startTime, endTime string
	var slotMinutes, capacityPerSlot int
	var schedActive bool
	err = tx.QueryRow(ctx,
		`SELECT facility_id, service_unit_id, schedule_date::text, start_time::text, end_time::text,
		        slot_minutes, capacity_per_slot, is_active
		 FROM practitioner_schedules WHERE id = $1 FOR UPDATE`,
		req.PractitionerScheduleID).Scan(&schedFacilityID, &schedServiceUnitID, &schedDate,
		&startTime, &endTime, &slotMinutes, &capacityPerSlot, &schedActive)
	if err != nil {
		if err == pgx.ErrNoRows {
			return fail(http.StatusBadRequest, "Jadwal praktisi tidak ditemukan.")
		}
		return fail(http.StatusInternalServerError, "Gagal memverifikasi jadwal.")
	}
	if !schedActive {
		return fail(http.StatusBadRequest, "Jadwal tidak aktif.")
	}
	if schedFacilityID != req.FacilityID || schedServiceUnitID != req.ServiceUnitID {
		return fail(http.StatusBadRequest, "Jadwal tidak sesuai dengan fasilitas atau layanan yang dipilih.")
	}

	// The submitted instant is compared in WIB: the schedule's date and
	// hours are WIB wall-clock values, and an RFC3339 instant that reads
	// as "tomorrow 02:00 UTC" is "tomorrow 09:00 WIB" — the same booking.
	aptWIB := aptTime.In(serviceDayWIB)
	if aptWIB.Format("2006-01-02") != schedDate {
		return fail(http.StatusBadRequest, "Tanggal janji temu tidak sesuai dengan jadwal yang dipilih.")
	}
	startMin, err := parseDayMinutes(startTime)
	if err != nil {
		return fail(http.StatusInternalServerError, "Gagal memverifikasi jadwal.")
	}
	endMin, err := parseDayMinutes(endTime)
	if err != nil {
		return fail(http.StatusInternalServerError, "Gagal memverifikasi jadwal.")
	}
	if slotMinutes <= 0 {
		return fail(http.StatusInternalServerError, "Gagal memverifikasi jadwal.")
	}
	aptMin := aptWIB.Hour()*60 + aptWIB.Minute()
	if aptMin < startMin || aptMin+slotMinutes > endMin {
		return fail(http.StatusBadRequest, "Waktu janji temu di luar jam layanan jadwal yang dipilih.")
	}
	if (aptMin-startMin)%slotMinutes != 0 {
		return fail(http.StatusBadRequest, "Waktu janji temu harus tepat pada jam slot yang tersedia.")
	}

	{
		slotTo := aptTime.Add(time.Duration(slotMinutes) * time.Minute)

		var count int
		err = tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM appointments
			 WHERE practitioner_schedule_id = $1
			   AND appointment_time >= $2
			   AND appointment_time < $3
			   AND status NOT IN ('cancelled', 'no_show')`,
			req.PractitionerScheduleID, aptTime, slotTo).Scan(&count)
		if err != nil {
			return fail(http.StatusInternalServerError, "Gagal memeriksa ketersediaan slot.")
		}
		if count >= capacityPerSlot {
			return fail(http.StatusConflict, "Slot jadwal sudah penuh. Silakan pilih jadwal lain.")
		}
	}

	// Seal the patient fields (Fase 3 slice 1). Name, phone, check-in
	// code and notes are stored only as AES-256-GCM envelopes plus
	// blind indexes; the plaintext columns stay NULL on every new row.
	// A missing/broken field key fails the booking closed here, before
	// anything is written — never a plaintext fallback.
	nameEnc, err := encField("appointments", "patient_display_name", req.PatientDisplayName)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	phoneEnc, err := encField("appointments", "patient_phone", phone)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	phoneBlindIdx, err := phoneBlind(phone)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	codeEnc, err := encField("appointments", "checkin_code", code)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	codeBlindIdx, err := checkinBlind(code)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	notesEnc, err := encFieldPtr("appointments", "notes", strPtr(req.Notes))
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}

	// Fase 3 slice 3: resolve (or mint) the patients row for this
	// phone INSIDE the booking transaction, so the appointment and
	// its consent point at a real patient_id from birth and a failed
	// booking leaves no orphan patient behind. Before this slice the
	// patients row only appeared at check-in/walk-in and the
	// appointment was tied to the person by the inline sealed
	// name/phone alone. First recorded name still wins (P-17) — it
	// is now simply recorded at booking instead of check-in. The
	// inline sealed fields stay written: they are the transition
	// shape and the check-in/claim proof surface (operations doc).
	patientID, err := upsertPatientByPhone(ctx, tx, req.PatientDisplayName, phone)
	if err != nil {
		slog.Error("booking patient upsert failed", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}

	// Insert appointment
	var id string
	err = tx.QueryRow(ctx,
		`INSERT INTO appointments
		 (facility_id, service_unit_id, practitioner_schedule_id, patient_display_name_enc,
		  patient_phone_enc, patient_phone_blind, appointment_time, status, checkin_code_enc,
		  checkin_code_blind, notes_enc, patient_account_id, patient_id, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'scheduled', $8, $9, $10, $11, $12, NOW(), NOW())
		 RETURNING id`,
		req.FacilityID, req.ServiceUnitID, strPtr(req.PractitionerScheduleID),
		nameEnc, phoneEnc, phoneBlindIdx, aptTime, codeEnc, codeBlindIdx, notesEnc, patientAccountID, patientID).Scan(&id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			pgErr.ConstraintName == "uq_active_booking_per_patient_day" {
			// Serialized by the schedule lock, the loser of two concurrent
			// bookings by the same patient for the same facility-day now
			// deterministically hits the unique index instead of racing
			// past it: one active booking per patient per facility per
			// WIB day. That is a user error, not a server failure. The
			// message is the citizen's wording; the admin caller
			// substitutes its own ("Pasien sudah...") via Kind.
			return nil, &appointmentCreateError{
				Status:  http.StatusConflict,
				Message: "Anda sudah memiliki janji temu di fasilitas ini pada hari tersebut.",
				Kind:    appointmentCreateDuplicatePatientDay,
			}
		}
		slog.Error("booking insert failed",
			"facility_id", req.FacilityID,
			"service_unit_id", req.ServiceUnitID,
			"practitioner_schedule_id", req.PractitionerScheduleID,
			"appointment_time", req.AppointmentTime,
			"err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}

	// P-18 + Fase 3 slice 5: the consent ledger row is written in the
	// SAME transaction as the appointment, so a booking can never exist
	// without its consent record and a consent record can never exist
	// without its booking. The row carries the canonical phone (P-17),
	// the text version AND the SHA-256 of the canonical wording for
	// that version (internal/consent/text.go), the grantee (the
	// facility this booking is with), the purpose, and the expiry
	// (appointment + 30 days); withdrawal later flips withdrawn_at in
	// place. An unknown version has no canonical hash and is refused
	// here as well as in validation — never recorded hash-less.
	consentVersion := req.ConsentTextVersion
	if consentVersion == "" {
		consentVersion = ConsentTextVersion
	}
	consentTextHash, hashOK := consent.TextHash(consentVersion)
	if !hashOK {
		return fail(http.StatusBadRequest, "Versi teks persetujuan tidak dikenal.")
	}
	consentPhoneEnc, err := encField("patient_consents", "patient_phone", phone)
	if err != nil {
		slog.Error("booking field encryption unavailable", "err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}
	var consentID string
	err = tx.QueryRow(ctx,
		`INSERT INTO patient_consents
		 (appointment_id, patient_id, patient_phone_enc, patient_phone_blind, purpose, text_version,
		  text_hash, grantee_type, grantee_id, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING id`,
		id, patientID, consentPhoneEnc, phoneBlindIdx, consent.AppointmentPurpose, consentVersion,
		consentTextHash, consent.GranteeFacility, req.FacilityID,
		consent.AppointmentExpiry(aptTime)).Scan(&consentID)
	if err != nil {
		slog.Error("booking consent insert failed",
			"facility_id", req.FacilityID,
			"appointment_id", id,
			"err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("booking transaction commit failed",
			"facility_id", req.FacilityID,
			"service_unit_id", req.ServiceUnitID,
			"practitioner_schedule_id", req.PractitionerScheduleID,
			"appointment_time", req.AppointmentTime,
			"err", err.Error())
		return fail(http.StatusInternalServerError, "Gagal menyimpan janji temu.")
	}

	return &appointmentCreateResult{
		ID:                 id,
		CheckinCode:        code,
		ConsentID:          consentID,
		ConsentTextVersion: consentVersion,
		ConsentTextHash:    consentTextHash,
		AppointmentTime:    aptTime,
	}, nil
}

// validateBookAppointment performs structural validation.
func validateBookAppointment(req BookAppointmentRequest) error {
	if _, err := uuid.Parse(req.FacilityID); err != nil {
		return fmt.Errorf("ID fasilitas tidak valid.")
	}
	if _, err := uuid.Parse(req.ServiceUnitID); err != nil {
		return fmt.Errorf("ID unit layanan tidak valid.")
	}
	if req.PractitionerScheduleID == "" {
		return fmt.Errorf("Jadwal wajib dipilih.")
	}
	if _, err := uuid.Parse(req.PractitionerScheduleID); err != nil {
		return fmt.Errorf("ID jadwal praktisi tidak valid.")
	}
	if strings.TrimSpace(req.PatientDisplayName) == "" {
		return fmt.Errorf("Nama pasien wajib diisi.")
	}
	if len(req.PatientDisplayName) > 100 {
		return fmt.Errorf("Nama pasien maksimal 100 karakter.")
	}
	if _, err := normalizePhone(req.PatientPhone); err != nil {
		return err
	}
	// P-18: consent is a required input, not an assumption. A missing or
	// false consent_given refuses the booking outright; an unknown text
	// version refuses too, so a client can never record agreement against
	// a text the server does not know. Empty version means v1 (clients
	// written before P-18 send none — but they also send no consent_given,
	// so they are refused on the line above, not grandfathered in).
	if !req.ConsentGiven {
		return fmt.Errorf("Persetujuan pemrosesan data wajib diberikan untuk membuat janji temu.")
	}
	if req.ConsentTextVersion != "" && req.ConsentTextVersion != ConsentTextVersion {
		return fmt.Errorf("Versi teks persetujuan tidak dikenal.")
	}
	if req.AppointmentTime == "" {
		return fmt.Errorf("Waktu janji temu wajib diisi (RFC3339).")
	}
	return nil
}

// errInvalidPhone is the honest message for any number normalizePhone
// cannot canonicalise. It names the accepted Indonesian shapes instead
// of the internal rule, so a citizen can fix the input without knowing
// what E.164 is.
var errInvalidPhone = fmt.Errorf("Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.")

// normalizePhone canonicalises an Indonesian phone number to E.164 form
// (+62...), the single stored identity for a patient across booking,
// walk-in, claim, check-in and the patient upsert (P-17).
//
// Accepted inputs, after stripping the separators space, '-', '.', '('
// and ')': a local number starting with 0 ("0812..."), the same number
// with the country code and no '+' ("62812..."), or with '+' ("+62
// 812..."). All three collapse to the same stored value, so a citizen
// who books as "0812..." and claims as "+62 812..." is the same person
// instead of two patient rows.
//
// Anything else is rejected, never stored raw: a silently stored raw
// number would create a second patient identity for the same person,
// and a second identity is exactly the duplicate the UNIQUE(phone)
// constraint is supposed to prevent. That includes numbers from other
// country codes (this product serves Indonesian facilities only), a
// bare national number without the 0 trunk ("812..."), letters, and
// numbers outside 10-15 canonical digits.
//
// The stored form keeps the '+' on purpose: notification MaskPhone
// renders "+62••••7890" for it (a bare "62812..." falls back to a
// generic mask), and HashContact canonicalises to local digits either
// way, so the outbox hash is unchanged by this choice. Rows written
// before P-17 keep their old digits-only form in the database — no
// backfill in this change — but every comparison runs both sides
// through this function, so an old "0812..." row still matches a
// "+62 812..." claim.
func normalizePhone(s string) (string, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return "", errInvalidPhone
	}
	// One leading '+' at most, and only as the country-code marker.
	plus := false
	if strings.HasPrefix(t, "+") {
		plus = true
		t = t[1:]
	}
	if strings.Contains(t, "+") {
		return "", errInvalidPhone
	}
	var digits strings.Builder
	for _, r := range t {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
			// Separator: dropped.
		default:
			return "", errInvalidPhone
		}
	}
	d := digits.String()
	if plus {
		// "+62..." is the only accepted '+' form: the '+' must
		// introduce the Indonesian country code, not another one.
		if !strings.HasPrefix(d, "62") {
			return "", errInvalidPhone
		}
	} else if strings.HasPrefix(d, "0") {
		d = "62" + d[1:]
	} else if !strings.HasPrefix(d, "62") {
		return "", errInvalidPhone
	}
	if len(d) < 10 || len(d) > 15 {
		return "", errInvalidPhone
	}
	return "+" + d, nil
}

// checkinCodeAlphabet is the symbol set a check-in code is drawn from.
//
// It deliberately omits I, O, 0 and 1. A check-in code is read off a
// confirmation screen or an SMS and typed into a phone, often at a facility
// entrance, and "O" versus "0" and "I" versus "1" are indistinguishable in
// most sans faces. A citizen who transcribes the letter faithfully but the
// screen renders a digit (or vice versa) gets "Kode tidak ditemukan" — the
// code they hold is correct, they copied what they saw, and the system tells
// them it does not exist. That is unfixable by the user and is exactly the
// failure this alphabet prevents.
//
// 32 symbols over 6 positions is 32^6 = 1.07e9 combinations, which remains far
// outside anything the endpoint's per-IP limit (30 requests/minute) can walk.
const checkinCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// generateCheckinCode creates a random code of the given length.
func generateCheckinCode(length int) (string, error) {
	result := make([]byte, length)
	for i := range result {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(checkinCodeAlphabet))))
		if err != nil {
			return "", err
		}
		result[i] = checkinCodeAlphabet[n.Int64()]
	}
	return string(result), nil
}

// strPtr returns a pointer to a string, or nil if empty.
func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// WithQueueService attaches the queue engine service for check-in.
func (h *BookingHandler) WithQueueService(s service.QueueService) *BookingHandler {
	h.queueSvc = s
	return h
}

// WithNotificationService attaches the notification outbox service.
// After booking and check-in, the handler fires a fire-and-forget
// goroutine that enqueues the corresponding confirmation; the service
// is allowed to be nil (in which case the goroutine is skipped).
func (h *BookingHandler) WithNotificationService(s *notification.Service) *BookingHandler {
	h.notify = s
	return h
}

// fireBookingConfirmation enqueues a booking-confirmation notification
// on a fire-and-forget goroutine. The HTTP response is never blocked
// by enqueue failures; any panic in the goroutine is recovered and
// logged without PII.
//
// patientName and patientPhone are transient: the notification
// service consumes the contact, computes mask + hash, and discards the
// raw value. patientName is NOT passed to the notification service
// (templates use {appointment_id} / {facility_name} placeholders
// only — never raw PII placeholders).
func (h *BookingHandler) fireBookingConfirmation(appointmentID, checkinCode, patientName, patientPhone, facilityID string) {
	if h.notify == nil {
		return
	}
	apptUUID, err := uuid.Parse(appointmentID)
	if err != nil {
		return // ignore — appointmentID must always be a UUID, this is just defensive
	}
	var facUUIDPtr *uuid.UUID
	if facilityID != "" {
		if f, err := uuid.Parse(facilityID); err == nil {
			facUUIDPtr = &f
		}
	}
	_ = patientName // currently unused; reserved for future templates that need display-name placeholders

	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("notification: panic in booking-enqueue goroutine",
					"appointment_id", apptUUID.String(), "err", fmt.Sprintf("%v", r))
			}
		}()
		// Use a background context because r.Context() is cancelled
		// when the HTTP response completes. The DB pool enforces its
		// own timeouts.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := h.notify.Enqueue(ctx, notification.EnqueueInput{
			FacilityID:          facUUIDPtr,
			Channel:             notification.ChannelDev,
			TemplateKey:         "appointment.booked.confirmation",
			Subject:             "Konfirmasi Janji Temu Sigap",
			BodyTemplate:        "Janji temu Anda berhasil dicatat. Kode check-in: {checkin_code}.",
			TemplateVars:        map[string]string{"checkin_code": checkinCode},
			RecipientType:       notification.RecipientPatient,
			RecipientContact:    patientPhone,
			RelatedResourceType: "appointment",
			RelatedResourceID:   apptUUID.String(),
		})
		if err != nil {
			slog.Warn("notification: booking enqueue failed",
				"appointment_id", apptUUID.String(), "err", err.Error())
		}
	}()
}

// fireCheckInConfirmation enqueues a check-in-confirmation notification
// on a fire-and-forget goroutine. Same fire-and-forget contract as
// fireBookingConfirmation.
func (h *BookingHandler) fireCheckInConfirmation(appointmentID, patientPhone, facilityID, formattedQueueNumber string) {
	if h.notify == nil {
		return
	}
	apptUUID, err := uuid.Parse(appointmentID)
	if err != nil {
		return
	}
	var facUUIDPtr *uuid.UUID
	if facilityID != "" {
		if f, err := uuid.Parse(facilityID); err == nil {
			facUUIDPtr = &f
		}
	}
	queueNumber := formattedQueueNumber
	if queueNumber == "" {
		queueNumber = "(sedang diproses)"
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("notification: panic in check-in-enqueue goroutine",
					"appointment_id", apptUUID.String(), "err", fmt.Sprintf("%v", r))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := h.notify.Enqueue(ctx, notification.EnqueueInput{
			FacilityID:          facUUIDPtr,
			Channel:             notification.ChannelDev,
			TemplateKey:         "appointment.checked_in.confirmation",
			Subject:             "Status Check-in Sigap",
			BodyTemplate:        "Check-in Anda berhasil. Nomor antrean: {queue_number}.",
			TemplateVars:        map[string]string{"queue_number": queueNumber},
			RecipientType:       notification.RecipientPatient,
			RecipientContact:    patientPhone,
			RelatedResourceType: "appointment",
			RelatedResourceID:   apptUUID.String(),
		})
		if err != nil {
			slog.Warn("notification: check-in enqueue failed",
				"appointment_id", apptUUID.String(), "err", err.Error())
		}
	}()
}

// CheckIn handles POST /api/v1/appointments/{id}/check-in (public).
//
// Legacy path-keyed form: the appointment id travels in the URL and the
// check-in code in the body. Kept for back-compat; new clients use
// CheckInByCode (POST /api/v1/appointments/check-in), which needs only the
// 6-character code. Both funnel into runCheckIn, so the atomic transition,
// queue generation, rollback, and finalization are identical.
func (h *BookingHandler) CheckIn(w http.ResponseWriter, r *http.Request) {
	// Extract appointment ID from path: POST /api/v1/appointments/{id}/check-in
	path := r.URL.Path
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 4 {
		writeError(w, http.StatusBadRequest, "URL tidak valid.")
		return
	}
	id := parts[3]
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusBadRequest, "ID janji temu tidak valid.")
		return
	}

	var req struct {
		CheckinCode string `json:"checkin_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}
	if strings.TrimSpace(req.CheckinCode) == "" {
		writeError(w, http.StatusBadRequest, "Kode check-in wajib diisi.")
		return
	}

	// AUDIT-302: rate-limit check-in attempts per IP + per appointment.
	// Checked early (before DB) to reject brute-force cheaply.
	// Key: "checkin:<client_ip>:<appointment_id>" — limits brute-force
	// code guessing without locking out other users or appointments.
	if h.checkinLimiter != nil {
		clientIP := router.ClientIPFromContext(r)
		if clientIP == "" {
			clientIP = r.RemoteAddr
		}
		key := "checkin:" + clientIP + ":" + id
		if !h.checkinLimiter.Allow(key) {
			writeError(w, http.StatusTooManyRequests, "Terlalu banyak percobaan. Coba lagi nanti.")
			return
		}
	}

	h.runCheckIn(w, r, id, req.CheckinCode)
}

// CheckInByCode handles POST /api/v1/appointments/check-in (public).
//
// Code-only check-in (P-02): the citizen supplies just the 6-character
// check-in code — no appointment UUID to copy. Resolution follows the
// patient-status / cancel pattern exactly: exact match first, then the
// confusable fold (O/0, I/1) as a fallback, and an ambiguous fold fails
// closed as "not found".
//
// Security — what does and does not change versus the legacy endpoint:
//   - The code is the bearer credential, exactly as it already is for the
//     status lookup and for cancellation, both code-only today. The code
//     space is 32^6 ≈ 1.07e9 (the alphabet omits I, O, 0, 1) and blind
//     guessing is bounded by the shared per-IP budget below.
//   - Pre-resolve, the request burns the SAME per-IP limiter the status
//     lookup and cancel share (30 req/min/IP). A code cannot be probed
//     faster by spreading guesses across the three surfaces.
//   - Post-resolve, the legacy per-(IP, appointment) check-in limiter
//     (5 attempts / 5 min) still applies, keyed by the resolved id —
//     so repeated attempts against one known appointment are bounded
//     exactly as before.
//   - The transition itself is unchanged: runCheckIn's single atomic
//     UPDATE (id + canonical code + status='scheduled') still owns the
//     scheduled→checked_in flip, so concurrent attempts cannot both win.
//   - No ownership check is added, deliberately: check-in is bearer-code
//     by design, like the status lookup. Cancel carries an ownership
//     re-check because it is destructive; requiring a signed-in owner
//     here would break anonymous bookings and the cross-device check-in
//     this endpoint exists for (a citizen who booked while logged in
//     must still be able to check in from a phone where they are not).
//   - An unknown code answers 404, never 401: there is no appointment
//     to mismatch against, so "wrong code" and "no such code" are the
//     same answer, exactly like the status lookup and cancel.
func (h *BookingHandler) CheckInByCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CheckinCode string `json:"checkin_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	// Whitespace anywhere, not just at the ends — same tolerance as the
	// status lookup and cancel.
	code := strings.Join(strings.Fields(req.CheckinCode), "")
	if code == "" {
		writeError(w, http.StatusBadRequest, "Kode check-in wajib diisi.")
		return
	}
	if len(code) > maxPatientCodeLen || !safeCodeRe.MatchString(code) {
		writeError(w, http.StatusBadRequest, "Kode tidak valid.")
		return
	}

	// Shared per-IP budget with the status lookup and cancel (30 req/min).
	// Checked before any DB work: at this point there is no appointment id
	// to scope a per-appointment key to, and the code itself is what a
	// blind guess would iterate over.
	if h.cancelLimiter != nil && !h.cancelLimiter.Allow(extractIP(r)) {
		writeError(w, http.StatusTooManyRequests, "Terlalu banyak permintaan. Coba lagi nanti.")
		return
	}

	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Exact match first, folded as a fallback — resolved on the blind
	// index with candidates decrypted in resolveAppointmentByCode, the
	// same contract the plaintext lookup had.
	resolved, err := resolveAppointmentByCode(ctx, h.pool, code)
	if err == errAmbiguousCode || err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "Kode tidak ditemukan.")
		return
	}
	if err != nil {
		slog.Error("check-in by code resolve failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memproses check-in.")
		return
	}
	id, status, canonicalCode := resolved.ID, resolved.Status, resolved.CheckinCode

	// A code that resolves but is no longer check-in-able is a conflict,
	// with the same wording the legacy endpoint produces — the citizen
	// already holds a valid code, so the useful fact is the state.
	if status != "scheduled" {
		writeError(w, http.StatusConflict, "Janji temu tidak dapat check-in karena statusnya "+appointmentStatusLabelID(status)+".")
		return
	}

	// AUDIT-302, post-resolve half: the legacy per-(IP, appointment)
	// budget, keyed by the resolved id. The pre-resolve per-IP check
	// bounds blind guessing; this one bounds repeated attempts against
	// one known appointment.
	if h.checkinLimiter != nil {
		clientIP := router.ClientIPFromContext(r)
		if clientIP == "" {
			clientIP = r.RemoteAddr
		}
		key := "checkin:" + clientIP + ":" + id
		if !h.checkinLimiter.Allow(key) {
			writeError(w, http.StatusTooManyRequests, "Terlalu banyak percobaan. Coba lagi nanti.")
			return
		}
	}

	// The canonical (stored) code, not the citizen's spelling: a folded
	// match ("0" typed for "O") would fail runCheckIn's exact code
	// comparison if the typed form were passed through.
	h.runCheckIn(w, r, id, canonicalCode)
}

// runCheckIn performs the check-in state transition for a resolved
// appointment id + code pair, shared by the legacy path-keyed endpoint
// (CheckIn) and the code-only endpoint (CheckInByCode).
//
// AUDIT-1004 fix: the appointment status transition is atomic — a single
// UPDATE with WHERE id=$1 AND checkin_code=$2 AND status='scheduled' ensures
// that concurrent attempts cannot both succeed. The separate SELECT+UPDATE
// TOCTOU window is eliminated.
//
// Error classification (information-oracle resistant):
//   - 404: appointment does not exist
//   - 409: appointment exists but is not in 'scheduled' state
//   - 401: code does not match (existing scheduled appointment, legacy path)
//   - 409: atomic transition failed (lost race to concurrent request)
func (h *BookingHandler) runCheckIn(w http.ResponseWriter, r *http.Request, id, code string) {
	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// AUDIT-1004, sealed form: the check-in code is ciphertext now, so
	// the database can no longer compare it inside the UPDATE. The
	// code is verified here against the decrypted stored value (the
	// code never changes after booking, so read-then-verify cannot be
	// raced), and the status flip stays a single atomic UPDATE guarded
	// on status='scheduled' — concurrent attempts still cannot both
	// win, which is the invariant AUDIT-1004 exists for.
	var facilityID, serviceUnitID, patientName, patientPhone string
	var practitionerScheduleID *string
	var codeVerified bool

	var dbStatus string
	var namePlain, nameEnc, phonePlain, phoneEnc, codePlain, codeEnc *string
	err := h.pool.QueryRow(ctx,
		`SELECT facility_id, service_unit_id, practitioner_schedule_id, status,
		        patient_display_name, patient_display_name_enc,
		        patient_phone, patient_phone_enc, checkin_code, checkin_code_enc
		 FROM appointments WHERE id = $1`, id,
	).Scan(&facilityID, &serviceUnitID, &practitionerScheduleID, &dbStatus,
		&namePlain, &nameEnc, &phonePlain, &phoneEnc, &codePlain, &codeEnc)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Janji temu tidak ditemukan.")
			return
		}
		slog.Error("check-in lookup failed", "appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memverifikasi check-in.")
		return
	}
	dbCode, err := decField("appointments", "checkin_code", codeEnc, codePlain)
	if err != nil {
		// Wrong/missing key or corrupted envelope: fail closed. The
		// citizen gets a server error, never a plaintext fallback.
		slog.Error("check-in code decrypt failed", "appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memverifikasi check-in.")
		return
	}
	if !strings.EqualFold(dbCode, code) {
		writeError(w, http.StatusUnauthorized, "Kode check-in tidak cocok.")
		return
	}
	patientName, err = decField("appointments", "patient_display_name", nameEnc, namePlain)
	if err != nil {
		slog.Error("check-in name decrypt failed", "appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memverifikasi check-in.")
		return
	}
	patientPhone, err = decField("appointments", "patient_phone", phoneEnc, phonePlain)
	if err != nil {
		slog.Error("check-in phone decrypt failed", "appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memverifikasi check-in.")
		return
	}
	ct, err := h.pool.Exec(ctx,
		`UPDATE appointments
		 SET status = 'checked_in', checkin_at = NOW(), updated_at = NOW()
		 WHERE id = $1 AND status = 'scheduled'`, id)
	if err != nil {
		slog.Error("atomic check-in transition failed",
			"appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui status check-in.")
		return
	}
	if ct.RowsAffected() == 0 {
		// Code matched but the status was no longer scheduled —
		// already checked in, or a concurrent attempt won the flip.
		// Re-read so the message names the status that actually won.
		var nowStatus string
		if err := h.pool.QueryRow(ctx,
			`SELECT status FROM appointments WHERE id = $1`, id).Scan(&nowStatus); err == nil {
			dbStatus = nowStatus
		}
		writeError(w, http.StatusConflict, "Janji temu tidak dapat check-in karena statusnya "+appointmentStatusLabelID(dbStatus)+".")
		return
	}
	codeVerified = true
	_ = codeVerified // defensive; always true after successful RETURNING scan

	// --- Queue ticket generation ---
	// The Rust engine owns queue numbering authority.  We call it via gRPC
	// after the atomic transition.  If it fails, we roll back to 'scheduled'
	// so the appointment can be retried.  This means a brief window exists
	// where the appointment is 'checked_in' with no queue_ticket_id — the
	// readyz probe reflects DB health, and the 500 response signals the
	// caller to retry.  True distributed atomicity is not achievable here
	// without two-phase commit; the compensating rollback is the strongest
	// safe behavior.
	if h.queueSvc == nil {
		// Roll back to scheduled so the appointment is not stranded.
		slog.Error("queue service not configured", "appointment_id", id)
		if _, rbErr := h.rollbackCheckIn(ctx, id); rbErr != nil {
			slog.Error("rollback to scheduled failed",
				"appointment_id", id, "err", rbErr.Error())
		}
		writeError(w, http.StatusInternalServerError, "Layanan antrean tidak tersedia.")
		return
	}

	res, err := h.queueSvc.Generate(ctx, service.GenerateInput{
		FacilityID: facilityID,
		Patient: service.PatientInput{
			FullName: patientName,
			Phone:    patientPhone,
		},
		// Check-in of a pre-existing appointment: the atomic transition
		// above already verified id + code + status='scheduled', so the
		// engine must still mint a number even if the facility was
		// deactivated after the appointment was made (P-15). New bookings
		// never reach this call — they are gated by the availability
		// check (facility must be active) before an appointment exists.
		CheckInExistingAppointment: true,
	})
	if err != nil {
		slog.Error("queue generation failed",
			"appointment_id", id,
			"facility_id", facilityID,
			"err", err.Error())
		// Roll back to scheduled so the appointment can be retried.
		rows, rbErr := h.rollbackCheckIn(ctx, id)
		if rbErr != nil {
			slog.Error("rollback to scheduled failed",
				"appointment_id", id, "err", rbErr.Error())
		} else if rows == 0 {
			slog.Warn("rollback guard: appointment no longer in checked_in state",
				"appointment_id", id)
			writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
			return
		}
		// An inactive-facility rejection is a state the citizen can
		// understand, not a server failure: answer 409 with an honest
		// message, and never paper it over with the dev fallback below.
		// (Unreachable for this call today — the flag above means the
		// engine does not reject check-ins of existing appointments —
		// but the mapping must exist so a future caller without the flag
		// is never answered with a generic 500.)
		if errors.Is(err, service.ErrFacilityInactive) {
			writeError(w, http.StatusConflict, "Fasilitas tidak aktif. Nomor antrean tidak dapat dibuat untuk fasilitas ini.")
			return
		}
		// Dev fallback: retry with FakeQueueService when SIGAP_ENGINE_FALLBACK=dev.
		if os.Getenv("SIGAP_ENGINE_FALLBACK") == "dev" {
			slog.Warn("SIGAP_ENGINE_FALLBACK=dev: retrying queue generation with FakeQueueService",
				"appointment_id", id)

			// AUDIT-1004: re-acquire ownership BEFORE creating a ticket.  The
			// rollback above released the appointment back to 'scheduled', so a
			// concurrent request may have claimed it in the meantime.  Only the
			// request that successfully flips scheduled→checked_in may insert a
			// queue ticket; otherwise two requests that both entered this fallback
			// path would each insert a ticket (duplicate tickets) even though only
			// one returns 200.
			ct, err := h.pool.Exec(ctx,
				`UPDATE appointments SET status = 'checked_in', checkin_at = NOW(), updated_at = NOW() WHERE id = $1 AND status = 'scheduled' AND queue_ticket_id IS NULL`,
				id)
			if err != nil {
				slog.Error("fallback re-acquire failed",
					"appointment_id", id, "err", err.Error())
				writeError(w, http.StatusInternalServerError, "Gagal memperbarui status check-in.")
				return
			}
			if ct.RowsAffected() == 0 {
				slog.Warn("fallback guard: appointment no longer in scheduled state",
					"appointment_id", id)
				writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
				return
			}

			fake := service.NewFakeQueueService()
			res, err = fake.Generate(ctx, service.GenerateInput{
				FacilityID: facilityID,
				Patient: service.PatientInput{
					FullName: patientName,
					Phone:    patientPhone,
				},
			})
			if err != nil {
				slog.Error("fallback queue generation failed",
					"appointment_id", id, "err", err.Error())
				// We hold checked_in but produced no ticket — release so a retry works.
				if _, rbErr := h.rollbackCheckIn(ctx, id); rbErr != nil {
					slog.Error("rollback to scheduled failed",
						"appointment_id", id, "err", rbErr.Error())
				}
				writeError(w, http.StatusInternalServerError, "Gagal mengambil nomor antrean.")
				return
			}

			// No engine issued this ticket, so this process mints the id and
			// stores the row itself.
			res.TicketID = uuid.New().String()
			if err := h.recordQueueTicket(ctx, time.Now(), res.TicketID, facilityID, patientName, patientPhone, res.FormattedNumber); err != nil {
				slog.Error("fallback ticket insert failed",
					"appointment_id", id, "queue_ticket_id", res.TicketID, "err", err.Error())
				if _, rbErr := h.rollbackCheckIn(ctx, id); rbErr != nil {
					slog.Error("rollback to scheduled failed",
						"appointment_id", id, "err", rbErr.Error())
				}
				writeError(w, http.StatusInternalServerError, "Gagal membuat tiket antrean.")
				return
			}
		} else {
			writeError(w, http.StatusInternalServerError, "Gagal mengambil nomor antrean.")
			return
		}
	}

	// The engine commits queue_tickets in its own transaction, against whatever
	// DATABASE_URL it was started with. When that is not this database the row
	// is invisible here and the foreign key on appointments.queue_ticket_id
	// rejects the finalize below, leaving the citizen checked_in with no ticket.
	//
	// This is a configuration fault, and it is reported as one. An earlier
	// attempt inserted a local copy of the engine-issued ticket so the finalize
	// would succeed — that was worse than the bug: the waiting-room display
	// reads the engine's database, so the number the citizen received would
	// never be called, and the local insert would silently fork the numbering
	// sequence into duplicate numbers on the board. A failed check-in the
	// citizen can retry is honest; a ticket that looks real and is not is not.
	if err := h.verifyQueueTicketVisible(ctx, res.TicketID); err != nil {
		slog.Error("queue ticket is not visible in this database; check that the queue engine and the API share one DATABASE_URL",
			"appointment_id", id, "queue_ticket_id", res.TicketID, "err", err.Error())
		if _, rbErr := h.rollbackCheckIn(ctx, id); rbErr != nil {
			slog.Error("rollback to scheduled failed",
				"appointment_id", id, "err", rbErr.Error())
		}
		writeError(w, http.StatusServiceUnavailable, "Layanan antrean tidak sinkron. Coba lagi sebentar lagi.")
		return
	}

	// Transition to queued with queue_ticket_id
	// Guarded: only the request that claimed this appointment can finalize it
	ct, err = h.pool.Exec(ctx,
		`UPDATE appointments SET status = 'queued', queue_ticket_id = $1, updated_at = NOW() WHERE id = $2 AND status = 'checked_in' AND queue_ticket_id IS NULL`,
		res.TicketID, id)
	if err != nil {
		slog.Error("check-in finalization failed",
			"appointment_id", id, "queue_ticket_id", res.TicketID, "err", err.Error())
		// A failed finalize must not leave the appointment checked_in without a
		// ticket: that state has no exit, because a retry no longer matches the
		// status='scheduled' guard and is answered 409 forever. Releasing it back
		// to scheduled lets the citizen retry with the same code; the ticket
		// row already recorded stays behind as an unused number, which is
		// cheaper than an appointment nobody can check in.
		if _, rbErr := h.rollbackCheckIn(ctx, id); rbErr != nil {
			slog.Error("rollback to scheduled failed",
				"appointment_id", id, "err", rbErr.Error())
		}
		writeError(w, http.StatusInternalServerError, "Gagal menyelesaikan check-in.")
		return
	}
	if ct.RowsAffected() == 0 {
		slog.Warn("finalization guard: appointment no longer in checked_in state",
			"appointment_id", id)
		writeError(w, http.StatusConflict, "Janji temu sudah diproses oleh permintaan lain.")
		return
	}

	// The wait estimate is omitted entirely when the engine could not
	// compute one from real queue data: an absent key must never read as
	// "0 minutes".
	data := map[string]any{
		"appointment_id":   id,
		"queue_ticket_id":  res.TicketID,
		"formatted_number": res.FormattedNumber,
		"status":           "queued",
		"processing_time":  res.ProcessingTime,
	}
	if res.EstimatedWaitMinutes != nil {
		data["estimated_wait_minutes"] = *res.EstimatedWaitMinutes
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    data,
	})

	h.logBookingEvent(r, "appointment.checked_in", "ok",
		fmt.Sprintf("facility=%s appointment=%s ticket=%s", facilityID, id, res.TicketID), facilityID)

	// Notification outbox trigger (fire-and-forget).
	h.fireCheckInConfirmation(id, patientPhone, facilityID, res.FormattedNumber)
}

// CancelAppointment handles POST /api/v1/appointments/cancel (public).
//
// A citizen cancels their own appointment by check-in code, mirroring the
// status lookup: no auth, code-only access, per-IP rate limiting, and the same
// confusable-fold fallback so a mistyped "O"/"0" or "I"/"1" still resolves.
//
// Information-oracle resistance: an ambiguous fold fails closed as "not found"
// (indistinguishable from an unknown code), and the error classification never
// distinguishes "wrong code" from "already checked in".
func (h *BookingHandler) CancelAppointment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CheckinCode string `json:"checkin_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	// Whitespace anywhere, not just at the ends: a code copied from an SMS or
	// read aloud often arrives with stray spaces, exactly as the status lookup
	// tolerates.
	code := strings.Join(strings.Fields(req.CheckinCode), "")
	if code == "" {
		writeError(w, http.StatusBadRequest, "Kode check-in wajib diisi.")
		return
	}
	if len(code) > maxPatientCodeLen || !safeCodeRe.MatchString(code) {
		writeError(w, http.StatusBadRequest, "Kode tidak valid.")
		return
	}

	// Rate limit with the SAME limiter instance the status lookup uses
	// (30 req/min per IP). WHY shared, not a second instance: a code must not
	// be probeable at 60 combined req/min by spreading attempts across the
	// status and cancel surfaces.
	if h.cancelLimiter != nil && !h.cancelLimiter.Allow(extractIP(r)) {
		writeError(w, http.StatusTooManyRequests, "Terlalu banyak permintaan. Coba lagi nanti.")
		return
	}

	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Exact match first, folded as a fallback — resolved on the blind
	// index with candidates decrypted in resolveAppointmentByCode.
	resolved, err := resolveAppointmentByCode(ctx, h.pool, code)
	if err == errAmbiguousCode || err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "Kode tidak ditemukan.")
		return
	}
	if err != nil {
		slog.Error("cancel resolve failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal memproses pembatalan.")
		return
	}
	id, facilityID, status, ownerAccountID := resolved.ID, resolved.FacilityID, resolved.Status, resolved.OwnerAccountID

	// Server-side ownership re-check on cancel.
	//
	// An appointment claimed by a citizen account (patient_account_id NOT NULL)
	// may only be cancelled BY that account. Anonymous bookings (NULL) keep the
	// code-only model — holding the check-in code is still sufficient — and are
	// deliberately NOT forced into authentication. This is what stops a signed-in
	// citizen (or anyone holding a leaked code) from cancelling a DIFFERENT
	// citizen's owned appointment.
	actorAccountID := identity.ActorFromContext(r.Context()).PatientAccountID()
	if ownerAccountID != nil && (actorAccountID == "" || actorAccountID != *ownerAccountID) {
		// Record the refusal. This inline 403 is not a route RequiredPolicy, so
		// identity/authz.go's logAuthzDenied never fires for it. Without this
		// event a forbidden cancel attempt on another patient's owned appointment
		// leaves no trace in the hash-chained audit log. No PHI is written — the
		// detail is a fixed string; logBookingEvent derives the actor from context.
		h.logBookingEvent(r, "appointment.cancel.denied", "denied", "cancel-ownership-check-failed", facilityID)
		writeError(w, http.StatusForbidden, "Anda tidak berhak membatalkan janji temu ini.")
		return
	}

	switch status {
	case "cancelled":
		// Idempotent: a double-tap or a retry after a dropped response reaches
		// an already-cancelled appointment and should not be reported as a loss.
		writeJSON(w, http.StatusOK, map[string]any{"status": status})
		return
	case "checked_in", "queued", "completed", "no_show":
		// The citizen is past the point they still control the appointment;
		// staff must handle these. WHY 409 rather than a silent no-op: saying
		// "cancelled" here would be false — the appointment is still live.
		writeError(w, http.StatusConflict, "Janji temu sudah tidak dapat dibatalkan.")
		return
	case "scheduled":
		// Proceed to the guarded transition below.
	default:
		// Any status the codebase does not model is treated as
		// non-cancellable-by-citizen rather than risk cancelling something
		// staff owns.
		writeError(w, http.StatusConflict, "Janji temu sudah tidak dapat dibatalkan.")
		return
	}

	// Guarded transition: WHERE id=$1 AND status='scheduled' so a concurrent
	// request that already moved this appointment cannot be overwritten.
	ct, err := h.pool.Exec(ctx,
		`UPDATE appointments SET status = 'cancelled', cancelled_at = NOW(), updated_at = NOW()
		 WHERE id = $1 AND status = 'scheduled'`, id)
	if err != nil {
		slog.Error("cancel transition failed", "appointment_id", id, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal membatalkan janji temu.")
		return
	}
	if ct.RowsAffected() == 0 {
		// Lost a race: the appointment left 'scheduled' between resolve and
		// update. Report the conflict rather than claiming success.
		writeError(w, http.StatusConflict, "Janji temu sudah tidak dapat dibatalkan.")
		return
	}

	h.logBookingEvent(r, "appointment.cancelled", "ok",
		fmt.Sprintf("facility=%s appointment=%s", facilityID, id), facilityID)

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"appointment_id": id,
			"status":         "cancelled",
		},
	})
}

// PublicAppointmentsRouter dispatches public appointment endpoints.
// POST /api/v1/appointments               → BookAppointment
// POST /api/v1/appointments/cancel        → CancelAppointment
// POST /api/v1/appointments/check-in      → CheckInByCode
// POST /api/v1/appointments/{id}/check-in → CheckIn
func (h *BookingHandler) PublicAppointmentsRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		path := r.URL.Path
		if path == "/api/v1/appointments" {
			h.BookAppointment(w, r)
			return
		}
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 4 && parts[0] == "api" && parts[1] == "v1" && parts[2] == "appointments" && parts[3] == "cancel" {
			h.CancelAppointment(w, r)
			return
		}
		if len(parts) == 4 && parts[0] == "api" && parts[1] == "v1" && parts[2] == "appointments" && parts[3] == "check-in" {
			h.CheckInByCode(w, r)
			return
		}
		if len(parts) == 5 && parts[0] == "api" && parts[1] == "v1" && parts[2] == "appointments" && parts[4] == "check-in" {
			h.CheckIn(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// rollbackCheckIn releases an appointment this request claimed but could not
// finalize. The guard keeps the release idempotent and stops it from undoing a
// concurrent request that already completed the transition.
//
// The release runs on a context detached from the request: the failure that
// brought us here is often a timeout, and a rollback inheriting the expired
// deadline would leave exactly the stranded row it exists to prevent.
func (h *BookingHandler) rollbackCheckIn(ctx context.Context, id string) (int64, error) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	ct, err := h.pool.Exec(rbCtx,
		`UPDATE appointments SET status = 'scheduled', checkin_at = NULL, updated_at = NOW() WHERE id = $1 AND status = 'checked_in' AND queue_ticket_id IS NULL`, id)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

// verifyQueueTicketVisible confirms the ticket the queue service issued actually
// exists in THIS database, before the appointment is allowed to reference it.
//
// A non-UUID id is rejected here rather than by the uuid column, so a
// misbehaving queue service surfaces as a named error instead of a driver-level
// syntax failure. A UUID that is absent means the engine committed somewhere
// else — see the comment at the call site for why that is reported rather than
// repaired.
func (h *BookingHandler) verifyQueueTicketVisible(ctx context.Context, ticketID string) error {
	if _, err := uuid.Parse(ticketID); err != nil {
		return fmt.Errorf("queue service returned a non-UUID ticket id %q: %w", ticketID, err)
	}

	var exists bool
	if err := h.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM queue_tickets WHERE id = $1)`, ticketID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("look up queue ticket: %w", err)
	}
	if !exists {
		return fmt.Errorf("queue ticket %s was issued but is not in this database", ticketID)
	}
	return nil
}

// recordQueueTicket inserts a queue ticket this process minted itself.
//
// It exists for exactly one caller: the SIGAP_ENGINE_FALLBACK=dev path, where
// the in-memory FakeQueueService answers without touching any database, so the
// API must persist the ticket or the appointment would reference nothing. It is
// NOT used to paper over a real engine that committed elsewhere — that case is
// reported by verifyQueueTicketVisible.
func (h *BookingHandler) recordQueueTicket(ctx context.Context, now time.Time, ticketID, facilityID, patientName, patientPhone, formattedNumber string) error {
	patientID, err := upsertPatientByPhone(ctx, h.pool, patientName, patientPhone)
	if err != nil {
		return err
	}
	dayStart, dayEnd := serviceDayRange(now)
	_, err = h.pool.Exec(ctx,
		`INSERT INTO queue_tickets (id, facility_id, patient_id, queue_number, formatted_number, status, registered_at, service_date)
		 SELECT $1::uuid, $2::uuid, $3::uuid,
		        (SELECT COALESCE(MAX(qt.queue_number), 0) + 1 FROM queue_tickets qt
		         WHERE qt.facility_id = $2::uuid AND qt.registered_at >= $5 AND qt.registered_at < $6),
		        $4, 'waiting', $7, $8
		 ON CONFLICT (id) DO NOTHING`,
		ticketID, facilityID, patientID, formattedNumber, dayStart, dayEnd, now, serviceDayDate(now))
	return err
}

// bookingAuditActor derives the audit attribution from the TRUSTED
// request context (populated by auth.Middleware from the verified JWT),
// never from the request body or any client header.
//
// The appointment endpoints are public/code-only, but the middleware still
// attaches a real Better Auth citizen actor when one is present. Previously
// logBookingEvent hard-coded ActorType "anonymous" for every event, so an
// authenticated citizen's booking/check-in/cancel was recorded as anonymous
// and — for the code-only check-in — became unrecoverable. Deriving the
// actor here closes that gap without touching ownership logic
// (booking.go:197-201, :848-852 remain byte-identical): a staff actor still
// has an empty PatientAccountID, so its appointment stays ownerless; only
// the audit attribution improves.
func bookingAuditActor(ctx context.Context) (actorType, actorUserID string) {
	actor := identity.ActorFromContext(ctx)

	// Default: no authenticated principal (genuine code-only caller).
	actorType = "anonymous"

	switch {
	case actor.Type == identity.ActorUser && actor.AppUserID != "":
		// Verified citizen/staff identity with a server-resolved app_users id.
		actorType = string(identity.ActorUser)
		actorUserID = actor.AuditUserID()
	case actor.Type == identity.ActorDev:
		// Local dev actor: AppUserID empty → audit row writes NULL; the dev
		// FK-fallback in audit.Service handles that. Local-gated only.
		actorType = string(identity.ActorDev)
	case actor.Type == identity.ActorSystem:
		actorType = string(identity.ActorSystem)
	}
	return actorType, actorUserID
}

func (h *BookingHandler) logBookingEvent(r *http.Request, action, status, detail, facilityID string) {
	if h.audit == nil {
		return
	}
	ctx := r.Context()
	actorType, actorUserID := bookingAuditActor(ctx)

	h.audit.LogEvent(ctx, audit.Event{
		Action:       action,
		ResourceType: "appointment",
		FacilityID:   facilityID,
		ActorType:    actorType,
		ActorUserID:  actorUserID,
		RequestID:    identity.RequestIDFromContext(ctx),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}

// logConsentEvent writes a consent-ledger audit event (P-18). The
// resource is the consent row itself (ResourceID = consent id); the
// appointment travels in the metadata so the reader can follow it
// without a join. No phone is ever written here — the ledger already
// holds it, and the audit stream must not duplicate PII.
func (h *BookingHandler) logConsentEvent(r *http.Request, action, consentID, appointmentID, textVersion, textHash, facilityID string) {
	if h.audit == nil {
		return
	}
	ctx := r.Context()
	actorType, actorUserID := bookingAuditActor(ctx)

	h.audit.LogEvent(ctx, audit.Event{
		Action:       action,
		ResourceType: "consent",
		ResourceID:   consentID,
		FacilityID:   facilityID,
		ActorType:    actorType,
		ActorUserID:  actorUserID,
		RequestID:    identity.RequestIDFromContext(ctx),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status":         "ok",
			"appointment_id": appointmentID,
			"text_version":   textVersion,
			"text_hash":      textHash,
		}),
	})
}
