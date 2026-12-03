import { describe, expect, it } from 'vitest';
import {
	blankPractitioner,
	isPractitionerFormValid,
	toPractitionerCreateRequest,
	toPractitionerUpdateRequest,
	validatePractitionerForm,
	type PractitionerFormValues
} from './practitionerForm';

describe('validatePractitionerForm', () => {
	it('requires a facility and a display name on create', () => {
		const errors = validatePractitionerForm(blankPractitioner(), 'create');
		expect(errors.facility_id).toBe('Fasilitas wajib dipilih.');
		expect(errors.display_name).toBe('Nama praktisi wajib diisi.');
	});

	it('accepts a name-only create when a facility is chosen, with no role', () => {
		expect(
			isPractitionerFormValid(
				{ facility_id: 'f1', display_name: 'dr. Anita', role: '', is_active: true },
				'create'
			)
		).toBe(true);
	});

	it('rejects names and roles over the 100-character server limit', () => {
		const errors = validatePractitionerForm(
			{
				facility_id: 'f1',
				display_name: 'A'.repeat(101),
				role: 'R'.repeat(101),
				is_active: true
			},
			'create'
		);
		expect(errors.display_name).toBe('Nama praktisi maksimal 100 karakter.');
		expect(errors.role).toBe('Peran / spesialisasi maksimal 100 karakter.');
	});

	it('accepts a partial update that only flips is_active', () => {
		const original: PractitionerFormValues = {
			facility_id: 'f1',
			display_name: 'dr. Anita',
			role: 'Dokter Umum',
			is_active: true
		};
		const changed = { ...original, is_active: false };
		expect(isPractitionerFormValid(changed, 'update')).toBe(true);
		expect(toPractitionerUpdateRequest(changed, original)).toEqual({ is_active: false });
	});
});

describe('toPractitionerCreateRequest', () => {
	it('omits the role key when no role is given, and trims the name', () => {
		const body = toPractitionerCreateRequest({
			facility_id: 'f1',
			display_name: '  dr. Anita  ',
			role: '',
			is_active: true
		});
		expect(body).toEqual({ facility_id: 'f1', display_name: 'dr. Anita' });
		expect('role' in body).toBe(false);
	});

	it('sends a trimmed role when one is given', () => {
		const body = toPractitionerCreateRequest({
			facility_id: 'f1',
			display_name: 'dr. Anita',
			role: '  Dokter Umum  ',
			is_active: true
		});
		expect(body).toEqual({ facility_id: 'f1', display_name: 'dr. Anita', role: 'Dokter Umum' });
	});
});

describe('toPractitionerUpdateRequest', () => {
	const original: PractitionerFormValues = {
		facility_id: 'f1',
		display_name: 'dr. Anita',
		role: 'Dokter Umum',
		is_active: true
	};

	it('sends only the fields that changed', () => {
		const body = toPractitionerUpdateRequest(
			{ ...original, display_name: 'dr. Anita Sari' },
			original
		);
		expect(body).toEqual({ display_name: 'dr. Anita Sari' });
	});

	it('clears the role with an explicit null when it is emptied', () => {
		const body = toPractitionerUpdateRequest({ ...original, role: '   ' }, original);
		expect(body).toEqual({ role: null });
	});

	it('sends an empty body when nothing changed', () => {
		expect(toPractitionerUpdateRequest(original, original)).toEqual({});
	});

	it('never sends facility_id, which is not updatable', () => {
		const body = toPractitionerUpdateRequest(
			{ ...original, facility_id: 'f2', display_name: 'dr. Anita Sari' },
			original
		);
		expect('facility_id' in body).toBe(false);
		expect(body).toEqual({ display_name: 'dr. Anita Sari' });
	});
});
