<script lang="ts">
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Select from '$lib/ui/Select.svelte';
	import { DENSITY } from '$lib/ui/density';
	import { RADIUS } from '$lib/design/tokens';
	import {
		blankPractitioner,
		isPractitionerFormValid,
		validatePractitionerForm,
		type PractitionerFormErrors,
		type PractitionerFormValues
	} from './practitionerForm';
	import type { AdminPractitioner } from '$lib/api/types/api';

	/**
	 * P-12: the practitioner create/edit form.
	 *
	 * The fields are exactly the ones `CreatePractitioner` /
	 * `UpdatePractitioner` declare: facility (create only — re-parenting
	 * would silently move every schedule the practitioner is linked to),
	 * display name and role, plus the `is_active` toggle on update only
	 * (creation always starts active). There is no delete: deleting a
	 * practitioner would NULL every schedule and appointment naming
	 * them, destroying the "who practiced" fact the catalog exists to
	 * preserve — so no delete control is offered here either.
	 *
	 * The facility select is fed by the mutation OPTIONS endpoint, not
	 * by the practitioner list: it offers exactly the facilities the
	 * actor may manage at, so the form never offers a choice the server
	 * would refuse. On edit the facility is shown read-only text.
	 */
	export let practitioner: AdminPractitioner | null = null;
	export let facilities: { id: string; name: string }[] = [];
	export let facilitiesLoading: boolean = false;
	export let facilityName: string = '-';
	export let busy: boolean = false;
	export let submitError: string = '';
	export let onSubmit: (values: PractitionerFormValues) => void = () => {};
	export let onCancel: () => void = () => {};
	/**
	 * Hide the form's own action row. Same reason as FacilityEditor: the
	 * editor is mounted as the BODY of `AdminConfirmDialog`, which already
	 * renders a Batal/Simpan pair in its footer. Keeping both gives the
	 * operator two Save buttons and two Cancel buttons inside one modal.
	 */
	export let hideActions = false;

	/** Seeded from the row, so an edit starts from what the server holds. */
	function fromPractitioner(row: AdminPractitioner): PractitionerFormValues {
		return {
			facility_id: row.facility_id ?? '',
			display_name: row.display_name ?? '',
			role: row.role ?? '',
			is_active: row.is_active ?? true
		};
	}

	let values: PractitionerFormValues = practitioner
		? fromPractitioner(practitioner)
		: blankPractitioner();
	let errors: PractitionerFormErrors = {};
	let submitted = false;

	// Keyed on the id, for the same reason as FacilityEditor: reacting to the
	// object and writing `values` inside would be a reactive cycle.
	let seededFor: string | null = practitioner?.id ?? null;
	$: if ((practitioner?.id ?? null) !== seededFor) {
		seededFor = practitioner?.id ?? null;
		values = practitioner ? fromPractitioner(practitioner) : blankPractitioner();
		errors = {};
		submitted = false;
	}

	// Create validates the full required set; update only what the PATCH
	// handler enforces, so a rename is not blocked by an untouched role
	// the server never asked for.
	$: mode = practitioner ? ('update' as const) : ('create' as const);
	$: liveErrors = validatePractitionerForm(values, mode);
	$: shownErrors = submitted ? liveErrors : {};

	$: facilityOptions = facilities.map((facility) => ({ value: facility.id, label: facility.name }));

	export function submit() {
		submitted = true;
		if (!isPractitionerFormValid(values, mode)) return;
		onSubmit(values);
	}

	function handleSubmit(event: SubmitEvent) {
		event.preventDefault();
		submit();
	}
</script>

<form class="sigap-practitioner-editor" on:submit={handleSubmit} novalidate>
	{#if mode === 'create'}
		<Field
			id="practitioner-facility"
			label="Fasilitas"
			required
			error={shownErrors.facility_id ?? ''}
			helper={facilitiesLoading
				? 'Memuat fasilitas yang dapat Anda kelola…'
				: facilities.length === 0
					? 'Anda tidak dapat mengelola praktisi di fasilitas mana pun.'
					: 'Praktisi hanya dapat ditautkan ke jadwal di fasilitas ini.'}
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
	{:else}
		<p class="sigap-practitioner-editor__facility">
			<span class="sigap-practitioner-editor__facility-label">Fasilitas</span>
			<span>{facilityName}</span>
		</p>
	{/if}

	<Field
		id="practitioner-name"
		label="Nama praktisi"
		required
		error={shownErrors.display_name ?? ''}
		helper="Nama yang tampil di jadwal. Jangan isi data sensitif seperti NIK, nomor STR, alamat, atau telepon pribadi."
		let:controlId
		let:describedBy
		let:invalid
	>
		<Input
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			bind:value={values.display_name}
		/>
	</Field>

	<Field
		id="practitioner-role"
		label="Peran / spesialisasi"
		error={shownErrors.role ?? ''}
		helper="Opsional, misalnya Dokter Umum atau Bidan."
		let:controlId
		let:describedBy
		let:invalid
	>
		<Input
			id={controlId}
			{describedBy}
			{invalid}
			size={DENSITY.adminComfortable}
			bind:value={values.role}
		/>
	</Field>

	{#if mode === 'update'}
		<div class="sigap-practitioner-editor__checkfield">
			<input
				type="checkbox"
				id="practitioner-is-active"
				bind:checked={values.is_active}
				class="sigap-practitioner-editor__checkfield-input"
				aria-describedby="practitioner-is-active-helper"
			/>
			<label class="sigap-practitioner-editor__checkfield-label" for="practitioner-is-active">
				Praktisi aktif
			</label>
			<p id="practitioner-is-active-helper" class="sigap-practitioner-editor__checkfield-helper">
				Praktisi nonaktif tidak lagi ditawarkan di editor jadwal, tetapi namanya tetap
				tampil di jadwal yang pernah ia tangani.
			</p>
		</div>
	{/if}

	{#if submitError !== ''}
		<p class="sigap-practitioner-editor__error" role="alert">{submitError}</p>
	{/if}

	{#if !hideActions}
		<div class="sigap-practitioner-editor__actions">
			<button
				type="button"
				class="sigap-practitioner-editor__cancel"
				style:border-radius={RADIUS.control}
				disabled={busy}
				on:click={onCancel}
			>
				Batal
			</button>
			<button
				type="submit"
				class="sigap-practitioner-editor__submit"
				style:border-radius={RADIUS.control}
				disabled={busy}
			>
				{busy ? 'Menyimpan…' : practitioner ? 'Simpan perubahan' : 'Tambah praktisi'}
			</button>
		</div>
	{/if}
</form>
