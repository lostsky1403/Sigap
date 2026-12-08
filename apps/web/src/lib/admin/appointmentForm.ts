import type { AdminAppointmentInput } from '$lib/api/types/api';

/**
 * P-19: appointment creation form validation.
 *
 * WHY THIS EXISTS ALONGSIDE THE SERVER'S
 *
 * `validateBookAppointment` in booking.go is the authority and always runs.
 * This exists for a different reason: a rejected round trip costs the
 * operator everything they typed, and the server's messages arrive only
 * after a request that may fail on a rule unrelated to the one they got
 * wrong. Catching an unpicked slot or an unticked consent box before
 * submitting turns a wall of red text into one field with one message.
 *
 * It is therefore NOT a reimplementation that could disagree. Every rule
 * here is lifted from the Go source, and `appointmentForm.test.ts` asserts
 * the two agree by parsing that source — so if a bound changes on the
 * server and not here, the build fails instead of the operator hitting a
 * wall.
 *
 * WORDS ARE THE SERVER'S, NOT OURS.
 *
 * The messages below are copies of the Go strings, not translations. When
 * the server says "Nomor HP tidak valid. ...", the client says exactly
 * that, so an operator who sees a rejection after submitting recognises
 * the same sentence they were just shown inline.
 */

/** Mirrors the 10-15 canonical-digit bound in normalizePhone. */
export const PHONE_DIGITS_MIN = 10;
export const PHONE_DIGITS_MAX = 15;

/** Mirrors the 100-character name bound in validateBookAppointment. */
export const PATIENT_NAME_MAX = 100;

export interface AppointmentFormValues {
	facility_id: string;
	service_unit_id: string;
	/** The schedule row the slot belongs to. */
	schedule_id: string;
	/** YYYY-MM-DD, the WIB service day. */
	slot_date: string;
	/** HH:MM, the slot start in WIB wall-clock time. */
	slot_start: string;
	patient_display_name: string;
	patient_phone: string;
	notes: string;
	/** The operator took the patient's consent in person or on the phone. */
	consent_given: boolean;
}

export type AppointmentFormErrors = Partial<Record<keyof AppointmentFormValues, string>>;

export function blankAppointmentForm(): AppointmentFormValues {
	return {
		facility_id: '',
		service_unit_id: '',
		schedule_id: '',
		slot_date: '',
		slot_start: '',
		patient_display_name: '',
		patient_phone: '',
		notes: '',
		consent_given: false
	};
}

/**
 * Canonical-digit count of a phone number, mirroring Go's normalizePhone:
 * strip every non-digit, then count what remains. Returns 0 for a value
 * that cannot be canonicalised (letters, another country code, a bare
 * national number without the leading 0).
 */
export function canonicalPhoneDigits(value: string): number {
	const digits = value.replace(/\D/g, '');
	if (!digits) return 0;
	if (digits.startsWith('62')) return digits.length;
	if (digits.startsWith('0')) return digits.length;
	return 0;
}

/** Mirrors Go's errInvalidPhone message exactly. */
export function validateAppointmentPhone(value: string): string {
	const trimmed = value.trim();
	if (!trimmed) return 'Nomor telepon wajib diisi (10-15 digit).';
	const digits = canonicalPhoneDigits(trimmed);
	if (digits < PHONE_DIGITS_MIN || digits > PHONE_DIGITS_MAX) {
		return 'Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.';
	}
	return '';
}

/** The date must be a real YYYY-MM-DD calendar day. */
export function isValidSlotDate(value: string): boolean {
	const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value.trim());
	if (!match) return false;
	const date = new Date(`${match[1]}-${match[2]}-${match[3]}T00:00:00Z`);
	return (
		!Number.isNaN(date.getTime()) &&
		date.getUTCFullYear() === Number(match[1]) &&
		date.getUTCMonth() + 1 === Number(match[2]) &&
		date.getUTCDate() === Number(match[3])
	);
}

/** The slot start must be HH:MM in WIB wall-clock time. */
export function isValidSlotStart(value: string): boolean {
	const match = /^(\d{2}):(\d{2})$/.exec(value.trim());
	if (!match) return false;
	const hours = Number(match[1]);
	const minutes = Number(match[2]);
	return hours <= 23 && minutes <= 59;
}

/**
 * The whole form, one field at a time. A missing facility or unit is a
 * missing choice, not a server error; a missing slot is the same. Consent
 * is a required input, not an assumption — the P-18 server refuses a
 * booking without it, so the form must refuse to submit one too.
 */
export function validateAppointmentForm(values: AppointmentFormValues): AppointmentFormErrors {
	const errors: AppointmentFormErrors = {};
	if (!values.facility_id) errors.facility_id = 'Fasilitas wajib dipilih.';
	if (!values.service_unit_id) errors.service_unit_id = 'Unit layanan wajib dipilih.';
	if (!values.slot_date || !isValidSlotDate(values.slot_date)) {
		errors.slot_date = 'Tanggal janji temu tidak valid.';
	}
	if (!values.schedule_id || !values.slot_start || !isValidSlotStart(values.slot_start)) {
		errors.slot_start = 'Jam kunjungan wajib dipilih.';
	}
	const name = values.patient_display_name.trim();
	if (!name) {
		errors.patient_display_name = 'Nama pasien wajib diisi.';
	} else if (name.length > PATIENT_NAME_MAX) {
		errors.patient_display_name = 'Nama pasien maksimal 100 karakter.';
	}
	const phoneError = validateAppointmentPhone(values.patient_phone);
	if (phoneError) errors.patient_phone = phoneError;
	if (!values.consent_given) {
		errors.consent_given =
			'Persetujuan pemrosesan data wajib diberikan untuk membuat janji temu.';
	}
	return errors;
}

export function isAppointmentFormValid(values: AppointmentFormValues): boolean {
	return Object.keys(validateAppointmentForm(values)).length === 0;
}

/**
 * Builds the POST body from validated values.
 *
 * The appointment instant is built with an explicit +07:00 offset, not by
 * parsing a local "YYYY-MM-DDTHH:mm" in the device's timezone: the slot
 * times are WIB wall-clock values, and an operator's device in another
 * timezone must not shift the booking. The server parses the RFC3339
 * instant and converts it back to WIB before comparing it to the
 * schedule, so the explicit offset and the citizen page's local-time
 * construction name the same instant for a WIB device — and this one
 * names it correctly everywhere else too.
 *
 * `notes` travels only when non-empty: an empty string is not a note, and
 * the server stores NULL for it either way.
 */
export function toAppointmentRequest(values: AppointmentFormValues): AdminAppointmentInput {
	const body: AdminAppointmentInput = {
		facility_id: values.facility_id,
		service_unit_id: values.service_unit_id,
		practitioner_schedule_id: values.schedule_id,
		patient_display_name: values.patient_display_name.trim(),
		patient_phone: values.patient_phone.trim(),
		appointment_time: `${values.slot_date}T${values.slot_start}:00+07:00`,
		consent_given: values.consent_given
	};
	const notes = values.notes.trim();
	if (notes) body.notes = notes;
	return body;
}
