/**
 * D1: service unit form validation, mirroring the checks in
 * `validateCreateServiceUnit` in admin.go.
 *
 * The rules are deliberately the server's own: a facility and a name are
 * required (a unit with no facility cannot be offered on any schedule,
 * and a unit with no name cannot be shown on one). The name limit is
 * 1–100 characters after trimming; the code is optional but capped at
 * 20 characters. The description is optional with no server limit, so
 * none is invented here.
 *
 * Creation always starts active: `is_active` defaults to TRUE in the
 * schema (migration 0005), and the create handler never takes it — so
 * a new unit is offered in the schedule and appointment dropdowns (and
 * public booking) the moment it is created. There is no edit mode yet:
 * renaming or deactivating a unit is a follow-up, not part of this
 * defect fix.
 */

import type { ServiceUnitInput } from '$lib/api/endpoints/admin';

export interface ServiceUnitFormValues {
	facility_id: string;
	name: string;
	/** Operator-assigned shorthand, e.g. "PU". Optional. */
	code: string;
	/** Free text about the unit. Optional. */
	description: string;
}

export type ServiceUnitFormErrors = Partial<Record<keyof ServiceUnitFormValues, string>>;

export function blankServiceUnit(): ServiceUnitFormValues {
	return {
		facility_id: '',
		name: '',
		code: '',
		description: ''
	};
}

export function validateServiceUnitForm(values: ServiceUnitFormValues): ServiceUnitFormErrors {
	const errors: ServiceUnitFormErrors = {};

	if (values.facility_id.trim() === '') {
		errors.facility_id = 'Fasilitas wajib dipilih.';
	}
	if (values.name.trim() === '') {
		errors.name = 'Nama unit layanan wajib diisi.';
	}
	if (values.name.trim().length > 100) {
		errors.name = 'Nama unit layanan maksimal 100 karakter.';
	}
	// Code is optional, but a value longer than the server allows is
	// rejected here so the operator learns it before submitting.
	if (values.code.trim().length > 20) {
		errors.code = 'Kode unit layanan maksimal 20 karakter.';
	}
	return errors;
}

export function isServiceUnitFormValid(values: ServiceUnitFormValues): boolean {
	return Object.keys(validateServiceUnitForm(values)).length === 0;
}

/**
 * Builds the create body: exactly the fields the POST handler declares.
 * The facility travels as the caller's first argument to
 * `createServiceUnit`, not in this body — mirroring the client, which
 * puts `facility_id` in the body itself while this builder only owns
 * the unit's own fields.
 */
export function toServiceUnitCreateRequest(values: ServiceUnitFormValues): ServiceUnitInput {
	const body: ServiceUnitInput = {
		name: values.name.trim()
	};
	if (values.code.trim() !== '') {
		body.code = values.code.trim();
	}
	if (values.description.trim() !== '') {
		body.description = values.description.trim();
	}
	return body;
}
