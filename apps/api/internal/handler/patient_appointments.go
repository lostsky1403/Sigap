package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// listMyAppointmentsSQL resolves a citizen's own appointments by their
// internal patient identity (appointments.patient_account_id). The
// check-in code is NEVER part of the WHERE clause: identity, not possession of
// a bearer code, is what scopes this list. The rows are ordered newest-first
// so the most relevant visit is what a citizen reads first.
const listMyAppointmentsSQL = `
	SELECT a.id, a.checkin_code, a.checkin_code_enc, f.name, su.name, a.appointment_time, a.status
	FROM appointments a
	JOIN facilities f ON f.id = a.facility_id
	LEFT JOIN service_units su ON su.id = a.service_unit_id
	WHERE a.patient_account_id = $1
	ORDER BY a.appointment_time DESC`

// PatientAppointment is one appointment the signed-in citizen owns.
//
// `service_unit_name` is omitempty because the join is a LEFT JOIN: an
// appointment whose service unit was deleted (or never resolved) still has a
// facility and a time, and must still be listable without inventing a unit.
type PatientAppointment struct {
	ID              string    `json:"id"`
	CheckinCode     string    `json:"checkin_code"`
	FacilityName    string    `json:"facility_name"`
	ServiceUnitName string    `json:"service_unit_name,omitempty"`
	AppointmentTime time.Time `json:"appointment_time"`
	Status          string    `json:"appointment_status"`
}

// ListMyAppointments handles GET /api/v1/patient/appointments.
//
// Unlike the code-keyed status lookup, this endpoint is authenticated by
// ACCOUNT, not by possession of a check-in code. The actor must resolve to a
// real citizen account (identity.Actor.PatientAccountID() non-empty); a
// missing, dev, system, or staff actor fails closed with 401 because staff
// identities have their own appointment surface and a citizen's appointments
// are that citizen's alone.
//
// The query is scoped server-side to patient_account_id = that id. The client
// sends no identifier and no code; the rows returned are exactly the ones the
// authenticated account owns.
func (h *PatientHandler) ListMyAppointments(w http.ResponseWriter, r *http.Request) {
	accountID := identity.ActorFromContext(r.Context()).PatientAccountID()
	if accountID == "" {
		writeError(w, http.StatusUnauthorized, "Silakan masuk untuk melihat janji temu Anda.")
		return
	}

	if h.pool == nil {
		writeError(w, http.StatusInternalServerError, "Layanan sedang bermasalah. Coba lagi nanti.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	rows, err := h.pool.Query(ctx, listMyAppointmentsSQL, accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memuat janji temu Anda.")
		return
	}
	defer rows.Close()

	appointments := []PatientAppointment{}
	for rows.Next() {
		var appt PatientAppointment
		var serviceUnitName *string
		var codePlain, codeEnc *string
		if err := rows.Scan(
			&appt.ID,
			&codePlain,
			&codeEnc,
			&appt.FacilityName,
			&serviceUnitName,
			&appt.AppointmentTime,
			&appt.Status,
		); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal memuat janji temu Anda.")
			return
		}
		code, err := decField("appointments", "checkin_code", codeEnc, codePlain)
		if err != nil {
			slog.Error("list my appointments code decrypt failed", "err", err.Error())
			writeError(w, http.StatusInternalServerError, "Gagal memuat janji temu Anda.")
			return
		}
		appt.CheckinCode = code
		if serviceUnitName != nil {
			appt.ServiceUnitName = *serviceUnitName
		}
		appointments = append(appointments, appt)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal memuat janji temu Anda.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    appointments,
	})
}

// ClaimedAppointment is the appointment a citizen just linked to their
// account. It carries the same fields the list endpoint returns for an
// owned appointment (facility, time, status) so the client can confirm
// the RIGHT appointment was claimed without a second round trip; the
// appointment_time is appropriate here because, unlike the public
// code-keyed status lookup, this response goes only to the account that
// now owns the row.
type ClaimedAppointment struct {
	ID              string    `json:"appointment_id"`
	FacilityName    string    `json:"facility_name"`
	AppointmentTime time.Time `json:"appointment_time"`
	Status          string    `json:"appointment_status"`
}

// ClaimAppointment handles POST /api/v1/patient/appointments/claim.
//
// P-14: an anonymous appointment — booked with a check-in code and no
// signed-in citizen, so patient_account_id is NULL — is linked to the
// citizen account that claims it, so it appears in /patient/appointments
// after the patient registers.
//
// The claim proof is TWO facts, not one: the 6-character check-in code
// AND the phone number used at booking (compared in the canonical +62
// form, P-17 — the same normalization booking applies when storing it,
// so "0812 3456" and "+62 812 3456" match, and a booking stored before
// P-17 in digits-only form still matches because its stored side is
// canonicalised here too).
// A code alone is not enough. The code is the bearer credential for the
// public status lookup, and it is shown on screens and slips where it can
// be shoulder-surfed; letting code possession alone transfer ownership
// would also transfer the cancel lock (CancelAppointment refuses a
// code-only cancel once an appointment is owned), so a leaked code would
// let a stranger lock the real patient out of cancelling their own visit.
// The phone is a second fact only the booker knows, and it is already
// stored digits-only, so the comparison has no formatting false
// negatives — only a genuinely different number fails, with an honest
// message saying so.
//
// Deliberately NOT linked by email: the sign-up provisioning hook keys
// app_users by subject and never links by email (anti-takeover), and an
// automatic "same email, same appointments" link would let anyone who
// registers with a victim's email claim that victim's visits. The claim
// is an explicit, authenticated, proof-carrying action instead.
//
// Outcomes, all fail-closed:
//   - no citizen account (anonymous, staff, dev, system actor) → 401;
//   - malformed code or phone → 400;
//   - shared 30/min/IP budget with the status lookup → 429;
//   - code resolves to nothing, or to more than one row → 404
//     ("Kode tidak ditemukan."), indistinguishable from each other;
//   - phone does not match the stored phone → 403, honest message, audit
//     appointment.claim.denied — the code's existence is already public
//     through the status lookup, so no enumeration signal is added;
//   - already owned by another account → 409, audit denied; already owned
//     by THIS account → 200, idempotent;
//   - unclaimed → one atomic UPDATE ... WHERE patient_account_id IS NULL,
//     so two concurrent claims cannot both win; the loser re-reads and
//     gets 409. Audit appointment.claimed.
//
// The claim does not change the appointment's status, time, or facility,
// and it does not touch booking capacity (P-03/P-16) or the code-only
// status lookup: the code keeps resolving there exactly as before.
func (h *PatientHandler) ClaimAppointment(w http.ResponseWriter, r *http.Request) {
	accountID := identity.ActorFromContext(r.Context()).PatientAccountID()
	if accountID == "" {
		writeError(w, http.StatusUnauthorized, "Silakan masuk untuk menautkan janji temu ke akun Anda.")
		return
	}

	var req struct {
		CheckinCode  string `json:"checkin_code"`
		PatientPhone string `json:"patient_phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	// Whitespace anywhere, not just at the ends — the same tolerance as
	// the status lookup and the cancel endpoint.
	code := strings.Join(strings.Fields(req.CheckinCode), "")
	if code == "" {
		writeError(w, http.StatusBadRequest, "Kode check-in wajib diisi.")
		return
	}
	if len(code) > maxPatientCodeLen || !safeCodeRe.MatchString(code) {
		writeError(w, http.StatusBadRequest, "Kode tidak valid.")
		return
	}
	phone, err := normalizePhone(req.PatientPhone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Rate limit with the SAME limiter instance the status lookup uses
	// (30 req/min per IP). WHY shared, not a second instance: a code must
	// not be probeable at 60 combined req/min by spreading attempts
	// across the status and claim surfaces — the same reasoning as the
	// cancel endpoint.
	if h.rl != nil && !h.rl.Allow(extractIP(r)) {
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
	// index with candidates decrypted in resolveAppointmentByCode, so
	// a code mistyped across the 0/O and 1/I pairs still resolves when
	// it is unique.
	resolved, err := resolveAppointmentByCode(ctx, h.pool, code)
	if err == errAmbiguousCode || err == pgx.ErrNoRows {
		writeError(w, http.StatusNotFound, "Kode tidak ditemukan.")
		return
	}
	if err != nil {
		slog.Error("claim resolve failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal menautkan janji temu.")
		return
	}
	claimed := claimTarget{
		ID:              resolved.ID,
		Status:          resolved.Status,
		OwnerAccountID:  resolved.OwnerAccountID,
		StoredPhone:     resolved.PatientPhone,
		AppointmentTime: resolved.AppointmentTime,
		FacilityName:    resolved.FacilityName,
		FacilityID:      resolved.FacilityID,
	}

	// The phone is the second proof: it must match the number stored at
	// booking. Both sides are canonicalised the same way (P-17), so
	// formatting differences cannot fail a legitimate claim — including
	// a booking stored before P-17 in digits-only form, whose stored
	// side is canonicalised here. A stored value that cannot be
	// canonicalised at all can never match; it is a mismatch (403),
	// not a server error.
	storedPhone, err := normalizePhone(claimed.StoredPhone)
	if err != nil || storedPhone != phone {
		h.logPatientEvent(r, "appointment.claim.denied", "denied", "claim-phone-mismatch", "appointment", claimed.ID, claimed.FacilityID)
		writeError(w, http.StatusForbidden, "Nomor HP tidak cocok dengan data janji temu ini. Gunakan nomor HP yang dipakai saat membuat janji temu.")
		return
	}

	if claimed.OwnerAccountID != nil {
		if *claimed.OwnerAccountID == accountID {
			// Idempotent: a double-tap or a retry after a dropped
			// response reaches an already-owned appointment and
			// should not be reported as a loss.
			writeJSON(w, http.StatusOK, claimed.response())
			return
		}
		h.logPatientEvent(r, "appointment.claim.denied", "denied", "claim-already-owned", "appointment", claimed.ID, claimed.FacilityID)
		writeError(w, http.StatusConflict, "Janji temu ini sudah terdaftar pada akun lain.")
		return
	}

	// Fase 3 slice 3: the claim proof (code + phone, verified above)
	// is also the proof that links this appointment to its patients
	// row. Resolve-or-mint that row from the PROVEN phone and the
	// stored display name, and stamp patient_id in the same atomic
	// update that stamps patient_account_id — the two FKs on one row
	// are the proven app_users↔patients link; there is no direct
	// app_users.patient_id and no email/name guessing anywhere.
	// COALESCE keeps an already-linked patient_id untouched.
	patientID, err := upsertPatientByPhone(ctx, h.pool, resolved.PatientName, phone)
	if err != nil {
		slog.Error("claim patient upsert failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal menautkan janji temu.")
		return
	}

	// Atomic claim: the IS NULL guard is what makes two concurrent
	// claims serialize — the second UPDATE matches zero rows and falls
	// through to the 409 below instead of stealing the appointment.
	ct, err := h.pool.Exec(ctx,
		`UPDATE appointments
		 SET patient_account_id = $1,
		     patient_id = COALESCE(patient_id, $3),
		     updated_at = NOW()
		 WHERE id = $2 AND patient_account_id IS NULL`,
		accountID, claimed.ID, patientID)
	if err != nil {
		slog.Error("claim update failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal menautkan janji temu.")
		return
	}
	if ct.RowsAffected() == 0 {
		// Lost the race: another claim landed between the resolve and
		// the update. The only way the guarded UPDATE matches zero rows
		// is that the row is now owned.
		h.logPatientEvent(r, "appointment.claim.denied", "denied", "claim-race-lost", "appointment", claimed.ID, claimed.FacilityID)
		writeError(w, http.StatusConflict, "Janji temu ini sudah terdaftar pada akun lain.")
		return
	}

	// The consent ledger row for this appointment gets the same
	// proven patient link (guarded NULL-only, so a backfilled or
	// booking-time link is never re-pointed). A failure here does not
	// undo the claim: the operator backfill converges the consent row
	// by blind index, and the log line names the residue.
	if _, err := h.pool.Exec(ctx,
		`UPDATE patient_consents SET patient_id = $1
		 WHERE appointment_id = $2 AND patient_id IS NULL`,
		patientID, claimed.ID); err != nil {
		slog.Error("claim consent patient link failed; backfill will converge", "err", err.Error())
	}

	h.logPatientEvent(r, "appointment.claimed", "ok", "claim-linked", "appointment", claimed.ID, claimed.FacilityID)
	writeJSON(w, http.StatusOK, claimed.response())
}

// WithdrawConsent handles POST /api/v1/patient/appointments/consent/withdraw.
//
// P-18: the citizen who booked an appointment can withdraw the consent
// recorded at booking, which stops FUTURE notification sends about that
// appointment (the Enqueue gate refuses a send for a withdrawn consent).
// Withdrawal does not delete the appointment or undo processing that
// already happened — that is a data-subject-rights flow (finding #4 L6),
// not a withdrawal, and the endpoint says so honestly in its response.
//
// The proof is the SAME two facts as the claim (P-14): the 6-character
// check-in code AND the phone used at booking, compared in canonical +62
// form (P-17). No account is needed — the appointment is anonymous by
// design, and code + phone is exactly the proof that identifies its
// booker. A code alone is not enough, for the same shoulder-surfing
// reason the claim documents.
//
// Outcomes, all fail-closed:
//   - malformed code or phone → 400;
//   - shared 30/min/IP budget with the status lookup → 429;
//   - code resolves to nothing, or to more than one row → 404
//     ("Kode tidak ditemukan."), indistinguishable from each other;
//   - phone does not match the stored phone → 403, honest message, audit
//     consent.withdraw.denied;
//   - no consent row for the appointment (booked before P-18) → 404 with
//     an honest message: there is no record to withdraw, and the Enqueue
//     gate already treats such rows as grandfathered;
//   - already withdrawn → 200, idempotent, returning the original
//     withdrawn_at (a double-tap or a retry after a dropped response
//     must not be reported as a loss);
//   - otherwise one atomic UPDATE ... WHERE withdrawn_at IS NULL, so two
//     concurrent withdrawals cannot both win; the loser re-reads and gets
//     the idempotent 200. Audit consent.withdrawn.
func (h *PatientHandler) WithdrawConsent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CheckinCode  string `json:"checkin_code"`
		PatientPhone string `json:"patient_phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		return
	}

	code := strings.Join(strings.Fields(req.CheckinCode), "")
	if code == "" {
		writeError(w, http.StatusBadRequest, "Kode check-in wajib diisi.")
		return
	}
	if len(code) > maxPatientCodeLen || !safeCodeRe.MatchString(code) {
		writeError(w, http.StatusBadRequest, "Kode tidak valid.")
		return
	}
	phone, err := normalizePhone(req.PatientPhone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Same shared limiter as the status lookup and the claim: a code
	// must not be probeable at a multiplied rate by spreading attempts
	// across the code-bearing surfaces.
	if h.rl != nil && !h.rl.Allow(extractIP(r)) {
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
		slog.Error("consent withdraw resolve failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal menarik persetujuan.")
		return
	}
	target := claimTarget{
		ID:              resolved.ID,
		Status:          resolved.Status,
		OwnerAccountID:  resolved.OwnerAccountID,
		StoredPhone:     resolved.PatientPhone,
		AppointmentTime: resolved.AppointmentTime,
		FacilityName:    resolved.FacilityName,
		FacilityID:      resolved.FacilityID,
	}

	// The phone is the second proof, exactly as in the claim: both sides
	// canonicalised the same way (P-17), so formatting differences cannot
	// fail a legitimate withdrawal.
	storedPhone, err := normalizePhone(target.StoredPhone)
	if err != nil || storedPhone != phone {
		h.logPatientEvent(r, "consent.withdraw.denied", "denied", "withdraw-phone-mismatch", "consent", target.ID, target.FacilityID)
		writeError(w, http.StatusForbidden, "Nomor HP tidak cocok dengan data janji temu ini. Gunakan nomor HP yang dipakai saat membuat janji temu.")
		return
	}

	// Atomic withdrawal: the withdrawn_at IS NULL guard serializes two
	// concurrent withdrawals — the second UPDATE matches zero rows.
	var consentID string
	var grantedAt, withdrawnAt time.Time
	var textVersion string
	err = h.pool.QueryRow(ctx,
		`UPDATE patient_consents
		    SET withdrawn_at = NOW(), withdrawn_via = 'citizen', updated_at = NOW()
		  WHERE appointment_id = $1 AND purpose = 'appointment' AND withdrawn_at IS NULL
		  RETURNING id, granted_at, withdrawn_at, text_version`,
		target.ID).Scan(&consentID, &grantedAt, &withdrawnAt, &textVersion)
	if err != nil {
		if err == pgx.ErrNoRows {
			// Either already withdrawn (idempotent 200) or no consent
			// row at all (pre-P-18 appointment — 404, honest).
			var existingID string
			var existingWithdrawn *time.Time
			var existingVersion string
			qerr := h.pool.QueryRow(ctx,
				`SELECT id, withdrawn_at, text_version FROM patient_consents
				  WHERE appointment_id = $1 AND purpose = 'appointment'`,
				target.ID).Scan(&existingID, &existingWithdrawn, &existingVersion)
			if qerr != nil {
				if qerr == pgx.ErrNoRows {
					writeError(w, http.StatusNotFound, "Tidak ada catatan persetujuan untuk janji temu ini. Janji temu yang dibuat sebelum pencatatan persetujuan tidak memiliki catatan untuk ditarik.")
					return
				}
				slog.Error("consent withdraw lookup failed", "err", qerr.Error())
				writeError(w, http.StatusInternalServerError, "Gagal menarik persetujuan.")
				return
			}
			if existingWithdrawn != nil {
				writeJSON(w, http.StatusOK, map[string]any{
					"success": true,
					"data": map[string]any{
						"appointment_id": target.ID,
						"withdrawn_at":   existingWithdrawn.Format(time.RFC3339),
						"text_version":   existingVersion,
					},
				})
				return
			}
			// A row exists but is neither withdrawn nor matched by the
			// guarded UPDATE — unreachable in practice; fail closed
			// rather than inventing an outcome.
			slog.Error("consent withdraw inconsistent state", "appointment_id", target.ID)
			writeError(w, http.StatusInternalServerError, "Gagal menarik persetujuan.")
			return
		}
		slog.Error("consent withdraw update failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "Gagal menarik persetujuan.")
		return
	}

	h.logPatientEvent(r, "consent.withdrawn", "ok", "withdraw-citizen", "consent", consentID, target.FacilityID)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"appointment_id": target.ID,
			"withdrawn_at":   withdrawnAt.Format(time.RFC3339),
			"text_version":   textVersion,
		},
	})
}

// claimTarget is one resolved appointment row plus the proof fields the
// claim decision needs.
type claimTarget struct {
	ID              string
	Status          string
	OwnerAccountID  *string
	StoredPhone     string
	AppointmentTime time.Time
	FacilityName    string
	FacilityID      string
}

// response renders the claim target as the success payload.
func (c claimTarget) response() ClaimedAppointment {
	return ClaimedAppointment{
		ID:              c.ID,
		FacilityName:    c.FacilityName,
		AppointmentTime: c.AppointmentTime,
		Status:          c.Status,
	}
}

// logPatientEvent writes one hash-chained audit event for a patient-portal
// action, mirroring BookingHandler.logBookingEvent: the actor is derived
// from context (never hard-coded), no PHI is written — the detail is a
// fixed string — and a nil audit service is a silent no-op. The resource
// type is a parameter because the portal now writes two kinds of events:
// appointment events (claim) and consent events (withdrawal).
func (h *PatientHandler) logPatientEvent(r *http.Request, action, status, detail, resourceType, resourceID, facilityID string) {
	if h.audit == nil {
		return
	}
	ctx := r.Context()
	actor := identity.ActorFromContext(ctx)

	// Default: no authenticated principal. A claim always has one (the
	// handler 401s without a citizen account), but the helper keeps the
	// same shape as its booking counterpart.
	actorType := "anonymous"
	actorUserID := ""

	switch {
	case actor.Type == identity.ActorUser && actor.AppUserID != "":
		actorType = string(identity.ActorUser)
		actorUserID = actor.AuditUserID()
	case actor.Type == identity.ActorDev:
		actorType = string(identity.ActorDev)
	case actor.Type == identity.ActorSystem:
		actorType = string(identity.ActorSystem)
	}

	h.audit.LogEvent(ctx, audit.Event{
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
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
