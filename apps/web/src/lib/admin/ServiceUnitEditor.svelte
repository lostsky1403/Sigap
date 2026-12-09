<script lang="ts">
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Select from '$lib/ui/Select.svelte';
	import Textarea from '$lib/ui/Textarea.svelte';
	import { DENSITY } from '$lib/ui/density';
	import { RADIUS } from '$lib/design/tokens';
	import {
		blankServiceUnit,
		isServiceUnitFormValid,
		validateServiceUnitForm,
		type ServiceUnitFormErrors,
		type ServiceUnitFormValues
	} from './serviceUnitForm';

	/**
	 * D1: the service unit create form.
	 *
	 * There was no way to create a service unit from any admin page, so a
	 * facility with no units left the "Unit layanan" dropdown empty in both
	 * the schedule editor and the appointment form — and with no schedule
	 * there could be no appointment and no check-in code. The API already
	 * existed (`POST /api/v1/admin/service-units`, `schedule.manage` at
	 * the target facility); only the UI was missing.
	 *
	 * The facility select is fed by the mutation OPTIONS endpoint, not by
	 * the unit list: it offers exactly the facilities the actor may manage
	 * schedules at, so the form never offers a choice the server would
	 * refuse. That is the same permission `CreateServiceUnit` enforces
	 * (`schedule.manage` at the target facility), so the options list and
	 * the create permission cannot disagree.
	 *
	 * Create-only, and deliberately so: a new unit starts active (the
	 * schema defaults `is_active` to TRUE), so it is offered in the
	 * schedule and appointment dropdowns — and in public booking — the
	 * moment it is created. Renaming or deactivating a unit is a
	 * follow-up; this form does not pretend to do it.
	 */
	export let facilities: { id: string; name: string }[] = [];
	export let facilitiesLoading: boolean = false;
	export let busy: boolean = false;
	export let submitError: string = '';
	export let onSubmit: (values: ServiceUnitFormValues) => void = () => {};
	export let onCancel: () => void = () => {};
	/**
	 * Hide the form's own action row. Same reason as PractitionerEditor:
	 * the editor is mounted as the BODY of `AdminConfirmDialog`, which
	 * already renders a Batal/Simpan pair in its footer. Keeping both
	 * gives the operator two Save buttons and two Cancel buttons inside
	 * one modal.
	 */
	export let hideActions = false;

	let values: ServiceUnitFormValues = blankServiceUnit();
	let errors: ServiceUnitFormErrors = {};
	let submitted = false;

	/** Clears the form for the next unit. Called by the page when it opens the dialog. */
	export function reset() {
		values = blankServiceUnit();
		errors = {};
		submitted = false;
	}

	$: liveErrors = validateServiceUnitForm(values);
	$: shownErrors = submitted ? liveErrors : {};
	$: facilityOptions = facilities.map((facility) => ({ value: facility.id, label: facility.name }));

	export function submit() {
		submitted = true;
		if (!isServiceUnitFormValid(values)) return;
		onSubmit(values);
	}

	function handleSubmit(event: SubmitEvent) {
		event.preventDefault();
		submit();
	}
</script>

<form class="sigap-service-unit-editor" on:submit={handleSubmit} novalidate>
	<Field
		id="service-unit-facility"
		label="Fasilitas"
		required
		error={shownErrors.facility_id ?? ''}
		helper={facilitiesLoading
			? 'Memuat fasilitas yang dapat Anda kelola…'
			: facilities.length === 0
				? 'Anda tidak dapat mengelola unit layanan di fasilitas mana pun.'
				: 'Unit hanya dapat ditautkan ke jadwal di fasilitas ini.'}
		let:controlId
		let:describedBy
		let:invalid
	>
		<Select
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			options={facilityOptions}
			placeholder={facilitiesLoading ? 'Memuat fasilitas…' : 'Pilih fasilitas'}
			disabled={facilitiesLoading || facilities.length === 0}
			bind:value={values.facility_id}
		/>
	</Field>

	<Field
		id="service-unit-name"
		label="Nama unit layanan"
		required
		error={shownErrors.name ?? ''}
		helper="Nama yang tampil di pilihan unit layanan, misalnya Poli Umum."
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
		id="service-unit-code"
		label="Kode (opsional)"
		error={shownErrors.code ?? ''}
		helper="Singkatan operator, misalnya PU. Maksimal 20 karakter."
		let:controlId
		let:describedBy
		let:invalid
	>
		<Input
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			bind:value={values.code}
		/>
	</Field>

	<Field
		id="service-unit-description"
		label="Deskripsi (opsional)"
		error={shownErrors.description ?? ''}
		helper="Keterangan singkat tentang layanan unit ini."
		let:controlId
		let:describedBy
		let:invalid
	>
		<Textarea
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			rows={3}
			bind:value={values.description}
		/>
	</Field>

	<p class="sigap-service-unit-editor__note" role="note">
		Unit baru langsung aktif dan muncul di pilihan unit layanan pada editor jadwal dan janji
		temu, serta di booking publik.
	</p>

	{#if submitError !== ''}
		<p class="sigap-service-unit-editor__error" role="alert">{submitError}</p>
	{/if}

	{#if !hideActions}
		<div class="sigap-service-unit-editor__actions">
			<button
				type="button"
				class="sigap-service-unit-editor__cancel"
				style:border-radius={RADIUS.control}
				disabled={busy}
				on:click={onCancel}
			>
				Batal
			</button>
			<button
				type="submit"
				class="sigap-service-unit-editor__submit"
				style:border-radius={RADIUS.control}
				disabled={busy}
			>
				{busy ? 'Menyimpan…' : 'Tambah unit layanan'}
			</button>
		</div>
	{/if}
</form>

<style>
	.sigap-service-unit-editor {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	.sigap-service-unit-editor__note {
		margin: 0;
		padding: var(--sigap-space-2) var(--sigap-space-3);
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
		background-color: var(--sigap-canvas);
		/* A decorative accent on a note, never a control boundary. */
		border-left: 3px solid var(--sigap-border-subtle);
	}

	.sigap-service-unit-editor__error {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
	}

	.sigap-service-unit-editor__actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
		justify-content: flex-end;
	}

	.sigap-service-unit-editor__cancel,
	.sigap-service-unit-editor__submit {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		cursor: pointer;
	}

	.sigap-service-unit-editor__cancel {
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		/* A control boundary. */
		border: 1px solid var(--sigap-border);
	}

	.sigap-service-unit-editor__submit {
		color: var(--sigap-surface);
		background-color: var(--sigap-primary);
		border: 1px solid var(--sigap-primary);
	}

	.sigap-service-unit-editor__submit:disabled {
		background-color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-service-unit-editor__cancel:focus-visible,
	.sigap-service-unit-editor__submit:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
