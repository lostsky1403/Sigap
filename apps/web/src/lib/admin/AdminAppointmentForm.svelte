<script lang="ts">
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Select from '$lib/ui/Select.svelte';
	import Textarea from '$lib/ui/Textarea.svelte';
	import { DENSITY } from '$lib/ui/density';
	import { RADIUS } from '$lib/design/tokens';
	import { listPublicSchedules } from '$lib/api/endpoints/public';
	import { isAbort, type ApiError } from '$lib/api/errors';
	import {
		blankAppointmentForm,
		isAppointmentFormValid,
		toAppointmentRequest,
		validateAppointmentForm,
		type AppointmentFormValues
	} from './appointmentForm';
	import type {
		AdminAppointmentInput,
		AppointmentMutationOptions,
		PublicScheduleSlot
	} from '$lib/api/types/api';
	import { formatClockTime } from '$lib/domain/format';

	/**
	 * P-19: the appointment creation form.
	 *
	 * THE OPTIONS ARE THE SERVER'S ANSWER, AND THE ONLY ONE THAT COUNTS.
	 *
	 * The facility list comes from `AppointmentMutationOptions`, not from
	 * the appointment read table. Those two look similar and are not: the
	 * read table is filtered by `appointment.read`, which an operator can
	 * hold at a facility without being able to change anything there.
	 * Deriving editable facilities from it would offer exactly the wrong
	 * set — most visibly for the mixed actor, who may READ facility A and
	 * may only MANAGE facility B. Offering A would produce a form that
	 * submits and is then refused with a 403, which is the worst possible
	 * outcome: the operator filled in a form the system invited them to
	 * fill in.
	 *
	 * There is deliberately no fallback to the read list. If the options
	 * call fails, the editor shows the failure; it does not substitute a
	 * guess.
	 *
	 * THE SLOT LIST IS THE PUBLIC AVAILABILITY ANSWER.
	 *
	 * Slots come from the same public availability endpoint the citizen
	 * booking page uses, so the operator sees the same remaining capacity
	 * the citizen would: a full slot is offered as a disabled option
	 * ("Penuh"), never hidden, and a day with no schedule at all says so
	 * plainly instead of presenting an empty select.
	 *
	 * THE CONSENT BOX IS AN ATTESTATION, NOT A CLICK-THROUGH.
	 *
	 * The patient is not in front of this screen. The operator took their
	 * consent in person or on the phone, and ticking the box records that
	 * fact against text version v1 — the same text the citizen ticks for
	 * themselves. A saved draft must never come back pre-ticked, and this
	 * form keeps no draft at all.
	 */
	export let options: AppointmentMutationOptions | null = null;
	export let optionsLoading: boolean = false;
	export let optionsError: string = '';
	export let busy: boolean = false;
	export let submitError: string = '';
	export let onSubmit: (body: AdminAppointmentInput) => void = () => {};
	export let onCancel: () => void = () => {};
	/**
	 * Hide the form's own action row.
	 *
	 * Same reason as `ScheduleEditor.hideActions`: this form is mounted
	 * inside `AdminConfirmDialog`, which supplies its own Simpan/Batal
	 * pair in the footer. The footer confirm calls this component's
	 * `submit()` through `bind:this`, so validation still runs on the
	 * single remaining path.
	 */
	export let hideActions = false;

	let values: AppointmentFormValues = blankAppointmentForm();
	let submitted = false;

	/** Today in the device's local zone, the earliest bookable date. */
	const minSlotDate = (() => {
		const now = new Date();
		const pad = (n: number) => String(n).padStart(2, '0');
		return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
	})();

	/** Clears the form for the next appointment. Called by the page when it opens the dialog. */
	export function reset() {
		values = blankAppointmentForm();
		submitted = false;
		slots = [];
		slotsState = 'idle';
		slotsError = null;
	}

	$: facilityOptions =
		options?.facilities.map((facility) => ({ value: facility.id, label: facility.name })) ??
		[];
	$: selectedFacility = options?.facilities.find(
		(facility) => facility.id === values.facility_id
	);
	$: unitOptions =
		selectedFacility?.service_units.map((unit) => ({ value: unit.id, label: unit.name })) ??
		[];

	/* ---------------- slots (public availability) ---------------- */

	let slots: PublicScheduleSlot[] = [];
	let slotsState: 'idle' | 'loading' | 'ready' | 'error' = 'idle';
	let slotsError: ApiError | null = null;
	let slotRequestId = 0;

	/** One select value per slot: schedule + start, because two schedules can share a clock time. */
	function slotValue(slot: PublicScheduleSlot): string {
		return `${slot.schedule_id}|${slot.start_time}`;
	}

	function slotLabel(slot: PublicScheduleSlot): string {
		const time = `${formatClockTime(slot.start_time)}–${formatClockTime(slot.end_time)}`;
		return slot.available ? `${time} · tersisa ${slot.remaining}` : `${time} · Penuh`;
	}

	$: slotOptions = slots.map((slot) => ({
		value: slotValue(slot),
		label: slotLabel(slot),
		disabled: !slot.available
	}));

	/** The selected slot, as its schedule id + start time. */
	$: selectedSlotValue = values.schedule_id
		? `${values.schedule_id}|${values.slot_start}`
		: '';

	async function loadSlots(forFacilityId: string, forServiceUnitId: string, forDate: string) {
		const id = ++slotRequestId;
		if (!forFacilityId || !forServiceUnitId || !forDate) {
			slots = [];
			slotsState = 'idle';
			return;
		}
		slotsState = 'loading';
		slotsError = null;
		const outcome = await listPublicSchedules(forFacilityId, forServiceUnitId, forDate);
		if (id !== slotRequestId) return;
		if (outcome.ok) {
			slots = outcome.data.slots;
			slotsState = 'ready';
			slotsError = null;
		} else if (!isAbort(outcome.error)) {
			slots = [];
			slotsState = 'error';
			slotsError = outcome.error;
		}
	}

	$: if (values.facility_id && values.service_unit_id && values.slot_date) {
		void loadSlots(values.facility_id, values.service_unit_id, values.slot_date);
	}
	$: if (!values.facility_id || !values.service_unit_id || !values.slot_date) {
		slotRequestId += 1;
		slots = [];
		slotsState = 'idle';
	}

	function onFacilityChanged() {
		values = { ...values, service_unit_id: '', schedule_id: '', slot_start: '' };
	}

	function onSlotDateChanged() {
		values = { ...values, schedule_id: '', slot_start: '' };
	}

	function onSlotSelected(event: Event) {
		const value = (event.currentTarget as HTMLSelectElement | null)?.value ?? '';
		const [scheduleId, start] = value.split('|');
		values = { ...values, schedule_id: scheduleId ?? '', slot_start: start ?? '' };
	}

	/* ---------------- validation + submit ---------------- */

	$: liveErrors = validateAppointmentForm(values);
	$: shownErrors = submitted ? liveErrors : {};

	export function submit() {
		submitted = true;
		if (!isAppointmentFormValid(values)) return;
		onSubmit(toAppointmentRequest(values));
	}

	function handleSubmit(event: SubmitEvent) {
		event.preventDefault();
		submit();
	}
</script>

<form class="sigap-appointment-editor" on:submit={handleSubmit} novalidate>
	{#if optionsLoading}
		<p class="sigap-appointment-editor__loading" role="status">Memuat pilihan fasilitas…</p>
	{:else if optionsError}
		<p class="sigap-appointment-editor__error" role="alert">{optionsError}</p>
	{:else if options && options.facilities.length === 0}
		<p class="sigap-appointment-editor__empty" role="status">
			Anda tidak memegang izin membuat janji temu di fasilitas mana pun. Minta
			admin menambahkan izin tersebut bila Anda seharusnya bisa membuat janji temu.
		</p>
	{:else}
		<Field
			id="appointment-facility"
			label="Fasilitas"
			required
			error={shownErrors.facility_id ?? ''}
			helper="Hanya fasilitas tempat Anda berhak membuat janji temu."
			let:controlId
			let:describedBy
			let:invalid
		>
			<Select
				id={controlId}
				{describedBy}
				{invalid}
				size={DENSITY.adminComfortable}
				bind:value={values.facility_id}
				on:change={onFacilityChanged}
				options={facilityOptions}
				placeholder="Pilih fasilitas..."
				required
			/>
		</Field>

		<Field
			id="appointment-service-unit"
			label="Unit layanan"
			required
			error={shownErrors.service_unit_id ?? ''}
			helper={!values.facility_id
				? 'Pilih fasilitas terlebih dahulu.'
				: !optionsLoading && unitOptions.length === 0
					? 'Fasilitas ini belum memiliki unit layanan aktif. Buat unit layanan dari halaman Jadwal.'
					: ''}
			let:controlId
			let:describedBy
			let:invalid
		>
			<Select
				id={controlId}
				{describedBy}
				{invalid}
				size={DENSITY.adminComfortable}
				bind:value={values.service_unit_id}
				options={unitOptions}
				placeholder={values.facility_id ? 'Pilih unit layanan...' : 'Pilih fasilitas dulu'}
				required
				disabled={!values.facility_id}
			/>
		</Field>

		<Field
			id="appointment-slot-date"
			label="Tanggal kunjungan"
			required
			error={shownErrors.slot_date ?? ''}
			helper="Pilih tanggal, lalu pilih jam yang tersedia."
			let:controlId
			let:describedBy
			let:invalid
		>
			<input
				id={controlId}
				class="sigap-appointment-editor__control"
				type="date"
				min={minSlotDate}
				required
				aria-invalid={invalid ? 'true' : 'false'}
				aria-describedby={describedBy || undefined}
				bind:value={values.slot_date}
				on:change={onSlotDateChanged}
			/>
		</Field>

		<Field
			id="appointment-slot"
			label="Jam kunjungan"
			required
			error={shownErrors.slot_start ?? ''}
			helper={slotsState === 'ready' && slots.length === 0
				? 'Tidak ada jadwal pada tanggal ini. Pilih tanggal lain.'
				: ''}
			let:controlId
			let:describedBy
			let:invalid
		>
			{#if slotsState === 'loading'}
				<p class="sigap-appointment-editor__loading" role="status">Memuat jam yang tersedia…</p>
			{:else if slotsState === 'error'}
				<p class="sigap-appointment-editor__error" role="alert">
					Gagal memuat jam yang tersedia. Coba lagi.
				</p>
			{:else}
				<Select
					id={controlId}
					{describedBy}
					{invalid}
					size={DENSITY.adminComfortable}
					value={selectedSlotValue}
					on:change={onSlotSelected}
					options={slotOptions}
					placeholder={slots.length === 0 ? 'Pilih tanggal dulu' : 'Pilih jam...'}
					required
					disabled={slots.length === 0}
				/>
			{/if}
		</Field>

		<Field
			id="appointment-patient-name"
			label="Nama pasien"
			required
			error={shownErrors.patient_display_name ?? ''}
			let:controlId
			let:describedBy
			let:invalid
		>
			<Input
				id={controlId}
				{describedBy}
				{invalid}
				size={DENSITY.adminComfortable}
				autocomplete="name"
				bind:value={values.patient_display_name}
				required
			/>
		</Field>

		<Field
			id="appointment-patient-phone"
			label="Nomor HP pasien"
			required
			error={shownErrors.patient_phone ?? ''}
			helper="Nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890."
			let:controlId
			let:describedBy
			let:invalid
		>
			<Input
				id={controlId}
				{describedBy}
				{invalid}
				size={DENSITY.adminComfortable}
				type="tel"
				inputmode="tel"
				autocomplete="tel"
				bind:value={values.patient_phone}
				required
			/>
		</Field>

		<Field
			id="appointment-notes"
			label="Catatan (opsional)"
			error=""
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
				bind:value={values.notes}
			/>
		</Field>

		<div class="sigap-appointment-editor__consent">
			<label
				class="sigap-appointment-editor__consent-label"
				for="appointment-consent"
			>
				<input
					id="appointment-consent"
					type="checkbox"
					bind:checked={values.consent_given}
					aria-invalid={shownErrors.consent_given ? 'true' : 'false'}
					aria-describedby={shownErrors.consent_given
						? 'appointment-consent-error'
						: 'appointment-consent-helper'}
				/>
				<span>
					Pasien sudah menyetujui data nama dan nomor teleponnya dipakai untuk
					membuat janji temu ini, mengatur antrean, dan mengirim pengingat
					kunjungan. Persetujuan ini saya ambil langsung dari pasien (di tempat
					atau via telepon).
				</span>
			</label>
			<p id="appointment-consent-helper" class="sigap-appointment-editor__consent-helper">
				Persetujuan ini dicatat (versi v1) dan pasien bisa menariknya kapan saja
				dari halaman status janji.
			</p>
			{#if shownErrors.consent_given}
				<p
					id="appointment-consent-error"
					class="sigap-appointment-editor__consent-error"
					role="alert"
				>
					{shownErrors.consent_given}
				</p>
			{/if}
		</div>
	{/if}

	{#if submitError}
		<p class="sigap-appointment-editor__error" role="alert">{submitError}</p>
	{/if}

	{#if !hideActions}
		<div class="sigap-appointment-editor__actions">
			<button
				class="sigap-appointment-editor__button sigap-appointment-editor__button--primary"
				type="submit"
				disabled={busy}
			>
				{busy ? 'Menyimpan...' : 'Simpan janji temu'}
			</button>
			<button
				class="sigap-appointment-editor__button"
				type="button"
				disabled={busy}
				on:click={onCancel}
			>
				Batal
			</button>
		</div>
	{/if}
</form>

<style>
	.sigap-appointment-editor {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	.sigap-appointment-editor__control {
		width: 100%;
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-3);
		border: 1px solid var(--sigap-border);
		border-radius: var(--sigap-radius-control);
		background: var(--sigap-surface);
		color: var(--sigap-foreground);
		font: inherit;
	}

	.sigap-appointment-editor__loading,
	.sigap-appointment-editor__empty {
		margin: 0;
		color: var(--sigap-muted);
	}

	.sigap-appointment-editor__error {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
	}

	.sigap-appointment-editor__consent-label {
		display: flex;
		gap: var(--sigap-space-2);
		align-items: flex-start;
		cursor: pointer;
	}

	.sigap-appointment-editor__consent-label input {
		flex-shrink: 0;
		width: 1.125rem;
		height: 1.125rem;
		margin-top: 0.125rem;
	}

	.sigap-appointment-editor__consent-helper {
		margin: var(--sigap-space-1) 0 0 1.625rem;
		color: var(--sigap-muted);
		font-size: var(--sigap-type-label);
	}

	.sigap-appointment-editor__consent-error {
		margin: var(--sigap-space-1) 0 0 1.625rem;
		color: var(--sigap-danger);
	}

	.sigap-appointment-editor__actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
		justify-content: flex-end;
	}

	.sigap-appointment-editor__button {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		cursor: pointer;
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
		border-radius: var(--sigap-radius-control);
	}

	.sigap-appointment-editor__button--primary {
		color: var(--sigap-surface);
		background-color: var(--sigap-primary);
		border: 1px solid var(--sigap-primary);
	}

	.sigap-appointment-editor__button:disabled {
		background-color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-appointment-editor__button:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
