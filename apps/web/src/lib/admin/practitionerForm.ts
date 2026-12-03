/**
 * P-12: practitioner form validation, mirroring the checks in
 * `CreatePractitioner` / `UpdatePractitioner` in admin_practitioners.go.
 *
 * The rules are deliberately the server's own: on create, a facility and
 * a display name are required (a practitioner with no facility cannot be
 * linked to any schedule, and a practitioner with no name cannot be
 * shown on one). On update, only a field that is present and blank is
 * rejected, so an edit that changes one field is not told the other is
 * required — the API does not require it either.
 *
 * `role` is optional in both modes and is trimmed: an empty string
 * clears the role to NULL, which the update builder expresses by
 * sending `role: null` explicitly.
 */

import type { PractitionerInput } from '$lib/api/endpoints/admin';

export interface PractitionerFormValues {
	facility_id: string;
	display_name: string;
	/** Gelar / spesialisasi, e.g. "Dokter Umum". Optional. */
	role: string;
	/** Create always starts active; the checkbox only appears on update. */
	is_active: boolean;
}

export type PractitionerFormErrors = Partial<Record<keyof PractitionerFormValues, string>>;

export function blankPractitioner(): PractitionerFormValues {
	return {
		facility_id: '',
		display_name: '',
		role: '',
		is_active: true
	};
}

export function validatePractitionerForm(
	values: PractitionerFormValues,
	mode: 'create' | 'update' = 'create'
): PractitionerFormErrors {
	const errors: PractitionerFormErrors = {};
	const isCreate = mode === 'create';

	if (values.facility_id.trim() === '') {
		errors.facility_id = isCreate
			? 'Fasilitas wajib dipilih.'
			: 'Fasilitas tidak boleh kosong.';
	}
	if (values.display_name.trim() === '') {
		errors.display_name = isCreate ? 'Nama praktisi wajib diisi.' : 'Nama praktisi tidak boleh kosong.';
	}
	// Role is optional, but a value longer than the server allows is
	// rejected here so the operator learns it before submitting. The
	// name limit is checked the same way.
	if (values.display_name.trim().length > 100) {
		errors.display_name = 'Nama praktisi maksimal 100 karakter.';
	}
	if (values.role.trim().length > 100) {
		errors.role = 'Peran / spesialisasi maksimal 100 karakter.';
	}
	return errors;
}

export function isPractitionerFormValid(
	values: PractitionerFormValues,
	mode: 'create' | 'update' = 'create'
): boolean {
	return Object.keys(validatePractitionerForm(values, mode)).length === 0;
}

/** Builds the create body: exactly the fields the POST handler declares. */
export function toPractitionerCreateRequest(values: PractitionerFormValues): PractitionerInput {
	const body: PractitionerInput = {
		facility_id: values.facility_id,
		display_name: values.display_name.trim()
	};
	if (values.role.trim() !== '') {
		body.role = values.role.trim();
	}
	return body;
}

/**
 * Builds the update body by diffing against the pristine values, so only
 * changed fields are sent — the PATCH handler leaves absent fields
 * untouched, and sending an unchanged `is_active: false` would look like
 * a deliberate deactivation.
 *
 * A role cleared in the form travels as an explicit `role: null`, because
 * an absent key would leave the old role in place.
 */
export function toPractitionerUpdateRequest(
	values: PractitionerFormValues,
	original: PractitionerFormValues
): Omit<Partial<PractitionerInput>, 'role'> & { role?: string | null; is_active?: boolean } {
	const body: Omit<Partial<PractitionerInput>, 'role'> & { role?: string | null; is_active?: boolean } = {};
	if (values.display_name.trim() !== original.display_name.trim()) {
		body.display_name = values.display_name.trim();
	}
	if (values.role.trim() !== original.role.trim()) {
		body.role = values.role.trim() === '' ? null : values.role.trim();
	}
	if (values.is_active !== original.is_active) {
		body.is_active = values.is_active;
	}
	// Facility is never updatable (re-parenting would silently move
	// every schedule the practitioner is linked to), so it is never
	// sent on update.
	return body;
}
