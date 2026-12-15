package consent

// Canonical consent texts (Fase 3 slice 5, migration 0027).
//
// Until this slice the ledger stored only text_version='v1' — a label
// pointing at wording that lived in the booking form. A label is not
// evidence: if the form wording drifted, nothing in the database
// would show it. This file is now the canonical, versioned text; the
// SHA-256 of the exact bytes below is recorded on every new
// patient_consents row (text_hash) at grant time, so an auditor can
// recompute the hash from this file and prove which wording the
// citizen agreed to. Rows granted before 0027 keep text_hash NULL —
// declared legacy in docs/operations/field-encryption.md, never
// reconstructed after the fact.
//
// Rules for changing a text:
//   - NEVER edit a published version in place. A wording change is a
//     new version key ('v2', ...) with its own entry; old rows keep
//     hashing to the old text forever.
//   - The web form must show the current version's wording verbatim
//     (apps/web/src/routes/appointments/new/+page.svelte for v1; the
//     admin attestation form states the same grant in operator voice
//     and records the same version+hash).
//   - Hash input is the UTF-8 bytes of the string exactly as written
//     here: single spaces, no trailing newline.

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// AppointmentTextVersion is the current booking-consent text version.
const AppointmentTextVersion = "v1"

// AppointmentPurpose is the single declared consent purpose today
// (patient_consents.purpose CHECK, 0020): processing the booking and
// sending reminders about it. A sharing/research purpose is a future
// migration + text version, not a new string here alone.
const AppointmentPurpose = "appointment"

// GranteeFacility is the grantee_type for a booking consent: the
// facility the appointment is with (grantee_id = facilities.id).
const GranteeFacility = "facility"

// appointmentTexts maps text_version -> canonical wording.
var appointmentTexts = map[string]string{
	// v1: the exact citizen-facing wording shown since P-18 in the
	// booking form. Frozen — see rules above.
	"v1": "Dengan mencentang ini, saya setuju data nama dan nomor telepon saya dipakai untuk membuat janji temu ini, mengatur antrean, dan mengirim pengingat kunjungan. Saya bisa menarik persetujuan ini kapan saja dari halaman status janji — penarikan hanya menghentikan pengiriman selanjutnya, bukan menghapus janji yang sudah dibuat.",
}

// Text returns the canonical wording for a version, if known.
func Text(version string) (string, bool) {
	t, ok := appointmentTexts[version]
	return t, ok
}

// TextHash returns the SHA-256 hex recorded in
// patient_consents.text_hash for a version. Unknown versions return
// ok=false: callers must refuse the grant rather than record a hash
// for wording nobody can produce.
func TextHash(version string) (string, bool) {
	t, ok := appointmentTexts[version]
	if !ok {
		return "", false
	}
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:]), true
}

// AppointmentExpiry is when a booking consent lapses: 30 days after
// the appointment. The purpose (process the booking, send reminders
// about it) is spent once the visit is well past; after this instant
// the notification gate refuses further sends for the appointment.
// Withdrawal before expiry still stops sends immediately, and expiry
// never deletes the appointment or the ledger row. Legacy rows have
// expires_at NULL (no expiry was recorded when they were granted)
// and are governed by withdrawal only.
func AppointmentExpiry(appointmentTime time.Time) time.Time {
	return appointmentTime.Add(30 * 24 * time.Hour)
}
