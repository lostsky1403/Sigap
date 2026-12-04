<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import AdminStatusBadge, { activeStateIcon } from '$lib/admin/AdminStatusBadge.svelte';
	import FacilityEditor from '$lib/admin/FacilityEditor.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import {
		createFacility,
		deactivateFacility,
		deleteFacility,
		listFacilities,
		reactivateFacility,
		updateFacility
	} from '$lib/api/endpoints/admin';
	import { facilityStateLabel, isFacilityActive } from '$lib/admin/facilityState';
	import {
		blankFacility,
		toFacilityCreateRequest,
		toFacilityUpdateRequest,
		type FacilityFormValues
	} from '$lib/admin/facilityForm';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { announce } from '$lib/admin/announcer';
	import { pushToast } from '$lib/admin/toastStore';
	import { applyBedUpdated, createBedEventStream } from '$lib/admin/bedEvents';
	import type { BedEventStream } from '$lib/admin/bedEvents';
	import { formatNumber, formatRelativeTime } from '$lib/domain/format';
	import { isEmptyScope } from '$lib/admin/readState';
	import { RADIUS } from '$lib/design/tokens';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';
	import type { AdminFacility } from '$lib/api/types/api';

	/**
	 * T-3B4-07: the facility read table.
	 *
	 * READ-ONLY. The pre-3B4 page carried a create form, an edit dialog, and a
	 * deactivate button wired to a `confirm()`. All of that is Phase 3B5's
	 * mutation work and none of it is here — this phase changes what an operator
	 * can READ and see, not what they can change.
	 *
	 * Two things this page must get right, both verified against the backend
	 * rather than assumed:
	 *
	 *  1. The inactive state is a LABEL plus a colour, never a colour alone. A
	 *     greyed-out row tells a colour-blind operator nothing; "Nonaktif" does.
	 *
	 *  2. Deactivation is REVERSIBLE since P-15. The backend flips
	 *     `is_active` back to true on PATCH .../reactivate, and the UI states
	 *     that plainly, because an operator who believes a facility can never
	 *     reopen will confidently tell a clinic it cannot — a false promise
	 *     made to a third party about a system they do not own. Delete is
	 *     the guarded one: the server refuses with 409 when the facility
	 *     has any child data, so a "Hapus" button never silently destroys
	 *     history.
	 */
	let facilities: AdminFacility[] = [];
	let loading = true;
	let error: ApiError | null = null;
	/*
		`refreshing` is separate from `loading` on purpose. `loading` drives
		`AdminReadState`, which replaces the table with a loading panel — correct
		for a first read and wrong for a refresh, because an operator who asked
		for fresh data should keep the rows they were reading. So a refresh
		disables the control and leaves the table alone.
	*/
	let refreshing = false;
	/** When the rows on screen were last confirmed by the server. */
	let loadedAt: Date | null = null;
	/**
	 * Whether the bed-update stream is currently connected. False until the
	 * first open event — the header must not claim "Live" before the stream
	 * has actually opened. When false, the table is a snapshot again and the
	 * operator refreshes manually with Perbarui.
	 */
	let bedStreamLive = false;
	/** The open SSE subscription, if any. Owned by this page's lifecycle. */
	let bedStream: BedEventStream | null = null;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	onDestroy(() => {
		unsubscribeSession?.();
		bedStream?.stop();
		bedStream = null;
	});

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		const result = await listFacilities();
		if (result.ok) {
			facilities = result.data;
			// Stamped here as well as in `reloadFacilities`, so the header states a
			// freshness from the first paint rather than only after a manual
			// refresh.
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;

		// P-09: subscribe to bed updates. An event applies its payload
		// directly to the matching row — no re-read, and no claim about the
		// rest of the table, whose freshness `loadedAt` still describes.
		// `loadedAt` is deliberately NOT moved here: one row's update does
		// not re-confirm the other rows.
		bedStream = createBedEventStream({
			onBedUpdated: (event) => {
				facilities = applyBedUpdated(facilities, event);
			},
			onStatusChange: (status) => {
				bedStreamLive = status === 'live';
			}
		});
	});

	/** A location line built only from fields the list actually returns. */
	function locationOf(facility: AdminFacility): string {
		const parts = [facility.kecamatan, facility.kabupaten_kota, facility.provinsi].filter(
			(part) => typeof part === 'string' && part.trim() !== ''
		);
		// "-" rather than a raw value when nothing is known. The list query returns
		// an empty address, so an empty cell would be the common case.
		return parts.length > 0 ? parts.join(', ') : '-';
	}

	/* ------------------------- T-3B5-04 mutations ------------------------- */

	/** The facility being created (null) or edited. */
	let editing: AdminFacility | null = null;
	let editorOpen = false;
	let saving = false;
	let saveError = '';
	let editorRef: { submit: () => void } | null = null;

	/** The facility awaiting deactivation confirmation, or null. */
	let deactivateTarget: AdminFacility | null = null;
	let deactivating = false;
	let deactivateError = '';

	/** The facility awaiting reactivation confirmation, or null. */
	let reactivateTarget: AdminFacility | null = null;
	let reactivating = false;
	let reactivateError = '';

	/** The facility awaiting delete confirmation, or null. */
	let deleteTarget: AdminFacility | null = null;
	let deleting = false;
	let deleteError = '';

	/** The unedited form values, so an update can send only what changed. */
	let pristine: FacilityFormValues = blankFacility();

	async function reloadFacilities() {
		const result = await listFacilities();
		if (result.ok) {
			facilities = result.data;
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
	 * It cannot call `reloadFacilities` directly: that sets `loading`, which
	 * swaps the table for a loading panel, so the rows would disappear under
	 * the operator's cursor every time they asked for fresh data.
	 */
	async function refreshFacilities() {
		refreshing = true;
		try {
			await reloadFacilities();
		} finally {
			refreshing = false;
		}
	}

	function openCreate() {
		editing = null;
		pristine = blankFacility();
		saveError = '';
		editorOpen = true;
	}

	function openEdit(facility: AdminFacility) {
		editing = facility;
		// Captured so `toFacilityUpdateRequest` can diff against what the server
		// held, not against what the operator may have changed and changed back.
		pristine = {
			name: facility.name ?? '',
			type: (facility.type ?? '') as FacilityFormValues['type'],
			address: facility.address ?? '',
			kecamatan: facility.kecamatan ?? '',
			kabupaten_kota: facility.kabupaten_kota ?? '',
			provinsi: facility.provinsi ?? '',
			phone: facility.phone ?? '',
			total_beds: String(facility.total_beds ?? 0),
			available_beds: String(facility.available_beds ?? 0),
			short_code: facility.short_code ?? '',
			latitude: facility.latitude == null ? '' : String(facility.latitude),
			longitude: facility.longitude == null ? '' : String(facility.longitude),
			is_demo: facility.is_demo ?? false
		};
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		editing = null;
		saveError = '';
	}

	async function handleSubmit(values: FacilityFormValues) {
		saving = true;
		saveError = '';

		const isCreate = editing === null;
		const outcome = await runAdminMutation(
			() =>
				isCreate
					? createFacility(toFacilityCreateRequest(values))
					: updateFacility(editing!.id, toFacilityUpdateRequest(values, pristine)),
			{
				subject: '',
				fromLabel: '',
				toLabel: isCreate ? 'fasilitas baru' : 'fasilitas diperbarui',
				noun: 'Fasilitas',
				reload: reloadFacilities
			},
			hasSession
		);

		saving = false;

		if (outcome.ok) {
			closeEditor();
			return;
		}

		// The form keeps its input. Closing on a single refused field would make
		// the operator retype nine fields to fix one.
		if (outcome.failure) {
			saveError = outcome.failure.message;
		}
	}

	function requestDeactivate(facility: AdminFacility) {
		deactivateError = '';
		deactivateTarget = facility;
	}

	function dismissDeactivate() {
		deactivateTarget = null;
		deactivateError = '';
	}

	/**
	 * §10: PATCH, one-way, and the string "false" handled correctly.
	 *
	 * The response carries `is_active` as the STRING "false", because the
	 * handler builds a `map[string]string`. `Boolean("false")` is `true` in
	 * JavaScript, so the row is never patched from the response — it is
	 * re-read from the list, which carries a real boolean. The alternative would
	 * be to trust the response and get the state exactly backwards on the one
	 * screen whose job is to say whether a facility is still taking patients.
	 */
	async function confirmDeactivate() {
		const target = deactivateTarget;
		if (!target) return;
		deactivating = true;
		deactivateError = '';

		const outcome = await runAdminMutation(
			() => deactivateFacility(target.id),
			{
				subject: target.name,
				fromLabel: 'aktif',
				toLabel: 'nonaktif',
				noun: 'Fasilitas',
				reload: reloadFacilities
			},
			hasSession
		);

		deactivating = false;

		if (outcome.ok) {
			deactivateTarget = null;
			return;
		}

		if (outcome.failure) {
			deactivateError = outcome.failure.message;
		}
	}

	/**
	 * The deactivation consequence, in the terms the operator and the public
	 * share.
	 *
	 * §10 requires the dialog to state the approved public impact. It does, and
	 * it states the reversal too: the facility stops appearing for citizens,
	 * and the operator can reactivate it from this same table.
	 */
	$: deactivateDescription = deactivateTarget
		? `${deactivateTarget.name} akan dinonaktifkan. Setelah itu, faskes ini tidak lagi muncul untuk warga. Faskes ini bisa diaktifkan kembali kapan saja dari tabel ini.`
		: '';

	function requestReactivate(facility: AdminFacility) {
		reactivateError = '';
		reactivateTarget = facility;
	}

	function dismissReactivate() {
		reactivateTarget = null;
		reactivateError = '';
	}

	async function confirmReactivate() {
		const target = reactivateTarget;
		if (!target) return;
		reactivating = true;
		reactivateError = '';

		const outcome = await runAdminMutation(
			() => reactivateFacility(target.id),
			{
				subject: target.name,
				fromLabel: 'nonaktif',
				toLabel: 'aktif',
				noun: 'Fasilitas',
				reload: reloadFacilities
			},
			hasSession
		);

		reactivating = false;

		if (outcome.ok) {
			reactivateTarget = null;
			return;
		}

		if (outcome.failure) {
			reactivateError = outcome.failure.message;
		}
	}

	$: reactivateDescription = reactivateTarget
		? `${reactivateTarget.name} akan diaktifkan kembali dan muncul untuk warga.`
		: '';

	function requestDelete(facility: AdminFacility) {
		deleteError = '';
		deleteTarget = facility;
	}

	function dismissDelete() {
		deleteTarget = null;
		deleteError = '';
	}

	/**
	 * Delete does NOT go through runAdminMutation: its success message is a
	 * state transition ("dipindahkan dari X ke Y"), and deletion has no
	 * destination state to name. The three obligations that helper exists
	 * for — reload, announce, toast on success; the backend's message
	 * verbatim inline on failure — are done here directly, so a 409 naming
	 * the blocking data stays on screen instead of disappearing in a toast.
	 */
	async function confirmDelete() {
		const target = deleteTarget;
		if (!target) return;
		deleting = true;
		deleteError = '';

		const result = await deleteFacility(target.id);

		deleting = false;

		if (result.ok) {
			await reloadFacilities();
			const message = `Fasilitas ${target.name} dihapus.`;
			announce(message);
			pushToast(message, { title: 'Perubahan tersimpan' });
			deleteTarget = null;
			return;
		}

		// The dialog closes and the refusal is shown inline on the page,
		// where it stays readable. Leaving the dialog open would hide the
		// error behind the modal overlay — the operator would see a spinner
		// stop and nothing else, and would have to guess why the facility
		// is still there.
		deleteTarget = null;
		deleteError = result.error.message;
	}

	$: deleteDescription = deleteTarget
		? `${deleteTarget.name} akan dihapus permanen. Hapus hanya bisa bila faskes ini belum punya janji temu, tiket antrean, jadwal, unit layanan, praktisi, rekam medis, atau riwayat lain — bila sudah ada, server menolak dan faskes tetap ada. Bila ragu, nonaktifkan saja.`
		: '';
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Fasilitas"
		subtitle="Fasilitas dalam lingkup akses Anda. Fasilitas nonaktif bisa diaktifkan kembali; hapus hanya bisa untuk faskes tanpa riwayat."
	>
		<svelte:fragment slot="aside">
			<!--
				The stream badge states only what the connection is doing
				right now. "Live" means this tab holds an open EventSource
				and a bed edit anywhere will land in the table without a
				refresh; "Tidak live" means the table is a snapshot again
				and Perbarui is the way to fresh data.
			-->
			<span
				class="sigap-facility-live"
				class:sigap-facility-live--on={bedStreamLive}
				aria-live="polite"
				title="Perubahan kasur masuk otomatis saat terhubung; bila tidak live, gunakan Perbarui."
			>
				{bedStreamLive ? 'Live' : 'Tidak live'}
			</span>
			<AdminFreshness {loadedAt} refreshing={refreshing} onRefresh={() => void refreshFacilities()} />
		</svelte:fragment>
	</AdminPageHeader>

	<div class="sigap-admin-actions">
		<button
			type="button"
			class="sigap-admin-actions__primary"
			style:border-radius={RADIUS.control}
			disabled={loading}
			on:click={openCreate}
		>
			Fasilitas baru
		</button>
	</div>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={facilities.length}
		scopeEmpty={loading === false && error === null && isEmptyScope(facilities)}
		emptyTitle="Belum ada fasilitas"
		onRetry={() => void reloadFacilities()}
	>
		<DataTable
			caption="Fasilitas dalam lingkup akses"
			columns={[
				{ label: 'Kode' },
				{ label: 'Nama' },
				{ label: 'Tipe' },
				{ label: 'Lokasi', secondary: true },
				{ label: 'Kontak', secondary: true },
				{ label: 'Kasur', secondary: true },
				{ label: 'Status' },
				{ label: 'Aksi' }
			]}
		>
			{#each facilities as facility (facility.id)}
				{@const active = isFacilityActive(facility.is_active)}
				<tr>
					<td class="sigap-facility-row__code">{facility.short_code}</td>
					<td class="sigap-facility-row__name">{facility.name}</td>
					<td>{facility.type === 'rumah_sakit' ? 'Rumah Sakit' : 'Puskesmas'}</td>
					<td class="sigap-table-col-secondary">{locationOf(facility)}</td>
					<td class="sigap-table-col-secondary">{facility.phone || '-'}</td>
					<td class="sigap-table-col-secondary sigap-facility-row__beds">
						{formatNumber(facility.available_beds)} / {formatNumber(facility.total_beds)}
						{#if facility.beds_updated_at}
							<!--
								Inline, not stacked: the admin band is frozen at
								40px and a second line would grow the row. The
								stamp is the point of P-09 — it says when THESE
								numbers were last changed, where updated_at
								cannot (it moves on any edit).
							-->
							<span class="sigap-facility-row__beds-updated">
								· Diperbarui {formatRelativeTime(facility.beds_updated_at)}
							</span>
						{/if}
					</td>
					<td class="sigap-facility-row__state">
						<!--
							Label AND tone, never tone alone. The frozen status badge is
							outline-only with the label as its text, so the state survives a
							monochrome display and a colour-blind operator.
						-->
						<AdminStatusBadge
							label={facilityStateLabel(active)}
							tone={active ? 'success' : 'neutral'}
							size="sm"
							icon={activeStateIcon(active)}
						/>
						{#if !active}
							<!--
								Stated on the row itself rather than only in a legend, because
								the operator reading this specific row is the one who needs to
								know it can come back.
							-->
							<span class="sigap-facility-row__inactive-note">Nonaktif — bisa diaktifkan kembali.</span>
						{/if}
					</td>
					<td class="sigap-facility-row__actions">
						<button
							type="button"
							class="sigap-facility-row__edit"
							style:border-radius={RADIUS.control}
							on:click={() => openEdit(facility)}
						>
							Ubah
						</button>
						<!--
							P-15: deactivation is reversible, so an inactive row gets an
							"Aktifkan" button instead of nothing. The condition is
							still `active`, not a permission check: the button shown
							is the one whose outcome exists for this row's state.
						-->
						{#if active}
							<button
								type="button"
								class="sigap-facility-row__deactivate"
								style:border-radius={RADIUS.control}
								on:click={() => requestDeactivate(facility)}
							>
								Nonaktifkan
							</button>
						{:else}
							<button
								type="button"
								class="sigap-facility-row__reactivate"
								style:border-radius={RADIUS.control}
								on:click={() => requestReactivate(facility)}
							>
								Aktifkan
							</button>
						{/if}
						<!--
							Delete is offered on every row: the server decides, with
							409, whether this facility has history. An active
							facility created by mistake deletes fine; one with
							appointments does not, and the refusal names what
							blocks it.
						-->
						<button
							type="button"
							class="sigap-facility-row__delete"
							style:border-radius={RADIUS.control}
							on:click={() => requestDelete(facility)}
						>
							Hapus
						</button>
					</td>
				</tr>
			{/each}
		</DataTable>

		<p class="sigap-facility-row__note">
			Menampilkan {formatNumber(facilities.length)} fasilitas. Fasilitas nonaktif bisa
			diaktifkan kembali; hapus hanya berhasil bila faskes belum punya janji, tiket,
			jadwal, atau riwayat lain.
		</p>
	</AdminReadState>
</div>

<!-- The create/edit form. Accessible Dialog, no window.confirm. -->
<AdminConfirmDialog
	open={editorOpen}
	title={editing ? 'Ubah fasilitas' : 'Fasilitas baru'}
	description="Data fasilitas yang tersimpan akan langsung dipakai pada halaman warga."
	confirmLabel="Simpan"
	confirmVariant="primary"
	busy={saving}
	onCancel={closeEditor}
	onConfirm={() => editorRef?.submit()}
>
	<FacilityEditor
		bind:this={editorRef}
		hideActions
		facility={editing}
		busy={saving}
		submitError={saveError}
		onSubmit={handleSubmit}
		onCancel={closeEditor}
	/>
</AdminConfirmDialog>

<!--
	The deactivation confirmation.

	§10's exact requirement is that this states the public impact — "faskes ini
	tidak lagi muncul untuk warga" — and it does, in `deactivateDescription`. The
	dialog is required rather than optional because the mistake is easy to make
	from the table: without it, one click would take a clinic off the public
	catalog with no chance to catch the wrong row first.
-->
<AdminConfirmDialog
	open={deactivateTarget !== null}
	title="Nonaktifkan fasilitas?"
	description={deactivateDescription}
	confirmLabel="Ya, nonaktifkan"
	cancelLabel="Batal"
	confirmVariant="danger"
	busy={deactivating}
	onCancel={dismissDeactivate}
	onConfirm={confirmDeactivate}
/>

<AdminConfirmDialog
	open={reactivateTarget !== null}
	title="Aktifkan kembali fasilitas?"
	description={reactivateDescription}
	confirmLabel="Ya, aktifkan"
	cancelLabel="Batal"
	confirmVariant="primary"
	busy={reactivating}
	onCancel={dismissReactivate}
	onConfirm={confirmReactivate}
/>

<!--
	The delete confirmation.

	Delete is the one action here that cannot be undone, so the dialog states
	the guard, not just the consequence: the server refuses when the facility
	has any history, and the refusal — not a silent success — is what the
	operator will see for a facility that already served patients.
-->
<AdminConfirmDialog
	open={deleteTarget !== null}
	title="Hapus fasilitas?"
	description={deleteDescription}
	confirmLabel="Ya, hapus"
	cancelLabel="Batal"
	confirmVariant="danger"
	busy={deleting}
	onCancel={dismissDelete}
	onConfirm={confirmDelete}
/>

<AdminMutationFeedback />

{#if deactivateError}
	<p class="sigap-admin-inline-error" role="alert">{deactivateError}</p>
{/if}

{#if reactivateError}
	<p class="sigap-admin-inline-error" role="alert">{reactivateError}</p>
{/if}

{#if deleteError}
	<p class="sigap-admin-inline-error" role="alert">{deleteError}</p>
{/if}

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
		margin: var(--sigap-space-3) 0 0;
		padding: var(--sigap-space-2) var(--sigap-space-3);
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
		background-color: var(--sigap-surface);
		border-left: 3px solid var(--sigap-danger);
	}

	.sigap-facility-row__actions {
		white-space: nowrap;
	}

	.sigap-facility-row__edit,
	.sigap-facility-row__deactivate,
	.sigap-facility-row__reactivate,
	.sigap-facility-row__delete {
		/* The frozen compact admin control height. A 32px row action is a third
		   density the system does not have, and e2e/admin-table-density.spec.ts
		   asserts row action controls stay at or above 36px. */
		height: var(--sigap-control-admin-compact);
		padding: 0 var(--sigap-space-3);
		font: inherit;
		font-size: var(--sigap-type-label);
		font-weight: 500;
		cursor: pointer;
	}

	.sigap-facility-row__edit {
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		/* A control boundary: these are buttons, so the essential token. */
		border: 1px solid var(--sigap-border);
	}

	.sigap-facility-row__deactivate {
		color: var(--sigap-danger);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
		margin-left: var(--sigap-space-2);
	}

	.sigap-facility-row__reactivate {
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
		margin-left: var(--sigap-space-2);
	}

	.sigap-facility-row__delete {
		color: var(--sigap-danger);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
		margin-left: var(--sigap-space-2);
	}

	.sigap-facility-row__edit:focus-visible,
	.sigap-facility-row__deactivate:focus-visible,
	.sigap-facility-row__reactivate:focus-visible,
	.sigap-facility-row__delete:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-facility-row__code {
		/* The short code is the operator's handle for a facility, so it is styled as
		   an identifier rather than as body text. */
		font-weight: 600;
		letter-spacing: 0.02em;
	}

	.sigap-facility-row__name {
		font-weight: 500;
	}

	.sigap-facility-row__beds {
		font-variant-numeric: tabular-nums;
		white-space: nowrap;
	}

	.sigap-facility-row__beds-updated {
		font-size: var(--sigap-type-micro);
		color: var(--sigap-muted);
	}

	.sigap-facility-live {
		font-size: var(--sigap-type-caption);
		font-variant-numeric: tabular-nums;
		white-space: nowrap;
		color: var(--sigap-muted);
	}

	.sigap-facility-live--on {
		color: var(--sigap-success);
	}

	/*
		The status cell carries the one-way notice stacked UNDER the status label.

		It must not push the row past the frozen 40px admin band, and the first
		attempt at that was wrong in an instructive way. Overlaying it absolutely
		kept the row at 40px and produced an ILLEGIBLE row: the notice collided
		with the status badge and was clipped mid-word, which a passing height
		assertion happily reported as fixed. The measured 41px was only one pixel
		over, so the honest fix is to make the content genuinely fit rather than to
		hide the overflow.

		Two things buy that pixel back:

		  - `line-height: 1` on an 11px label makes its line box 11px instead of
		    ~13px. That is the whole deficit, and it costs nothing visually at
		    this size.
		  - `nowrap` keeps the notice on ONE line, so it can never wrap and grow
		    the row — the failure mode that would otherwise come back the first
		    time a longer facility name is used.

		`position: relative` is retained deliberately: it establishes the cell as
		the positioning context so the notice cannot be captured by an ancestor
		with a transform, and it costs no layout when nothing inside is absolute.
	*/
	.sigap-facility-row__state {
		position: relative;
		white-space: nowrap;
	}

	.sigap-facility-row__inactive-note {
		display: block;
		margin-top: 1px;
		font-size: var(--sigap-type-micro);
		line-height: 1;
		color: var(--sigap-muted);
		white-space: nowrap;
	}

	.sigap-facility-row__note {
		margin: var(--sigap-space-2) 0 0;
		font-size: var(--sigap-type-caption);
		color: var(--sigap-muted);
	}
</style>
