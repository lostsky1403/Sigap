import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { describe, expect, it } from 'vitest';
import {
	blankAppointmentForm,
	canonicalPhoneDigits,
	isAppointmentFormValid,
	isValidSlotDate,
	isValidSlotStart,
	toAppointmentRequest,
	validateAppointmentForm,
	validateAppointmentPhone,
	type AppointmentFormValues
} from './appointmentForm';

/**
 * P-19: the admin appointment form's own validation.
 *
 * Three rules carry the weight here, and each one guards a different
 * failure mode that a screenshot cannot catch.
 *
 * The CONSENT rule exists because the server rejects a create without
 * `consent_given: true` — and, unlike the citizen flow, the consent
 * here is an operator attestation taken from the patient in person or
 * by phone. A form that could submit without it would fail at the
 * server after the operator had already told the patient the visit was
 * booked.
 *
 * The PHONE rule mirrors Go `normalizePhone` exactly, including the
 * error message: a client that accepted a number the server rejects
 * (or rejected one the server accepts) would waste the operator's
 * round trip. The message agreement is asserted verbatim, and the
 * last block reads the Go source itself so a server-side change to
 * the bound or the message fails this build instead of the operator
 * hitting a wall.
 *
 * The SLOT rule is deliberately format-only: which slots exist comes
 * from the public availability endpoint at the moment the operator
 * picks a date, and a stale client-side list must never be the
 * authority. The form checks the shape (real date, HH:MM clock time)
 * and lets the server judge the slot itself.
 */

/** A create form that is valid in every respect, so each case breaks one rule. */
function validForm(overrides: Partial<AppointmentFormValues> = {}): AppointmentFormValues {
	return {
		...blankAppointmentForm(),
		facility_id: 'fac-a',
		service_unit_id: 'unit-a',
		schedule_id: 'sched-a',
		slot_date: '2099-06-15',
		slot_start: '08:00',
		patient_display_name: 'Budi Santoso',
		patient_phone: '08123456789',
		notes: '',
		consent_given: true,
		...overrides
	};
}

describe('the blank form is not valid, and names what is missing', () => {
	it('refuses an entirely empty form', () => {
		const errors = validateAppointmentForm(blankAppointmentForm());
		expect(Object.keys(errors).sort()).toEqual(
			[
				'consent_given',
				'facility_id',
				'patient_display_name',
				'patient_phone',
				'service_unit_id',
				'slot_date',
				'slot_start'
			].sort()
		);
		expect(isAppointmentFormValid(blankAppointmentForm())).toBe(false);
	});
});

describe('the consent rule', () => {
	it('refuses a form without the operator attestation', () => {
		const form = validForm({ consent_given: false });
		expect(validateAppointmentForm(form).consent_given).toBe(
			'Persetujuan pemrosesan data wajib diberikan untuk membuat janji temu.'
		);
		expect(isAppointmentFormValid(form)).toBe(false);
	});
});

describe('the phone rule mirrors Go normalizePhone', () => {
	it('accepts the common Indonesian forms', () => {
		for (const phone of ['08123456789', '+628123456789', '628123456789', '0812 3456-789']) {
			expect(validateAppointmentPhone(phone)).toBe('');
		}
	});

	it('requires a phone at all', () => {
		expect(validateAppointmentPhone('   ')).toBe('Nomor telepon wajib diisi (10-15 digit).');
	});

	it('rejects letters, a foreign code, and out-of-range lengths with the Go message', () => {
		const message =
			'Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.';
		for (const phone of ['0812abc6789', '+11234567890', '08123', '081234567890123456']) {
			expect(validateAppointmentPhone(phone)).toBe(message);
		}
	});

	it('counts canonical digits the way Go does', () => {
		expect(canonicalPhoneDigits('0812 3456-789')).toBe(11);
		expect(canonicalPhoneDigits('+62 812-3456-789')).toBe(12);
		expect(canonicalPhoneDigits('+11234567890')).toBe(0);
		expect(canonicalPhoneDigits('')).toBe(0);
	});
});

describe('the date and slot-shape rules', () => {
	it('refuses an impossible calendar date', () => {
		expect(validateAppointmentForm(validForm({ slot_date: '2026-02-30' })).slot_date).toBe(
			'Tanggal janji temu tidak valid.'
		);
		expect(isValidSlotDate('2026-02-30')).toBe(false);
		expect(isValidSlotDate('2026-06-15')).toBe(true);
	});

	it('refuses a slot start that is not a clock time', () => {
		expect(validateAppointmentForm(validForm({ slot_start: '25:00' })).slot_start).toBe(
			'Jam kunjungan wajib dipilih.'
		);
		expect(isValidSlotStart('25:00')).toBe(false);
		expect(isValidSlotStart('08:00')).toBe(true);
	});

	it('refuses a form with no slot chosen at all', () => {
		const form = validForm({ schedule_id: '', slot_start: '' });
		expect(validateAppointmentForm(form).slot_start).toBe('Jam kunjungan wajib dipilih.');
	});

	it('refuses a name longer than 100 characters', () => {
		const form = validForm({ patient_display_name: 'A'.repeat(101) });
		expect(validateAppointmentForm(form).patient_display_name).toBe(
			'Nama pasien maksimal 100 karakter.'
		);
	});
});

describe('the request builder', () => {
	it('builds appointment_time with an explicit WIB offset, not device-local parsing', () => {
		const request = toAppointmentRequest(validForm());
		expect(request.appointment_time).toBe('2099-06-15T08:00:00+07:00');
		expect(request.practitioner_schedule_id).toBe('sched-a');
		expect(request.consent_given).toBe(true);
		expect(request.notes).toBeUndefined();
	});

	it('keeps notes when the operator wrote any', () => {
		const request = toAppointmentRequest(validForm({ notes: '  Bawa kartu BPJS  ' }));
		expect(request.notes).toBe('Bawa kartu BPJS');
	});

	it('passes the phone through as typed — the server canonicalises it', () => {
		const request = toAppointmentRequest(validForm({ patient_phone: '0812 3456-789' }));
		expect(request.patient_phone).toBe('0812 3456-789');
	});
});

describe('the phone rule agrees with the Go source', () => {
	const bookingGo = readFileSync(
		join(dirname(fileURLToPath(import.meta.url)), '..', '..', '..', '..', '..', 'apps', 'api', 'internal', 'handler', 'booking.go'),
		'utf-8'
	);

	it('keeps the 10-15 canonical-digit bound', () => {
		expect(bookingGo).toContain('len(d) < 10 || len(d) > 15');
	});

	it('keeps the exact invalid-phone message', () => {
		expect(bookingGo).toContain(
			'Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.'
		);
		expect(validateAppointmentPhone('0812abc6789')).toBe(
			'Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.'
		);
	});
});
