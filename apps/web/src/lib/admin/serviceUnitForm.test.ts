import { describe, expect, it } from 'vitest';
import {
	blankServiceUnit,
	isServiceUnitFormValid,
	toServiceUnitCreateRequest,
	validateServiceUnitForm
} from './serviceUnitForm';

describe('validateServiceUnitForm', () => {
	it('requires a facility and a name on create', () => {
		const errors = validateServiceUnitForm(blankServiceUnit());
		expect(errors.facility_id).toBe('Fasilitas wajib dipilih.');
		expect(errors.name).toBe('Nama unit layanan wajib diisi.');
	});

	it('accepts a name-only create when a facility is chosen', () => {
		expect(
			isServiceUnitFormValid({
				facility_id: 'f1',
				name: 'Poli Umum',
				code: '',
				description: ''
			})
		).toBe(true);
	});

	it('rejects a name over the 100-character server limit', () => {
		const errors = validateServiceUnitForm({
			facility_id: 'f1',
			name: 'A'.repeat(101),
			code: '',
			description: ''
		});
		expect(errors.name).toBe('Nama unit layanan maksimal 100 karakter.');
	});

	it('rejects a code over the 20-character server limit', () => {
		const errors = validateServiceUnitForm({
			facility_id: 'f1',
			name: 'Poli Umum',
			code: 'C'.repeat(21),
			description: ''
		});
		expect(errors.code).toBe('Kode unit layanan maksimal 20 karakter.');
	});

	it('accepts a blank name as missing, not as a name', () => {
		const errors = validateServiceUnitForm({
			facility_id: 'f1',
			name: '   ',
			code: '',
			description: ''
		});
		expect(errors.name).toBe('Nama unit layanan wajib diisi.');
	});
});

describe('toServiceUnitCreateRequest', () => {
	it('omits code and description when neither is given, and trims the name', () => {
		const body = toServiceUnitCreateRequest({
			facility_id: 'f1',
			name: '  Poli Umum  ',
			code: '',
			description: ''
		});
		expect(body).toEqual({ name: 'Poli Umum' });
		expect('code' in body).toBe(false);
		expect('description' in body).toBe(false);
	});

	it('sends trimmed code and description when given', () => {
		const body = toServiceUnitCreateRequest({
			facility_id: 'f1',
			name: 'Poli Umum',
			code: '  PU  ',
			description: '  Layanan umum.  '
		});
		expect(body).toEqual({ name: 'Poli Umum', code: 'PU', description: 'Layanan umum.' });
	});
});
