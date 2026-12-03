<script lang="ts">
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import { DENSITY } from '$lib/ui/density';
	import { RADIUS } from '$lib/design/tokens';
	import {
		blankOrganization,
		isOrganizationFormValid,
		validateOrganizationForm,
		type OrganizationFormErrors,
		type OrganizationFormValues
	} from './organizationForm';
	import type { AdminOrganization } from '$lib/api/endpoints/admin';

	/**
	 * P-11: the organization create/edit form.
	 *
	 * The fields are exactly the ones `CreateOrganizationRequest` /
	 * `UpdateOrganizationRequest` declare: name and region, plus the
	 * `is_active` toggle on update only (creation always starts active).
	 * There is no delete: facilities reference organizations
	 * ON DELETE RESTRICT, and the repo has a no-DELETE pattern for
	 * admin-managed entities — so no delete control is offered here either.
	 */
	export let organization: AdminOrganization | null = null;
	export let busy: boolean = false;
	export let submitError: string = '';
	export let onSubmit: (values: OrganizationFormValues) => void = () => {};
	export let onCancel: () => void = () => {};
	/**
	 * Hide the form's own action row. Same reason as FacilityEditor: the
	 * editor is mounted as the BODY of `AdminConfirmDialog`, which already
	 * renders a Batal/Simpan pair in its footer. Keeping both gives the
	 * operator two Save buttons and two Cancel buttons inside one modal.
	 */
	export let hideActions = false;

	/** Seeded from the row, so an edit starts from what the server holds. */
	function fromOrganization(row: AdminOrganization): OrganizationFormValues {
		return {
			name: row.name ?? '',
			region: row.region ?? '',
			is_active: row.is_active ?? true
		};
	}

	let values: OrganizationFormValues = organization
		? fromOrganization(organization)
		: blankOrganization();
	let errors: OrganizationFormErrors = {};
	let submitted = false;

	// Keyed on the id, for the same reason as FacilityEditor: reacting to the
	// object and writing `values` inside would be a reactive cycle.
	let seededFor: string | null = organization?.id ?? null;
	$: if ((organization?.id ?? null) !== seededFor) {
		seededFor = organization?.id ?? null;
		values = organization ? fromOrganization(organization) : blankOrganization();
		errors = {};
		submitted = false;
	}

	// Create validates the full required set; update only what the PATCH
	// handler enforces, so a rename is not blocked by an untouched region
	// the server never asked for.
	$: mode = organization ? ('update' as const) : ('create' as const);
	$: liveErrors = validateOrganizationForm(values, mode);
	$: shownErrors = submitted ? liveErrors : {};

	export function submit() {
		submitted = true;
		if (!isOrganizationFormValid(values, mode)) return;
		onSubmit(values);
	}

	function handleSubmit(event: SubmitEvent) {
		event.preventDefault();
		submit();
	}
</script>

<form class="sigap-organization-editor" on:submit={handleSubmit} novalidate>
	<Field
		id="organization-name"
		label="Nama organisasi"
		required
		error={shownErrors.name ?? ''}
		let:controlId
		let:describedBy
		let:invalid
	>
		<Input
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			bind:value={values.name}
		/>
	</Field>

	<Field
		id="organization-region"
		label="Wilayah"
		required
		error={shownErrors.region ?? ''}
		helper="Pengelompokan wilayah bebas, misalnya Jawa Barat."
		let:controlId
		let:describedBy
		let:invalid
	>
		<Input
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			bind:value={values.region}
		/>
	</Field>

	{#if mode === 'update'}
		<div class="sigap-organization-editor__checkfield">
			<input
				type="checkbox"
				id="organization-is-active"
				bind:checked={values.is_active}
				class="sigap-organization-editor__checkfield-input"
				aria-describedby="organization-is-active-helper"
			/>
			<label class="sigap-organization-editor__checkfield-label" for="organization-is-active">
				Organisasi aktif
			</label>
		</div>
		<p class="sigap-organization-editor__helper" id="organization-is-active-helper">
			Organisasi nonaktif tetap tersimpan beserta fasilitasnya, tapi tidak lagi
			ditampilkan sebagai tujuan aktif. Tidak ada hapus organisasi.
		</p>
	{/if}

	{#if submitError}
		<p class="sigap-organization-editor__error" role="alert">{submitError}</p>
	{/if}

	{#if !hideActions}
		<div class="sigap-organization-editor__actions">
			<button
				type="button"
				class="sigap-organization-editor__cancel"
				style:border-radius={RADIUS.control}
				on:click={onCancel}
			>
				Batal
			</button>
			<button
				type="submit"
				class="sigap-organization-editor__submit"
				style:border-radius={RADIUS.control}
				disabled={busy}
			>
				{busy ? 'Menyimpan...' : 'Simpan'}
			</button>
		</div>
	{/if}
</form>

<style>
	.sigap-organization-editor {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	.sigap-organization-editor__error {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
	}

	.sigap-organization-editor__checkfield {
		display: flex;
		align-items: center;
		gap: var(--sigap-space-2);
		height: var(--sigap-control-admin-comfortable);
	}

	.sigap-organization-editor__checkfield-input {
		width: 16px;
		height: 16px;
		/* Native control colouring, so the checkbox matches the brand without a
		   hand-rolled box that would lose the platform's own states. */
		accent-color: var(--sigap-primary);
	}

	.sigap-organization-editor__checkfield-label {
		display: flex;
		align-items: center;
		align-self: stretch;
		font-size: var(--sigap-type-label);
		color: var(--sigap-foreground);
	}

	.sigap-organization-editor__checkfield-input:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-organization-editor__helper {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-muted);
	}

	.sigap-organization-editor__actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
		justify-content: flex-end;
	}

	.sigap-organization-editor__cancel,
	.sigap-organization-editor__submit {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		cursor: pointer;
	}

	.sigap-organization-editor__cancel {
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		/* A control boundary. */
		border: 1px solid var(--sigap-border);
	}

	.sigap-organization-editor__submit {
		color: var(--sigap-surface);
		background-color: var(--sigap-primary);
		border: 1px solid var(--sigap-primary);
	}

	.sigap-organization-editor__submit:disabled {
		background-color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-organization-editor__cancel:focus-visible,
	.sigap-organization-editor__submit:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
