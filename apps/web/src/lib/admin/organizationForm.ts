/**
 * P-11: organization form validation, mirroring the checks in
 * `CreateOrganization` / `UpdateOrganization` in admin_users.go.
 *
 * The rules are deliberately the server's own: a name and a region are
 * required on create; on update only a field that is present and blank is
 * rejected, so an edit that changes one field is not told the other is
 * required — the API does not require it either.
 */

import type { OrganizationInput } from '$lib/api/endpoints/admin';

export interface OrganizationFormValues {
	name: string;
	region: string;
	/** Create always starts active; the checkbox only appears on update. */
	is_active: boolean;
}

export type OrganizationFormErrors = Partial<Record<keyof OrganizationFormValues, string>>;

export function blankOrganization(): OrganizationFormValues {
	return {
		name: '',
		region: '',
		is_active: true
	};
}

export function validateOrganizationForm(
	values: OrganizationFormValues,
	mode: 'create' | 'update' = 'create'
): OrganizationFormErrors {
	const errors: OrganizationFormErrors = {};
	const isCreate = mode === 'create';

	if (values.name.trim() === '') {
		errors.name = isCreate ? 'Nama organisasi wajib diisi.' : 'Nama organisasi tidak boleh kosong.';
	}
	if (values.region.trim() === '') {
		errors.region = isCreate
			? 'Wilayah organisasi wajib diisi.'
			: 'Wilayah organisasi tidak boleh kosong.';
	}
	return errors;
}

export function isOrganizationFormValid(
	values: OrganizationFormValues,
	mode: 'create' | 'update' = 'create'
): boolean {
	return Object.keys(validateOrganizationForm(values, mode)).length === 0;
}

/** Builds the create body: exactly the fields the POST handler declares. */
export function toOrganizationCreateRequest(values: OrganizationFormValues): OrganizationInput {
	return {
		name: values.name.trim(),
		region: values.region.trim()
	};
}

/**
 * Builds the update body by diffing against the pristine values, so only
 * changed fields are sent — the PATCH handler leaves absent fields
 * untouched, and sending an unchanged `is_active: false` would look like
 * a deliberate deactivation.
 */
export function toOrganizationUpdateRequest(
	values: OrganizationFormValues,
	original: OrganizationFormValues
): Partial<OrganizationInput> & { is_active?: boolean } {
	const body: Partial<OrganizationInput> & { is_active?: boolean } = {};
	if (values.name.trim() !== original.name.trim()) {
		body.name = values.name.trim();
	}
	if (values.region.trim() !== original.region.trim()) {
		body.region = values.region.trim();
	}
	if (values.is_active !== original.is_active) {
		body.is_active = values.is_active;
	}
	return body;
}
