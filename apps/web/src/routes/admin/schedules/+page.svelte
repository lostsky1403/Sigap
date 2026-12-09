<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import AdminToolbar from '$lib/admin/AdminToolbar.svelte';
	import FacilityFilter from '$lib/admin/FacilityFilter.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import AdminStatusBadge, { activeStateIcon } from '$lib/admin/AdminStatusBadge.svelte';
	import ForbiddenPanel from '$lib/ui/ForbiddenPanel.svelte';
	import ScheduleEditor from '$lib/admin/ScheduleEditor.svelte';
	import ServiceUnitEditor from '$lib/admin/ServiceUnitEditor.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import {
		createSchedule,
		createServiceUnit,
		getScheduleMutationOptions,
		listFacilities,
		listPractitioners,
		listSchedules,
		listServiceUnits,
		updateSchedule
	} from '$lib/api/endpoints/admin';
	import { indexBy, facilityName, practitionerName, serviceUnitName } from '$lib/domain/joins';
	import { formatClockTime, formatDate } from '$lib/domain/format';
	import { isEmptyScope, ORDINARY_EMPTY_DESCRIPTION } from '$lib/admin/readState';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { mutationFailure } from '$lib/admin/mutationFailure';
	import { announce } from '$lib/admin/announcer';
	import { pushToast } from '$lib/admin/toastStore';
	import { toScheduleRequest } from '$lib/admin/scheduleForm';
	import {
		toServiceUnitCreateRequest,
		type ServiceUnitFormValues
	} from '$lib/admin/serviceUnitForm';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';
	import type {
		AdminFacility,
		AdminPractitioner,
		AdminSchedule,
		AdminServiceUnit,
		ScheduleMutationOptions
	} from '$lib/api/types/api';

	/**
	 * T-3B4-06: the schedule read table.
	 *
	 * READ-ONLY, and the reason is a security requirement rather than a scoping
	 * convenience.
	 *
	 * The pre-3B4 page had a create/edit dialog with a free-text "ID Dokter"
	 * field. That is the exact thing the phase forbids: there was no
	 * practitioner catalog in the API to validate the id against, no
	 * practitioner name to resolve it to, and a schedule whose practitioner
	 * is a typed-in string is a record the system cannot reason about.
	 *
	 * P-12 adds the catalog, so the practitioner column below is a NAME
	 * resolved through the same join helpers as facility and service — a
	 * reference that is null, missing, or out of scope renders as "-",
	 * never a raw UUID and never an invented name.
	 */
	let schedules: AdminSchedule[] = [];
	let facilities: AdminFacility[] = [];
	let units: AdminServiceUnit[] = [];
	let practitioners: AdminPractitioner[] = [];
	let practitionersLoading = true;
	let loading = true;
	let error: ApiError | null = null;
	/*
		Separate from `loading`: `loading` drives `AdminReadState`, which replaces
		the table with a loading panel. That is right for a first read and wrong
		for a refresh, where the operator asked for fresh data and should keep
		reading the rows they already have.
	*/
	let refreshing = false;
	/** When the rows on screen were last confirmed by the server. */
	let loadedAt: Date | null = null;
	let facilitiesLoaded = false;
	let facilityFilter = '';
	let activeOnly = false;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	onDestroy(() => unsubscribeSession?.());

	/**
	 * No `manageDenied` flag, and its absence is deliberate.
	 *
	 * The pre-3B4 page decided whether to offer schedule editing from a
	 * client-side guess. That guess had to be wrong: there is no `schedule.manage`
	 * fact in this client — no permission list, no role, no facility scope, only
	 * `hasSession` — so any check would have been inference from an email address
	 * or a token claim, which is exactly what the Phase 3B0 authorization model
	 * forbids.
	 *
	 * Worse, the obvious implementation was subtly incorrect. A 403 on the READ
	 * list means "you may not read schedules"; it says nothing about whether you
	 * may change them. Treating one as evidence of the other would refuse an
	 * editor to an operator who may legitimately hold `schedule.manage`.
	 *
	 * So this phase ships no editor and asserts no permission it cannot verify.
	 * Phase 3B5 owns the editor, and the only honest way to decide whether to
	 * show it is for the server to say so — not for the client to reason about a
	 * status code.
	 */

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		const [scheduleResult, facilityResult, unitResult, practitionerResult] = await Promise.all([
			listSchedules(),
			listFacilities(),
			listServiceUnits(),
			listPractitioners()
		]);

		// The affordance read is issued alongside the three, not after them: it
		// answers a different question and nothing waits on its result, so
		// sequencing it would delay the editor's availability for no reason.
		loadMutationOptions();

		if (scheduleResult.ok) {
			schedules = scheduleResult.data;
			// Stamped here as well as in `reloadSchedules`. The initial read is a
			// real read, so the header must state its time immediately; leaving
			// the stamp to the reload alone meant "Diperbarui" was absent until
			// the operator pressed Perbarui, which reads as a page that never
			// loaded even though the rows are on screen.
			loadedAt = new Date();
		} else {
			error = scheduleResult.error;
		}
		if (facilityResult.ok) {
			facilities = facilityResult.data;
			facilitiesLoaded = true;
		}
		if (unitResult.ok) {
			units = unitResult.data;
		}
		if (practitionerResult.ok) {
			practitioners = practitionerResult.data;
		}
		practitionersLoading = false;
		loading = false;
	});

	$: facilityIndex = indexBy(facilities, (facility) => facility.id);
	$: unitIndex = indexBy(units, (unit) => unit.id);
	$: practitionerIndex = indexBy(practitioners, (practitioner) => practitioner.id);

	$: filtered = schedules.filter((schedule) => {
		if (facilityFilter && schedule.facility_id !== facilityFilter) return false;
		if (activeOnly && !schedule.is_active) return false;
		return true;
	});

	/**
	 * A schedule's service unit. The join is best-effort by design: the frozen
	 * reference itself renders "-" here and states that the schedule data carries
	 * only the unit code, so a "-" is a truthful rendering rather than a gap.
	 */
	function serviceLabel(schedule: AdminSchedule): string {
		return serviceUnitName(unitIndex, schedule.service_unit_id);
	}

	/**
	 * The practitioner's name, or "-" when the schedule names no one or
	 * the person is out of scope. The zero-UUID sentinel the Go list uses
	 * for a NULL practitioner is not in the index, so it lands on "-"
	 * here too.
	 */
	function practitionerLabel(schedule: AdminSchedule): string {
		return practitionerName(practitionerIndex, schedule.practitioner_id);
	}

	/* ------------------------- T-3B5-03 mutations ------------------------- */

	/**
	 * The mutation affordance, straight from the server.
	 *
	 * `null` means "not yet known", which is different from "known to be empty"
	 * and must not collapse into it. A 200 with `facilities: []` is an
	 * authoritative "you may manage schedules nowhere", and it is a success — so
	 * it must not be rendered as a failed load, which would offer a retry button
	 * for a request that will never succeed differently.
	 */
	let mutationOptions: ScheduleMutationOptions | null = null;
	let optionsLoading = true;
	let optionsError: ApiError | null = null;

	/** The schedule being created (null target) or edited. */
	let editing: AdminSchedule | null = null;
	let editorOpen = false;
	let saving = false;
	let saveError = '';

	/**
	 * The editor instance, so the dialog's confirm button can ask it to submit.
	 *
	 * Typed as the component's own shape rather than `any`: `bind:this` on a
	 * Svelte component gives the instance, and the method it exposes is the one
	 * that runs validation first.
	 */
	let editorRef: { submit: () => void } | null = null;

	/**
	 * §5's two states, and they are genuinely different questions.
	 *
	 *  - Zero authorized facility SCOPE (the read list is empty) means the actor
	 *    can see nothing here at all. That is the pre-existing class-1 empty
	 *    state, already rendered by `AdminReadState`, and it is not a capability
	 *    message: the actor is simply out of scope.
	 *
	 *  - Readable facilities exist but `options.facilities` is empty means the
	 *    actor may READ schedules yet may not CHANGE them. That is a capability
	 *    refusal, and `ForbiddenPanel` is the right rendering for it.
	 *
	 * Conflating them would either show "you may not manage schedules" to someone
	 * who simply has no facilities, or hide a real capability refusal behind an
	 * ordinary empty list.
	 */
	$: scopeEmpty = facilitiesLoaded && isEmptyScope(facilities);
	$: capabilityDenied = !optionsLoading && !scopeEmpty && (mutationOptions?.facilities.length ?? 0) === 0;
	$: editorAvailable = !optionsLoading && (mutationOptions?.facilities.length ?? 0) > 0;

	/** The re-read after a successful mutation, preserving the operator's filters. */
	async function reloadSchedules() {
		const result = await listSchedules();
		if (result.ok) {
			schedules = result.data;
			error = null;
			// Stamped only on success: a failed read leaves the previous time
			// standing, because the previous rows are still what is on screen.
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;
	}

	/**
	 * The header's `Perbarui`. Re-reads without blanking the table.
	 *
	 * It cannot call `reloadSchedules` directly: that sets `loading`, which
	 * swaps the table for a loading panel, so the rows would disappear under the
	 * operator's cursor every time they asked for fresh data.
	 */
	async function refreshSchedules() {
		refreshing = true;
		try {
			await reloadSchedules();
		} finally {
			refreshing = false;
		}
	}

	async function loadMutationOptions() {
		optionsLoading = true;
		optionsError = null;
		const result = await getScheduleMutationOptions();
		if (result.ok) {
			mutationOptions = result.data;
		} else {
			// A failed affordance read must NOT fall back to the read list. Doing
			// so is the exact regression §5 forbids: the operator would be offered
			// facilities they cannot manage, and the mutation would be refused
			// with a 403 after they had filled in the form.
			mutationOptions = null;
			optionsError = result.error;
		}
		optionsLoading = false;
	}

	function openCreate() {
		editing = null;
		saveError = '';
		editorOpen = true;
	}

	function openEdit(schedule: AdminSchedule) {
		editing = schedule;
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		editing = null;
		saveError = '';
	}

	/**
	 * Submit. The body comes from `toScheduleRequest`, built by the editor
	 * from the offered catalog: a chosen practitioner travels as
	 * `practitioner_id`, and a schedule with no practitioner carries no
	 * such key on create (or "" on update, to unlink). The request-body
	 * test asserts the serialized JSON follows those rules.
	 */
	async function handleSubmit(
		body: ReturnType<typeof toScheduleRequest>,
		id: string | null
	) {
		saving = true;
		saveError = '';

		const outcome = await runAdminMutation(
			() => (id === null ? createSchedule(body) : updateSchedule(id, body)),
			{
				subject: '',
				fromLabel: '',
				toLabel: id === null ? 'jadwal baru' : 'jadwal diperbarui',
				noun: 'Jadwal',
				reload: reloadSchedules
			},
			hasSession
		);

		saving = false;

		if (outcome.ok) {
			closeEditor();
			return;
		}

		// The dialog stays open with the operator's input intact. Closing it
		// would discard everything they typed because one field was refused.
		if (outcome.failure) {
			saveError = outcome.failure.message;
		}
	}

	/* ------------------------- D1: service units -------------------------- */

	/**
	 * The service unit being created. There is no edit: a unit is created
	 * active and renaming or deactivating one is a follow-up, not this fix.
	 *
	 * The create button lives on THIS page, not in a ninth sidebar
	 * destination — the admin nav is frozen at eight entries, and the
	 * unit is a prerequisite of the schedule, so the entry point sits
	 * beside "Jadwal baru". The facility list comes from the same
	 * mutation options as the schedule editor, because creating a unit
	 * needs exactly the permission the options already prove:
	 * `schedule.manage` at that facility.
	 */
	let unitEditorOpen = false;
	let unitSaving = false;
	let unitSaveError = '';
	let unitEditorRef: { reset: () => void; submit: () => void } | null = null;

	function openUnitCreate() {
		unitEditorRef?.reset();
		unitSaveError = '';
		unitEditorOpen = true;
	}

	function closeUnitEditor() {
		unitEditorOpen = false;
		unitSaveError = '';
	}

	/** Re-reads the unit list so the table's service column can name the new unit. */
	async function reloadUnits() {
		const result = await listServiceUnits();
		if (result.ok) {
			units = result.data;
		}
	}

	/**
	 * Create. This does NOT go through runAdminMutation: that helper's
	 * success wording is a status transition ("dipindahkan dari ... ke
	 * ..."), and a creation is not one — the appointments page makes
	 * the same choice for its create for the same reason.
	 *
	 * The options are re-read BEFORE the success is announced, so the
	 * new unit is already in the schedule editor's dropdown when the
	 * operator is told it exists. A failure keeps the form open with
	 * the server's own wording — the operator's typed values survive a
	 * rejection.
	 */
	async function handleUnitSubmit(values: ServiceUnitFormValues) {
		unitSaving = true;
		unitSaveError = '';
		const result = await createServiceUnit(
			values.facility_id,
			toServiceUnitCreateRequest(values)
		);
		unitSaving = false;
		if (!result.ok) {
			unitSaveError = mutationFailure(result.error, hasSession).message;
			return;
		}
		await loadMutationOptions();
		await reloadUnits();
		const facilityLabel =
			mutationOptions?.facilities.find((facility) => facility.id === values.facility_id)
				?.name ?? '';
		announce(
			`Unit layanan ${values.name.trim()} dibuat${facilityLabel ? ` di ${facilityLabel}` : ''}. Unit sudah aktif dan dapat dipilih saat membuat jadwal.`
		);
		pushToast(
			`Unit layanan ${values.name.trim()} dibuat dan sudah dapat dipilih saat membuat jadwal.`,
			{ title: 'Unit layanan dibuat' }
		);
		unitEditorOpen = false;
	}
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Jadwal"
		subtitle="Jadwal praktik dalam lingkup akses Anda. Pilihan fasilitas pada editor berasal dari server."
	>
		<svelte:fragment slot="aside">
			<AdminFreshness {loadedAt} refreshing={refreshing} onRefresh={() => void refreshSchedules()} />
		</svelte:fragment>
	</AdminPageHeader>

	<!--
		THE EDITOR ENTRY POINT, gated on a server-provided affordance.

		`optionsLoading` disables the button rather than hiding it, so the control
		does not appear and disappear as the page settles. A hidden-until-ready
		button shifts everything below it, which on a dense admin table means the
		operator's eye lands on a different row than the one they were reading.

		The button is NOT rendered when the affordance read FAILED, only when it
		succeeded with an empty list — those are different states and the failure
		one is reported below.

		D1: "Unit layanan baru" sits beside "Jadwal baru" under the same gate.
		A schedule cannot be built without a unit, and before D1 there was no
		way to create one anywhere — so the prerequisite is offered where it
		is needed, not in a ninth sidebar destination (the nav is frozen at
		eight).
	-->
	{#if editorAvailable || optionsLoading}
		<div class="sigap-admin-actions">
			<button
				type="button"
				class="sigap-admin-actions__primary"
				style:border-radius={RADIUS.control}
				disabled={optionsLoading}
				on:click={openCreate}
			>
				{optionsLoading ? 'Memuat...' : 'Jadwal baru'}
			</button>
			<button
				type="button"
				class="sigap-admin-actions__secondary"
				style:border-radius={RADIUS.control}
				disabled={optionsLoading}
				on:click={openUnitCreate}
			>
				{optionsLoading ? 'Memuat...' : 'Unit layanan baru'}
			</button>
		</div>
	{/if}

	<!--
		THE CAPABILITY REFUSAL.

		Readable facilities exist but none are manageable, which is a different
		claim from "you have no facilities" (that is the class-1 empty state
		below). The panel does not name schedule.manage, the actor's role, or
		their scope: the server decided what to say, and it says less on purpose.
	-->
	{#if capabilityDenied}
		<ForbiddenPanel
			title="Tidak dapat mengelola jadwal"
			description="Anda dapat melihat jadwal pada fasilitas dalam lingkup akses Anda, tetapi tidak dapat menambah atau mengubahnya. Hubungi administrator bila Anda merasa ini keliru."
		/>
	{/if}

	<!--
		A failed affordance read. Deliberately NOT a ForbiddenPanel: the request
		did not succeed, so we do not know what the actor may do, and telling them
		"access denied" would be asserting something we never established. Nor
		does it fall back to the read list.
	-->
	{#if optionsError}
		<p class="sigap-admin-inline-error" role="alert">
			Daftar fasilitas yang dapat dikelola tidak dapat dimuat. Jadwal tetap dapat dibaca, tetapi
			penambahan dan perubahan tidak tersedia.
		</p>
	{/if}

	<AdminToolbar
		note="Pilihan fasilitas memantulkan fasilitas yang ada dalam data yang sudah dimuat. Nama unit layanan ditampilkan hanya bila unitnya dikenal; selain itu tampil sebagai “-”."
	>
		<FacilityFilter
			{facilities}
			selected={facilityFilter}
			visible={filtered.length}
			total={schedules.length}
			onSelect={(value) => (facilityFilter = value)}
		/>

		<div class="sigap-admin-checkfield">
			<input
				type="checkbox"
				id="schedule-active-only"
				bind:checked={activeOnly}
				class="sigap-admin-checkfield__input"
			/>
			<label class="sigap-admin-checkfield__label" for="schedule-active-only">
				Hanya jadwal aktif
			</label>
		</div>
	</AdminToolbar>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={schedules.length}
		scopeEmpty={facilitiesLoaded && isEmptyScope(facilities)}
		emptyTitle="Belum ada jadwal"
		emptyDescription={ORDINARY_EMPTY_DESCRIPTION}
		onRetry={() => void reloadSchedules()}
	>
		{#if filtered.length === 0}
			<div class="sigap-admin-nomatch" style:border-radius={RADIUS.panel} role="status">
				<p class="sigap-admin-nomatch__title">Tidak ada jadwal yang cocok</p>
				<p class="sigap-admin-nomatch__body">Ubah atau hapus filter Anda.</p>
				<button
					type="button"
					class="sigap-admin-nomatch__reset"
					style:border-radius={RADIUS.control}
					on:click={() => {
						facilityFilter = '';
						activeOnly = false;
					}}
				>
					Hapus filter
				</button>
			</div>
		{:else}
			<DataTable
				caption="Jadwal praktik dalam lingkup akses"
				columns={[
					{ label: 'Tanggal' },
					{ label: 'Waktu' },
					{ label: 'Fasilitas', secondary: true },
					{ label: 'Layanan', secondary: true },
					{ label: 'Praktisi', secondary: true },
					{ label: 'Slot' },
					{ label: 'Kapasitas' },
					{ label: 'Status' },
					{ label: 'Aksi' }
				]}
			>
				{#each filtered as schedule (schedule.id)}
					<tr>
						<td class="sigap-schedule-row__date">{formatDate(schedule.schedule_date)}</td>
						<td class="sigap-schedule-row__time">
							{formatClockTime(schedule.start_time)}–{formatClockTime(schedule.end_time)}
						</td>
						<td class="sigap-table-col-secondary">
							{facilityName(facilityIndex, schedule.facility_id)}
						</td>
						<td class="sigap-table-col-secondary">{serviceLabel(schedule)}</td>
						<td class="sigap-table-col-secondary">{practitionerLabel(schedule)}</td>
						<td class="sigap-schedule-row__num">{schedule.slot_minutes} mnt</td>
						<td class="sigap-schedule-row__num">{schedule.capacity_per_slot}</td>
						<td>
							<AdminStatusBadge
								label={schedule.is_active ? 'Aktif' : 'Nonaktif'}
								tone={schedule.is_active ? 'success' : 'neutral'}
								size="sm"
								icon={activeStateIcon(schedule.is_active)}
							/>
						</td>
						<td class="sigap-schedule-row__actions">
							<!--
								Edit is offered for a row only when that row's OWN
								facility appears in the affordance list.

								This is per-row rather than page-wide, and the difference
								matters for the mixed actor: they may read schedules at
								facility A and only manage at facility B, so a global
								"you can edit" would put an Edit button on rows they
								cannot change. The row's facility is matched against the
								SERVER's list — never inferred from whether the row is
								visible.
							-->
							{#if editorAvailable &&
								mutationOptions?.facilities.some(
									(facility) => facility.id === schedule.facility_id
								)}
								<button
									type="button"
									class="sigap-schedule-row__edit"
									style:border-radius={RADIUS.control}
									on:click={() => openEdit(schedule)}
								>
									Ubah
								</button>
							{:else}
								<span class="sigap-schedule-row__readonly">Hanya baca</span>
							{/if}
						</td>
					</tr>
				{/each}
			</DataTable>
		{/if}
	</AdminReadState>
</div>

<!--
	The editor, in the shared accessible Dialog.

	`Dialog.svelte` owns focus entry, the focus trap, Escape, aria-labelledby /
	aria-describedby, and returning focus to the button that opened it — so this
	only supplies the content and the two callbacks. No window.confirm anywhere:
	a native confirm cannot be styled, cannot be labelled, and is not focus
	managed.
-->
<AdminConfirmDialog
	open={editorOpen}
	title={editing ? 'Ubah jadwal' : 'Jadwal baru'}
	description="Pilih fasilitas dan unit layanan dari daftar yang disediakan server. Jadwal tanpa nama praktisi tetap dapat disimpan."
	confirmLabel={editing ? 'Simpan perubahan' : 'Simpan jadwal'}
	confirmVariant="primary"
	busy={saving}
	onCancel={closeEditor}
	onConfirm={() => {
		/*
		 * The editor form owns submission, because only it knows whether the
		 * values are valid. The dialog's confirm button asks the form to submit
		 * rather than submitting a payload the dialog does not have — a dialog
		 * that could submit on its own would be a second path to the mutation
		 * that skipped the validation.
		 */
		editorRef?.submit();
	}}
>
	<ScheduleEditor
		bind:this={editorRef}
		hideActions
		options={mutationOptions}
		{optionsLoading}
		{practitioners}
		{practitionersLoading}
		{editing}
		busy={saving}
		submitError={saveError}
		onSubmit={handleSubmit}
		onCancel={closeEditor}
	/>
</AdminConfirmDialog>

<!--
	D1: the service unit creator, in the same shared dialog.

	The facilities offered are the schedule mutation options: creating a
	unit needs `schedule.manage` at the facility, which is exactly what
	that list proves. The dialog closes only on success, after the
	options have been re-read — so the new unit is already in the
	schedule editor's dropdown when the operator goes back to it.
-->
<AdminConfirmDialog
	open={unitEditorOpen}
	title="Unit layanan baru"
	description="Buat unit layanan di fasilitas yang Anda kelola. Unit baru langsung aktif dan dapat dipilih saat membuat jadwal maupun janji temu."
	confirmLabel="Tambah unit layanan"
	confirmVariant="primary"
	busy={unitSaving}
	onCancel={closeUnitEditor}
	onConfirm={() => {
		unitEditorRef?.submit();
	}}
>
	<ServiceUnitEditor
		bind:this={unitEditorRef}
		hideActions
		facilities={mutationOptions?.facilities ?? []}
		facilitiesLoading={optionsLoading}
		busy={unitSaving}
		submitError={unitSaveError}
		onSubmit={handleUnitSubmit}
		onCancel={closeUnitEditor}
	/>
</AdminConfirmDialog>

<AdminMutationFeedback />

<style>
	.sigap-admin-page {
		min-width: 0;
	}

	.sigap-admin-actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
	}

	.sigap-admin-actions__primary {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		color: var(--sigap-surface);
		background-color: var(--sigap-primary);
		border: 1px solid var(--sigap-primary);
		cursor: pointer;
	}

	.sigap-admin-actions__primary:disabled {
		background-color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-admin-actions__primary:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	/* D1: the secondary entry point for creating the schedule's prerequisite. */
	.sigap-admin-actions__secondary {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		/* A control boundary: this is a button. */
		border: 1px solid var(--sigap-border);
		cursor: pointer;
	}

	.sigap-admin-actions__secondary:disabled {
		color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-admin-actions__secondary:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-admin-inline-error {
		margin: 0 0 var(--sigap-space-3);
		padding: var(--sigap-space-2) var(--sigap-space-3);
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
		background-color: var(--sigap-surface);
		border-left: 3px solid var(--sigap-danger);
	}

	.sigap-schedule-row__actions {
		white-space: nowrap;
	}

	.sigap-schedule-row__edit {
		/* The frozen compact admin control height; see the row-action density rule
		   in e2e/admin-table-density.spec.ts. */
		height: var(--sigap-control-admin-compact);
		padding: 0 var(--sigap-space-3);
		font: inherit;
		font-size: var(--sigap-type-label);
		font-weight: 500;
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		/* A control boundary: this is a button. */
		border: 1px solid var(--sigap-border);
		cursor: pointer;
	}

	.sigap-schedule-row__edit:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-schedule-row__readonly {
		font-size: var(--sigap-type-caption);
		color: var(--sigap-muted);
	}

	.sigap-admin-checkfield {
		display: flex;
		align-items: center;
		gap: var(--sigap-space-2);
		/* Aligns the checkbox with the 36px control row beside it. */
		height: var(--sigap-control-admin-compact);
	}

	.sigap-admin-checkfield__input {
		width: 16px;
		height: 16px;
		/* Native control colouring, so the checkbox matches the brand without a
		   hand-rolled box that would lose the platform's own states. */
		accent-color: var(--sigap-primary);
	}

	.sigap-admin-checkfield__label {
		/*
			The label is the checkbox's hit area (`for` associates them). Stretch
			it to the checkfield's 36px row so the whole row toggles, instead of
			only the 16px box and the ~17px text line.
		*/
		display: flex;
		align-items: center;
		align-self: stretch;
		font-size: var(--sigap-type-label);
		color: var(--sigap-foreground);
	}

	.sigap-admin-checkfield__input:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-schedule-row__date {
		white-space: nowrap;
	}

	.sigap-schedule-row__time {
		color: var(--sigap-muted);
		font-variant-numeric: tabular-nums;
		white-space: nowrap;
	}

	.sigap-schedule-row__num {
		font-variant-numeric: tabular-nums;
	}

	.sigap-admin-nomatch {
		padding: var(--sigap-space-5);
		text-align: center;
		background-color: var(--sigap-surface);
		/* A panel outline is decorative; this is a message, not a control. */
		border: 1px dashed var(--sigap-border-subtle);
	}

	.sigap-admin-nomatch__title {
		margin: 0 0 var(--sigap-space-1);
		font-size: var(--sigap-type-subtitle);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-admin-nomatch__body {
		margin: 0 0 var(--sigap-space-3);
		font-size: var(--sigap-type-body);
		color: var(--sigap-muted);
	}

	.sigap-admin-nomatch__reset {
		height: var(--sigap-control-admin-compact);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-label);
		font-weight: 500;
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		/* A control boundary: this is a button. */
		border: 1px solid var(--sigap-border);
		cursor: pointer;
	}

	.sigap-admin-nomatch__reset:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
