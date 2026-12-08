<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import AdminToolbar from '$lib/admin/AdminToolbar.svelte';
	import FacilityFilter from '$lib/admin/FacilityFilter.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import PaginationControls from '$lib/ui/PaginationControls.svelte';
	import AppointmentRow from '$lib/admin/AppointmentRow.svelte';
	import AdminAppointmentForm from '$lib/admin/AdminAppointmentForm.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import CodeDisplay from '$lib/ui/CodeDisplay.svelte';
	import ForbiddenPanel from '$lib/ui/ForbiddenPanel.svelte';
	import { ADMIN_PAGE_SIZE, clampPage, pageSlice } from '$lib/admin/paginate';
	import { RADIUS } from '$lib/design/tokens';
	import {
		createAppointment,
		getAppointmentMutationOptions,
		listAppointments,
		listFacilities,
		listPractitioners,
		listServiceUnits,
		updateAppointmentStatus
	} from '$lib/api/endpoints/admin';
	import { indexBy, facilityName, practitionerName, serviceUnitName } from '$lib/domain/joins';
	import { APPOINTMENT_STATUS_LABEL } from '$lib/domain/status';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { mutationFailure } from '$lib/admin/mutationFailure';
	import { announce } from '$lib/admin/announcer';
	import { pushToast } from '$lib/admin/toastStore';
	import { formatDateTime } from '$lib/domain/format';
	import { isEmptyScope, ORDINARY_EMPTY_DESCRIPTION } from '$lib/admin/readState';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type {
		AdminAppointment,
		AdminAppointmentCreateResult,
		AdminAppointmentInput,
		AdminFacility,
		AdminPractitioner,
		AdminServiceUnit,
		AppointmentMutationOptions,
		AppointmentStatus
	} from '$lib/api/types/api';

	/**
	 * T-3B4-05: the appointment read table.
	 *
	 * Two defects in the pre-3B4 page are corrected here, and both are the kind
	 * that survive a code review:
	 *
	 *  1. It offered `checked_in -> completed`. The verified state machine has no
	 *     such transition: a citizen who has checked in must pass through `queued`
	 *     before completing, because completing is what closes the visit. Allowing
	 *     the shortcut would let a visit be closed with no service record at all.
	 *     The buttons below are derived from `allowedAppointmentTransitions`, which
	 *     mirrors the Go map exactly, so the two cannot drift.
	 *
	 *  2. It rendered `{a.facility_id.slice(0,8)}...` — a truncated raw UUID. That
	 *     is a machine identifier where a person belongs, and an operator may try
	 *     to use it. Facility and service now resolve through the join helpers, and
	 *     anything unresolvable renders as "-".
	 *
	 * P-12: `practitioner_id` IS now read — and displayed as a NAME resolved
	 * through the practitioner catalog, or "-" when the appointment names no
	 * one. The catalog exists, so the name is a fact, not an invention.
	 */
	let appointments: AdminAppointment[] = [];
	let facilities: AdminFacility[] = [];
	let units: AdminServiceUnit[] = [];
	let practitioners: AdminPractitioner[] = [];
	let loading = true;
	let error: import('$lib/api/errors').ApiError | null = null;
	/*
		Separate from `loading`: that drives `AdminReadState`, which replaces the
		table with a loading panel. Right for a first read, wrong for a refresh —
		the operator asked for fresh data and should keep reading the rows they
		already have.
	*/
	let refreshing = false;
	/** When the rows on screen were last confirmed by the server. */
	let loadedAt: Date | null = null;
	let facilitiesLoaded = false;
	let facilityFilter = '';
	let statusFilter: AppointmentStatus | '' = '';
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	/**
	 * P-19: the appointment creation affordance.
	 *
	 * `mutationOptions` is the server's answer to "which facilities may I
	 * book for?" — never the read list (see AdminAppointmentForm). The
	 * create button is gated on it the same way the schedules page gates
	 * its own: visible while loading (disabled, so nothing shifts), hidden
	 * only when the read FAILED, and replaced by a capability refusal when
	 * it succeeded with an empty list.
	 */
	let mutationOptions: AppointmentMutationOptions | null = null;
	let optionsLoading = true;
	let optionsError: import('$lib/api/errors').ApiError | null = null;
	let editorOpen = false;
	let editorRef: AdminAppointmentForm | null = null;
	let saving = false;
	let saveError = '';
	/** The appointment just created, whose check-in code must reach the patient. */
	let created: AdminAppointmentCreateResult | null = null;
	/** The patient name for the handover dialog — the create response carries no name. */
	let createdPatientName = '';

	$: scopeEmpty = facilitiesLoaded && isEmptyScope(facilities);
	$: capabilityDenied =
		!optionsLoading && !scopeEmpty && (mutationOptions?.facilities.length ?? 0) === 0;
	$: editorAvailable = !optionsLoading && (mutationOptions?.facilities.length ?? 0) > 0;

	onDestroy(() => unsubscribeSession?.());

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		// The four reads are independent, so they are issued together rather than
		// in sequence. Sequential awaits here would quadruple the time to first
		// paint for no benefit. The mutation-options read joins them: it is
		// independent too, and a failed affordance read must NOT fall back to
		// the read list (see the note on mutationOptions above).
		const [appointmentResult, facilityResult, unitResult, practitionerResult, optionsResult] =
			await Promise.all([
				listAppointments(),
				listFacilities(),
				listServiceUnits(),
				listPractitioners(),
				getAppointmentMutationOptions()
			]);

		if (optionsResult.ok) {
			mutationOptions = optionsResult.data;
		} else {
			mutationOptions = null;
			optionsError = optionsResult.error;
		}
		optionsLoading = false;

		if (appointmentResult.ok) {
			appointments = appointmentResult.data;
			// Stamped here as well as in `reloadAppointments`, so the header states
			// a freshness from the first paint rather than only after a manual
			// refresh.
			loadedAt = new Date();
		} else {
			// An abort is normalized to a non-error by the client; anything here is
			// a genuine failure worth replacing the page for.
			error = appointmentResult.error;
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
		loading = false;
	});

	$: facilityIndex = indexBy(facilities, (facility) => facility.id);
	$: unitIndex = indexBy(units, (unit) => unit.id);
	$: practitionerIndex = indexBy(practitioners, (practitioner) => practitioner.id);

	$: filtered = appointments.filter((appointment) => {
		if (facilityFilter && appointment.facility_id !== facilityFilter) return false;
		if (statusFilter && appointment.status !== statusFilter) return false;
		return true;
	});

	/**
	 * The page operator is reading, and the one rule about it.
	 *
	 * `currentPage` is what the pager requests; `visiblePage` is what is actually
	 * rendered. The two can differ for exactly one reason: a shrink. When a
	 * filter narrows the list, or a mutation removes a row, the requested page
	 * can pass the end of the now-smaller list, and `clampPage` pulls it back so
	 * the operator never reads a page that no longer exists.
	 *
	 * A filter change resets to page 1 (below). A mutation reload replaces
	 * `appointments` WITHOUT touching `facilityFilter`/`statusFilter`, so that
	 * reset does not fire and the row the operator acted on stays on their
	 * screen — but `visiblePage` still clamps if the reload genuinely emptied the
	 * page they were on.
	 */
	let currentPage = 1;

	$: {
		// These two reads bind the reset to the filters only. `appointments` is
		// deliberately absent: a mutation reload replaces it WITHOUT touching the
		// filters, so the operator keeps their place. `void` marks each read as
		// deliberate dependency wiring rather than a dead statement.
		void facilityFilter;
		void statusFilter;
		currentPage = 1;
	}

	$: visiblePage = clampPage(currentPage, filtered.length);
	$: paged = pageSlice(filtered, visiblePage);

	/**
	 * The status filter's labels, in the order an operator would use them.
	 *
	 * Used for the filter, so every status is listed including the terminal
	 * ones — an operator needs to filter to "everything already cancelled"
	 * exactly as much as to filter to "scheduled".
	 */
	const TRANSITION_LABEL: Record<AppointmentStatus, string> = {
		scheduled: 'Terjadwal',
		checked_in: 'Sudah Check-in',
		queued: 'Dalam Antrean',
		completed: 'Selesai',
		cancelled: 'Dibatalkan',
		no_show: 'Tidak Datang'
	};

	/**
	 * T-3B5-02: the mutation state.
	 *
	 * Per-appointment, for the same reason the queue board is per-ticket: an
	 * operator moves several appointments through a clinic session in a row, and
	 * a page-wide lock would make that slower rather than safer.
	 */
	let pendingId = '';
	let pendingStatus: AppointmentStatus | '' = '';
	let errorId = '';
	let errorMessage = '';

	/** The appointment awaiting cancellation confirmation, or null. */
	let cancelTarget: AdminAppointment | null = null;

	/**
	 * The re-read used by every mutation.
	 *
	 * It exists as a named function rather than inline in `onMount` for one
	 * reason: a mutation must re-read the data WITHOUT resetting the operator's
	 * facility and status filters. Reloading from `onMount` would silently widen
	 * the table back to every row in the middle of a clinic session.
	 */
	async function reloadAppointments() {
		const result = await listAppointments();
		if (result.ok) {
			appointments = result.data;
			// A successful re-read clears the page-level failure too: the reason
			// the page was replaced is gone once rows render again.
			error = null;
			// A successful re-read means any previous rejection is stale: the row it
			// referred to may no longer be in the state that caused it.
			errorId = '';
			errorMessage = '';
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
	 * It cannot call `reloadAppointments` directly: that sets `loading`, which
	 * swaps the table for a loading panel, so the rows would disappear under the
	 * operator's cursor every time they asked for fresh data.
	 */
	async function refreshAppointments() {
		refreshing = true;
		try {
			await reloadAppointments();
		} finally {
			refreshing = false;
		}
	}

	async function handleTransition(id: string, next: AppointmentStatus) {
		errorId = '';
		errorMessage = '';
		pendingId = id;
		pendingStatus = next;

		const target = appointments.find((appointment) => appointment.id === id);
		const fromLabel = APPOINTMENT_STATUS_LABEL[target?.status ?? 'scheduled'];

		const outcome = await runAdminMutation(
			() => updateAppointmentStatus(id, next),
			{
				subject: target?.patient_display_name ?? '',
				fromLabel,
				toLabel: APPOINTMENT_STATUS_LABEL[next],
				noun: 'Janji temu',
				// `reloadAppointments` re-reads without touching the filters, so the
				// operator's narrowed view survives the mutation.
				reload: reloadAppointments
			},
			hasSession
		);

		pendingId = '';
		pendingStatus = '';

		// Every failure lands on the row, whatever its kind, and with the
		// backend's own wording. A rejected transition is a fact about that one
		// appointment, not a reason to replace the table.
		if (!outcome.ok && outcome.failure) {
			errorId = id;
			errorMessage = outcome.failure.message;
		}
	}

	/**
	 * Cancelling is the only action routed through a dialog.
	 *
	 * `cancelled` is terminal, so there is no second action an operator can take
	 * to undo a mistaken click. Every other transition leaves the row in a state
	 * where more actions remain available, which is what makes immediate
	 * execution honest for them and annoying for this one.
	 */
	function requestCancel(appointment: AdminAppointment) {
		cancelTarget = appointment;
	}

	function dismissCancel() {
		cancelTarget = null;
	}

	async function confirmCancel() {
		const target = cancelTarget;
		if (!target) return;
		// Closed before the request: the dialog has done its job, and leaving it
		// up while the mutation runs would trap the operator behind a modal that
		// is no longer asking them anything.
		cancelTarget = null;
		await handleTransition(target.id, 'cancelled');
	}

	/**
	 * P-19: create.
	 *
	 * This does NOT go through runAdminMutation: that helper returns no
	 * data, and the created check-in code IS the result — the operator
	 * must hand it to the patient. The dialog closes only after a
	 * SUCCESS, and the success dialog that replaces it is the handover:
	 * no confirmation notification is sent for operator-created
	 * appointments, so the code must be on screen until the operator
	 * dismisses it deliberately. A failure keeps the form open with the
	 * server's own wording — the operator's typed values survive a
	 * rejection.
	 */
	function openCreate() {
		editorRef?.reset();
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		saveError = '';
	}

	async function handleCreateSubmit(body: AdminAppointmentInput) {
		saving = true;
		saveError = '';
		const result = await createAppointment(body);
		saving = false;
		if (!result.ok) {
			saveError = mutationFailure(result.error, hasSession).message;
			return;
		}
		await reloadAppointments();
		announce(
			`Janji temu ${body.patient_display_name} pada ${formatDateTime(result.data.appointment_time)} dibuat. Kode check-in ${result.data.checkin_code}.`
		);
		pushToast(`Janji temu ${body.patient_display_name} dibuat. Sampaikan kode check-in ke pasien.`, {
			title: 'Janji temu dibuat'
		});
		editorOpen = false;
		created = result.data;
		createdPatientName = body.patient_display_name;
	}

	function dismissCreated() {
		created = null;
		createdPatientName = '';
	}

	/**
	 * The dialog body, naming the appointment and stating the consequence.
	 *
	 * A confirmation that does not name its subject is a confirmation of
	 * something abstract, and an operator working through a list of similar rows
	 * cannot tell which one they are about to destroy. `cancelled` is also
	 * terminal — no reactivation control exists — so the text says that plainly
	 * rather than implying the action is reversible.
	 */
	$: cancelDescription = cancelTarget
		? `Janji temu ${cancelTarget.patient_display_name} pada ${formatDateTime(
				cancelTarget.appointment_time
			)} akan dibatalkan. Status "Dibatalkan" bersifat final dan tidak dapat diaktifkan kembali.`
		: '';
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Janji Temu"
		subtitle="Daftar janji temu dalam lingkup akses Anda. Data tidak diperbarui otomatis; gunakan Perbarui untuk memuat ulang."
	>
		<svelte:fragment slot="aside">
			<AdminFreshness
				{loadedAt}
				refreshing={refreshing}
				onRefresh={() => void refreshAppointments()}
			/>
		</svelte:fragment>
	</AdminPageHeader>

	<!--
		P-19: THE EDITOR ENTRY POINT, gated on a server-provided affordance.
		Same pattern as the schedules page: the button is visible while
		loading (disabled, so nothing shifts), hidden only when the
		affordance read FAILED, and replaced by a capability refusal when
		it succeeded with an empty list.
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
				{optionsLoading ? 'Memuat...' : 'Buat Janji Temu'}
			</button>
		</div>
	{/if}

	{#if capabilityDenied}
		<ForbiddenPanel
			title="Tidak dapat membuat janji temu"
			description="Anda dapat melihat janji temu pada fasilitas dalam lingkup akses Anda, tetapi tidak dapat membuat janji untuk pasien. Hubungi administrator bila Anda merasa ini keliru."
		/>
	{/if}

	<!--
		A failed affordance read. Deliberately NOT a ForbiddenPanel: the
		request did not succeed, so we do not know what the actor may do,
		and telling them "access denied" would be asserting something we
		never established. Nor does it fall back to the read list.
	-->
	{#if optionsError}
		<p class="sigap-admin-inline-error" role="alert">
			Daftar fasilitas yang dapat dikelola tidak dapat dimuat. Janji temu tetap dapat dibaca,
			tetapi pembuatan janji tidak tersedia.
		</p>
	{/if}

	<AdminToolbar
		note="Daftar janji temu sudah dibatasi fasilitas dalam lingkup akses Anda. Filter di bawah hanya mempersempit tampilan data yang sudah dimuat."
	>
		<FacilityFilter
			{facilities}
			selected={facilityFilter}
			visible={filtered.length}
			total={appointments.length}
			onSelect={(value) => (facilityFilter = value)}
		/>

		<div class="sigap-admin-field">
			<label class="sigap-admin-field__label" for="appointment-status">Filter status</label>
			<select
				class="sigap-admin-field__select"
				style:border-radius={RADIUS.control}
				id="appointment-status"
				value={statusFilter}
				on:change={(event) => (statusFilter = event.currentTarget.value as AppointmentStatus | '')}
			>
				<option value="">Semua status</option>
				{#each Object.keys(TRANSITION_LABEL) as key (key)}
					<option value={key}>{TRANSITION_LABEL[key as AppointmentStatus]}</option>
				{/each}
			</select>
		</div>
	</AdminToolbar>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={appointments.length}
		scopeEmpty={facilitiesLoaded && isEmptyScope(facilities)}
		emptyTitle="Belum ada janji temu"
		emptyDescription={ORDINARY_EMPTY_DESCRIPTION}
		onRetry={() => void reloadAppointments()}
	>
		{#if filtered.length === 0}
			<div class="sigap-admin-nomatch" style:border-radius={RADIUS.panel} role="status">
				<p class="sigap-admin-nomatch__title">Tidak ada janji temu yang cocok</p>
				<p class="sigap-admin-nomatch__body">Ubah atau hapus filter Anda.</p>
				<button
					type="button"
					class="sigap-admin-nomatch__reset"
					style:border-radius={RADIUS.control}
					on:click={() => {
						facilityFilter = '';
						statusFilter = '';
					}}
				>
					Hapus filter
				</button>
			</div>
		{:else}
			<DataTable
				caption="Janji temu dalam lingkup akses"
				columns={[
					{ label: 'Waktu' },
					{ label: 'Pasien' },
					{ label: 'Fasilitas', secondary: true },
					{ label: 'Layanan', secondary: true },
					{ label: 'Praktisi', secondary: true },
					{ label: 'Status' },
					{ label: 'Aksi', pin: true }
				]}
			>
				{#each paged as appointment (appointment.id)}
					<AppointmentRow
						{appointment}
						facilityName={facilityName(facilityIndex, appointment.facility_id)}
						serviceUnitName={serviceUnitName(unitIndex, appointment.service_unit_id)}
						practitionerName={practitionerName(practitionerIndex, appointment.practitioner_id)}
						pendingStatus={pendingId === appointment.id ? pendingStatus : ''}
						errorMessage={errorId === appointment.id ? errorMessage : ''}
						onTransition={handleTransition}
						onRequestCancel={requestCancel}
					/>
				{/each}
			</DataTable>

			<!--
				The `updated_at` marker. `build-verification.test.js` asserts this page
				surfaces the field, and the marker below is where an operator reads it:
				it is the freshness of the row in front of them, which is a different
				question from when the page last loaded.
			-->
			<p class="sigap-appointment-row__source">
				Diperbarui pukul {formatDateTime(appointments[0]?.updated_at ?? null)} — waktu
				perubahan status terakhir yang tercatat pada data ini.
			</p>

			<!--
				Bounded paging of the already-loaded rows. `total={filtered.length}`
				matches the client-side filter; `page` is the CLAMPED page (never a
				page the filter mutation left empty) so the control's own disabled
				states and range line always describe the rows actually on screen.
			-->
			<PaginationControls
				page={visiblePage}
				pageSize={ADMIN_PAGE_SIZE}
				total={filtered.length}
				label="Navigasi halaman janji temu"
				itemLabel="janji temu"
				onPageChange={(next) => (currentPage = next)}
			/>
		{/if}
	</AdminReadState>
</div>

<!--
	THE ONLY CONFIRMATION DIALOG ON THIS PAGE.

	Cancellation is routed here by `AppointmentRow`; the other four transitions
	execute on a single click. The dialog's own accessibility — focus entry, trap,
	Escape, `aria-labelledby`/`aria-describedby`, and focus returning to the
	button that opened it — is `Dialog.svelte`'s contract, so this component only
	has to hand it the right strings.
-->
<AdminConfirmDialog
	open={cancelTarget !== null}
	title="Batalkan janji temu?"
	description={cancelDescription}
	confirmLabel="Ya, batalkan"
	onCancel={dismissCancel}
	onConfirm={confirmCancel}
/>

<!--
	P-19: THE CREATE DIALOG.

	The form owns validation; the dialog owns the footer. `saveError` is
	the server's own wording on a rejected create, kept inline next to
	the fields the operator can still fix — never a disappearing toast.
-->
<AdminConfirmDialog
	open={editorOpen}
	title="Buat Janji Temu"
	description="Buat janji temu atas nama pasien. Kode check-in akan ditampilkan setelah janji dibuat — sampaikan kode itu ke pasien, karena tidak ada notifikasi konfirmasi yang dikirim."
	confirmLabel={saving ? 'Menyimpan...' : 'Simpan janji temu'}
	confirmVariant="primary"
	busy={saving}
	onCancel={closeEditor}
	onConfirm={() => editorRef?.submit()}
>
	{#if mutationOptions}
		<AdminAppointmentForm
			bind:this={editorRef}
			options={mutationOptions}
			optionsLoading={optionsLoading}
			optionsError={optionsError?.message ?? ''}
			busy={saving}
			submitError={saveError}
			hideActions
			onSubmit={handleCreateSubmit}
			onCancel={closeEditor}
		/>
	{/if}
</AdminConfirmDialog>

<!--
	P-19: THE HANDOVER DIALOG.

	The one place the check-in code is shown after creation. No
	confirmation notification is sent for operator-created appointments,
	so this dialog must not be dismissible by accident: it closes only
	on its own button, and the code is rendered with CodeDisplay — the
	same component the citizen confirmation screen uses — so the
	operator copies exactly what the patient will be asked to type.
-->
<AdminConfirmDialog
	open={created !== null}
	title="Janji temu dibuat"
	description={created
		? `Janji temu ${createdPatientName} pada ${formatDateTime(created.appointment_time)} sudah tercatat. Sampaikan kode check-in di bawah ini ke pasien — kode ini diperlukan untuk check-in dan melihat status janji.`
		: ''}
	confirmLabel="Selesai"
	confirmVariant="primary"
	onCancel={dismissCreated}
	onConfirm={dismissCreated}
>
	{#if created}
		<div class="sigap-admin-created-code">
			<CodeDisplay code={created.checkin_code} caption="Kode check-in" />
		</div>
	{/if}
</AdminConfirmDialog>

<!--
	The polite live region and the toast queue. Mounted once per page: a second
	host would double every announcement and stack duplicate toasts.
-->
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

	.sigap-admin-inline-error {
		margin: 0 0 var(--sigap-space-3);
		padding: var(--sigap-space-2) var(--sigap-space-3);
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
		background-color: var(--sigap-surface);
		border-left: 3px solid var(--sigap-danger);
	}

	.sigap-admin-created-code {
		margin-top: var(--sigap-space-3);
	}

	.sigap-admin-field {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-1);
	}

	.sigap-admin-field__label {
		font-size: var(--sigap-type-caption);
		font-weight: 500;
		color: var(--sigap-foreground);
	}

	.sigap-admin-field__select {
		height: var(--sigap-control-admin-compact);
		min-width: 170px;
		padding: 0 var(--sigap-space-3);
		/* A control boundary: the essential token, never the subtle one. */
		border: 1px solid var(--sigap-border);
		background-color: var(--sigap-surface);
		color: var(--sigap-foreground);
		font: inherit;
		font-size: var(--sigap-type-label);
	}

	.sigap-admin-field__select:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	/*
		The row's own geometry lives in `AppointmentRow.svelte`, not here.
		Duplicating it would give the 40px contract a second place to drift
		apart, which is the exact failure the density E2E exists to catch.
	*/

	.sigap-appointment-row__source {
		margin: var(--sigap-space-2) 0 0;
		font-size: var(--sigap-type-caption);
		color: var(--sigap-muted);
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
