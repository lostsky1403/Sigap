package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sigap/sigap/apps/api/internal/audit"
)

// ---------------------------------------------------------------------------
// P-18: audit readable + consent wired.
//
// The audit log was write-only (audit.read existed but gated nothing) and
// consent was a pure-Go evaluator with zero callers. These tests pin the
// read side (labels, filters, pagination), the booking consent contract
// (required, recorded atomically with the appointment, audited), and the
// withdrawal flow (two-fact proof, idempotent, Enqueue gate is tested in
// the notification package).
// ---------------------------------------------------------------------------

func TestAuditLabel_KnownAndUnknown(t *testing.T) {
	cases := []struct {
		action string
		want   string
	}{
		{"appointment.created", "Janji temu dibuat"},
		{"consent.granted", "Persetujuan diberikan"},
		{"consent.withdrawn", "Persetujuan ditarik"},
		{"consent.withdraw.denied", "Penarikan persetujuan ditolak"},
		{"facility.deactivated", "Fasilitas dinonaktifkan"},
		{"facility.reactivated", "Fasilitas diaktifkan kembali"},
		{"queue.generate", "Nomor antrean dibuat"},
		{"queue.read", "Detail antrean dilihat"},
		{"appointment.options", "Pilihan janji temu dilihat"},
		{"user.role.granted", "Peran diberikan"},
		{"user.role.revoked", "Peran dicabut"},
		{"user.roles.update", "Peran pengguna diubah"},
		{"authz.denied", "Akses ditolak (otorisasi)"},
		// Unknown actions render as their raw name, never blank — a new
		// action added by a later PR stays readable without a map update.
		{"something.new_action", "something.new_action"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := AuditLabel(tc.action); got != tc.want {
			t.Errorf("AuditLabel(%q) = %q, want %q", tc.action, got, tc.want)
		}
	}
}

func TestAuditListWhere_InvalidFilters(t *testing.T) {
	// An invalid UUID or date must be refused, not silently ignored: a
	// filter that cannot mean what the caller typed must never return an
	// unfiltered list and look like it worked.
	for _, q := range []string{
		"/api/v1/admin/audit-events?actor_user_id=not-a-uuid",
		"/api/v1/admin/audit-events?facility_id=not-a-uuid",
		"/api/v1/admin/audit-events?from=not-a-date",
		"/api/v1/admin/audit-events?to=2026-13-40T00:00:00Z",
		"/api/v1/admin/audit-events?action=" + strings.Repeat("x", 129),
	} {
		req := httptest.NewRequest(http.MethodGet, q, nil)
		if _, _, err := auditListWhere(req); err == nil {
			t.Errorf("auditListWhere(%q) = no error, want refusal", q)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events?action=consent.granted&actor_type=anonymous", nil)
	where, args, err := auditListWhere(req)
	if err != nil {
		t.Fatalf("auditListWhere valid filters: %v", err)
	}
	if !strings.Contains(where, "ae.action = $1") || !strings.Contains(where, "ae.actor_type = $2") {
		t.Errorf("unexpected WHERE %q args %v", where, args)
	}
}

func TestListAuditEvents_FiltersAndPagination(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	auditSvc := audit.NewService(pool)
	h := NewAuditHandler(pool).WithAudit(auditSvc)

	orgID := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Audit Org", "Jawa Barat")
	facID := uuid.NewString()
	seedOrgFacility(ctx, pool, facID, "Audit Facility", orgID)

	// Three seeded rows: two appointment.created (one at the facility,
	// one global) and one consent.granted at the facility. Migration
	// 0022's genesis row (audit.chain.genesis) is a fourth, real row in
	// the unfiltered list.
	rows := []struct {
		action, resourceType, facilityID string
	}{
		{"appointment.created", "appointment", facID},
		{"appointment.created", "appointment", ""},
		{"consent.granted", "consent", facID},
	}
	for _, r := range rows {
		var fac any
		if r.facilityID != "" {
			fac = r.facilityID
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, facility_id, metadata, event_hash)
			 VALUES (NOW(), 'anonymous', $1, $2, $3, '{}', 'hash')`,
			r.action, r.resourceType, fac); err != nil {
			t.Fatalf("seed audit row: %v", err)
		}
	}

	call := func(query string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events"+query, nil)
		rec := httptest.NewRecorder()
		h.ListAuditEvents(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal list response: %v", err)
		}
		return rec.Code, body
	}

	_, body := call("")
	if int(body["total"].(float64)) != 4 {
		t.Errorf("unfiltered total=%v, want 4 (3 seeded + genesis)", body["total"])
	}
	data := body["data"].([]any)
	if len(data) != 4 {
		t.Fatalf("unfiltered rows=%d, want 4 (3 seeded + genesis)", len(data))
	}
	// Newest-first is asserted loosely (all rows share NOW()): every row
	// must carry its Indonesian label and no raw PII field.
	for _, item := range data {
		row := item.(map[string]any)
		if row["action_label"] == "" {
			t.Errorf("row %v has empty action_label", row["action"])
		}
		if _, ok := row["ip_hash"]; ok {
			t.Errorf("row leaks ip_hash: %v", row)
		}
	}

	_, body = call("?action=consent.granted")
	if int(body["total"].(float64)) != 1 {
		t.Errorf("action filter total=%v, want 1", body["total"])
	}
	_, body = call("?facility_id=" + facID)
	if int(body["total"].(float64)) != 2 {
		t.Errorf("facility filter total=%v, want 2", body["total"])
	}
	_, body = call("?resource_type=consent")
	if int(body["total"].(float64)) != 1 {
		t.Errorf("resource_type filter total=%v, want 1", body["total"])
	}
	// Pagination is asserted on a FILTERED set, not the unfiltered list:
	// every list call writes its own audit.list row, so the unfiltered
	// total grows by one per call and a fixed total would be wrong.
	_, body = call("?action=appointment.created&limit=1&offset=0")
	if int(body["total"].(float64)) != 2 || len(body["data"].([]any)) != 1 {
		t.Errorf("page 1: total=%v rows=%d, want 2/1", body["total"], len(body["data"].([]any)))
	}
	_, body = call("?action=appointment.created&limit=1&offset=1")
	if len(body["data"].([]any)) != 1 {
		t.Errorf("page 2: rows=%d, want 1", len(body["data"].([]any)))
	}

	// Invalid filter is a 400, not an unfiltered 200.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events?actor_user_id=nope", nil)
	rec := httptest.NewRecorder()
	h.ListAuditEvents(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid filter status=%d, want 400", rec.Code)
	}

	// Reading the log audits the read itself (action audit.list).
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events WHERE action = 'audit.list'`).Scan(&n); err != nil || n == 0 {
		t.Errorf("expected audit.list rows after reads, got %d err %v", n, err)
	}
}

// bookConsentedAppointment books one appointment through the handler with
// explicit consent and returns its id and check-in code.
func bookConsentedAppointment(t *testing.T, h *BookingHandler, facID, unitID, schedID, aptTime, phone string) (string, string) {
	t.Helper()
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Andi Warga",
		"patient_phone":            phone,
		"appointment_time":         aptTime,
		"consent_given":            true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("book with consent: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			ID          string `json:"id"`
			CheckinCode string `json:"checkin_code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal booking response: %v", err)
	}
	return body.Data.ID, body.Data.CheckinCode
}

func TestBookAppointment_WithoutConsent_Returns400(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)

	h := NewBookingHandler(pool, nil)
	rec := bookViaHandler(t, h, map[string]any{
		"facility_id":              facID,
		"service_unit_id":          unitID,
		"practitioner_schedule_id": schedID,
		"patient_display_name":     "Andi Warga",
		"patient_phone":            "081234567890",
		"appointment_time":         aptTime,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("booking without consent: status=%d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("Persetujuan")) {
		t.Errorf("expected consent message, got %s", rec.Body.String())
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments`).Scan(&n); err != nil || n != 0 {
		t.Errorf("expected 0 appointments after refused booking, got %d err %v", n, err)
	}
}

func TestBookAppointment_CreatesConsentRowAndAudits(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)

	auditSvc := audit.NewService(pool)
	h := NewBookingHandler(pool, nil).WithAudit(auditSvc)
	apptID, _ := bookConsentedAppointment(t, h, facID, unitID, schedID, aptTime, "081234567890")

	// One consent row, same transaction as the appointment: canonical
	// phone sealed since Fase 3 slice 1 (plaintext NULL, envelope
	// decrypts to canonical), purpose appointment, text version v1,
	// not withdrawn.
	var phonePlain, phoneEnc *string
	var purpose, version string
	var withdrawn *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT patient_phone, patient_phone_enc, purpose, text_version, withdrawn_at
		   FROM patient_consents WHERE appointment_id = $1`, apptID).
		Scan(&phonePlain, &phoneEnc, &purpose, &version, &withdrawn); err != nil {
		t.Fatalf("consent row missing for appointment %s: %v", apptID, err)
	}
	if phonePlain != nil {
		t.Errorf("consent phone plaintext=%q, want NULL (sealed)", *phonePlain)
	}
	phone, err := decField("patient_consents", "patient_phone", phoneEnc, phonePlain)
	if err != nil {
		t.Fatalf("decrypt consent phone: %v", err)
	}
	if phone != "+6281234567890" {
		t.Errorf("consent phone=%q, want canonical +6281234567890", phone)
	}
	if purpose != "appointment" || version != "v1" || withdrawn != nil {
		t.Errorf("consent row purpose=%q version=%q withdrawn=%v", purpose, version, withdrawn)
	}
	// The grant is audited as its own consent resource.
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE action = 'consent.granted' AND resource_type = 'consent'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("expected 1 consent.granted audit event, got %d err %v", n, err)
	}
}

// dispatchWithdraw drives the withdrawal endpoint with a JSON body.
func dispatchWithdraw(h *PatientHandler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/patient/appointments/consent/withdraw", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.WithdrawConsent(rec, req)
	return rec
}

func TestWithdrawConsent_HappyPathAndIdempotent(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)

	auditSvc := audit.NewService(pool)
	bh := NewBookingHandler(pool, nil).WithAudit(auditSvc)
	apptID, code := bookConsentedAppointment(t, bh, facID, unitID, schedID, aptTime, "081234567890")

	ph := NewPatientHandler(pool, nil).WithAudit(auditSvc)
	rec := dispatchWithdraw(ph, `{"checkin_code":"`+code+`","patient_phone":"+62 812-3456-7890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("withdraw: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var first struct {
		Data struct {
			AppointmentID string `json:"appointment_id"`
			WithdrawnAt   string `json:"withdrawn_at"`
			TextVersion   string `json:"text_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("unmarshal withdraw response: %v", err)
	}
	if first.Data.AppointmentID != apptID || first.Data.TextVersion != "v1" || first.Data.WithdrawnAt == "" {
		t.Errorf("unexpected withdraw payload: %+v", first.Data)
	}

	// The ledger row is withdrawn in place, never deleted.
	var withdrawn *time.Time
	var via *string
	if err := pool.QueryRow(ctx,
		`SELECT withdrawn_at, withdrawn_via FROM patient_consents WHERE appointment_id = $1`, apptID).
		Scan(&withdrawn, &via); err != nil || withdrawn == nil || via == nil || *via != "citizen" {
		t.Fatalf("ledger after withdraw: withdrawn=%v via=%v err=%v", withdrawn, via, err)
	}
	// The withdraw event carries the CONSENT row id as its resource_id
	// (not the appointment id), so count by action.
	var m int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events WHERE action = 'consent.withdrawn'`).Scan(&m); err != nil || m != 1 {
		t.Errorf("expected 1 consent.withdrawn audit event, got %d err %v", m, err)
	}

	// Idempotent: a second withdrawal answers 200 with the SAME
	// withdrawn_at and writes no second audit event.
	rec = dispatchWithdraw(ph, `{"checkin_code":"`+code+`","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second withdraw: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var second struct {
		Data struct {
			WithdrawnAt string `json:"withdrawn_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("unmarshal second withdraw: %v", err)
	}
	if second.Data.WithdrawnAt != first.Data.WithdrawnAt {
		t.Errorf("second withdraw withdrawn_at=%q, want original %q", second.Data.WithdrawnAt, first.Data.WithdrawnAt)
	}
	m = 0
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events WHERE action = 'consent.withdrawn'`).Scan(&m); err != nil || m != 1 {
		t.Errorf("expected still 1 consent.withdrawn audit event, got %d err %v", m, err)
	}
}

func TestWithdrawConsent_WrongPhoneUnknownCodeNoRow(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	facID, unitID, schedID, aptTime := seedCapacitySchedule(t, pool, 3)

	bh := NewBookingHandler(pool, nil)
	apptID, code := bookConsentedAppointment(t, bh, facID, unitID, schedID, aptTime, "081234567890")

	ph := NewPatientHandler(pool, nil)
	// Wrong phone: 403, honest message, consent untouched.
	rec := dispatchWithdraw(ph, `{"checkin_code":"`+code+`","patient_phone":"081299999999"}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("wrong phone: status=%d, want 403: %s", rec.Code, rec.Body.String())
	}
	var withdrawn *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT withdrawn_at FROM patient_consents WHERE appointment_id = $1`, apptID).
		Scan(&withdrawn); err != nil || withdrawn != nil {
		t.Errorf("consent must stay active after wrong-phone withdraw, withdrawn=%v err=%v", withdrawn, err)
	}
	// Unknown code: 404, indistinguishable from an ambiguous code.
	rec = dispatchWithdraw(ph, `{"checkin_code":"NOPE12","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown code: status=%d, want 404: %s", rec.Code, rec.Body.String())
	}
	// No consent row (pre-P-18 appointment, seeded directly): 404 with
	// an honest message, not a silent success.
	legacyID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO appointments
		   (id, facility_id, service_unit_id, patient_display_name,
		    patient_phone, appointment_time, status, checkin_code)
		 VALUES ($1, $2, $3, 'Legacy', '+628123456791', NOW() + interval '2 days', 'scheduled', 'LEGACY')`,
		legacyID, facID, unitID); err != nil {
		t.Fatalf("seed legacy appointment: %v", err)
	}
	rec = dispatchWithdraw(ph, `{"checkin_code":"LEGACY","patient_phone":"08123456791"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("legacy appointment: status=%d, want 404: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("Tidak ada catatan persetujuan")) {
		t.Errorf("expected no-consent-record message, got %s", rec.Body.String())
	}
}
