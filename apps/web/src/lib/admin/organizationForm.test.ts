import { describe, expect, it } from 'vitest';
import {
	blankOrganization,
	isOrganizationFormValid,
	toOrganizationCreateRequest,
	toOrganizationUpdateRequest,
	validateOrganizationForm,
	type OrganizationFormValues
} from './organizationForm';

/**
 * P-11: the organization form's own validation.
 *
 * The rule that carries the weight is the mode split: create demands the
 * full required set (name + region), while update rejects only a field that
 * is present and blank — so a one-field rename is never blocked by an
 * untouched region the server never asked for. The two modes are asserted
 * separately, because a rule that applies to both is a bug waiting to happen.
 *
 * The update request builder carries the second rule: only changed fields
 * are sent. Sending an unchanged `is_active: false` would read as a
 * deliberate deactivation, so the diff is asserted field by field.
 */

/** A create form that is valid in every respect, so each case breaks one rule. */
function validForm(overrides: Partial<OrganizationFormValues> = {}): OrganizationFormValues {
	return {
		...blankOrganization(),
		name: 'Org Uji',
		region: 'Jawa Barat',
		...overrides
	};
}

describe('the blank form is not valid, and names what is missing', () => {
	it('refuses an entirely empty create form', () => {
		const errors = validateOrganizationForm(blankOrganization(), 'create');
		expect(Object.keys(errors).sort()).toEqual(['name', 'region'].sort());
		expect(isOrganizationFormValid(blankOrganization(), 'create')).toBe(false);
	});

	it('accepts a filled create form', () => {
		expect(validateOrganizationForm(validForm(), 'create')).toEqual({});
		expect(isOrganizationFormValid(validForm(), 'create')).toBe(true);
	});

	it('names a blank name and a blank region separately on update', () => {
		expect(validateOrganizationForm(validForm({ name: '   ' }), 'update')).toEqual({
			name: 'Nama organisasi tidak boleh kosong.'
		});
		expect(validateOrganizationForm(validForm({ region: '' }), 'update')).toEqual({
			region: 'Wilayah organisasi tidak boleh kosong.'
		});
	});
});

describe('the create request carries exactly the declared fields', () => {
	it('trims name and region', () => {
		expect(toOrganizationCreateRequest(validForm({ name: '  Org Uji  ', region: ' Banten ' }))).toEqual({
			name: 'Org Uji',
			region: 'Banten'
		});
	});
});

describe('the update request sends only what changed', () => {
	it('sends nothing when nothing changed', () => {
		const before = validForm();
		expect(toOrganizationUpdateRequest(validForm(), before)).toEqual({});
	});

	it('sends only the renamed field', () => {
		const before = validForm();
		expect(toOrganizationUpdateRequest(validForm({ name: 'Org Baru' }), before)).toEqual({
			name: 'Org Baru'
		});
	});

	it('sends is_active only when it flipped', () => {
		const before = validForm();
		expect(toOrganizationUpdateRequest(validForm({ is_active: false }), before)).toEqual({
			is_active: false
		});
	});
});
