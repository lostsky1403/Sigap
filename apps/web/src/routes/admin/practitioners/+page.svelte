<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import AdminStatusBadge, { activeStateIcon } from '$lib/admin/AdminStatusBadge.svelte';
	import FacilityFilter from '$lib/admin/FacilityFilter.svelte';
	import PractitionerEditor from '$lib/admin/PractitionerEditor.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import {
		createPractitioner,
		getPractitionerMutationOptions,
		listFacilities,
		listPractitioners,
		updatePractitioner
	} from '$lib/api/endpoints/admin';
	import type { AdminFacility, AdminPractitioner } from '$lib/api/types/api';
	import {
		toPractitionerCreateRequest,
		toPractitionerUpdateRequest,
		type PractitionerFormValues
	} from '$lib/admin/practitionerForm';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { indexBy, facilityName } from '$lib/domain/joins';
	import { formatNumber } from '$lib/domain/format';
	import { RADIUS } from '$lib/design/tokens';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';

	/**
	 * P-12: the practitioner catalog.
	 *
	 * Scoped by the backend. `ListPractitioners` returns only the
	 * practitioners inside the caller's facility scope — a facility_admin
	 * sees their facility's practitioners, a super_admin sees all, and a
	 * caller without `practitioner.read` gets an empty list. The page
	 * renders exactly what it receives and never invents a row.
	 *
	 * Because a missing permission and an empty scope both arrive as `[]`,
	 * there is no separate "denied" pane here: an empty catalog is
	 * rendered as the ordinary empty state with copy that points a
	 * wrongly-scoped operator at their facility administrator rather than
	 * claiming a permission fact the client does not hold.
	 *
	 * Create and edit live here, in one dialog. The facility select in
	 * the create form comes from the mutation OPTIONS endpoint, which
	 * offers exactly the facilities the actor may manage at — never a
	 * facility the server would refuse. There is no delete: deactivation
	 * via the `is_active` toggle is the only removal path in v1, because
	 * deleting a practitioner would NULL every schedule and appointment
	 * naming them and destroy the "who practiced" fact the catalog
	 * exists to preserve.
	 */
	let practitioners: AdminPractitioner[] = [];
	let facilities: AdminFacility[] = [];
	let loading = true;
	let error: ApiError | null = null;
	let refreshing = false;
	let loadedAt: Date | null = null;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	let facilityFilter = '';
	let manageableFacilities: { id: string; name: string }[] = [];
	let optionsLoading = true;

	onDestroy(() => unsubscribeSession?.());

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		const [practitionerResult, facilityResult, optionsResult] = await Promise.all([
			listPractitioners(),
			listFacilities(),
			getPractitionerMutationOptions()
		]);
		if (practitionerResult.ok) {
			practitioners = practitionerResult.data;
			loadedAt = new Date();
		} else {
			error = practitionerResult.error;
		}
		if (facilityResult.ok) {
			facilities = facilityResult.data;
		}
		if (optionsResult.ok) {
			manageableFacilities = optionsResult.data.facilities;
		}
		optionsLoading = false;
		loading = false;
	});

	async function reloadPractitioners() {
		const result = await listPractitioners();
		if (result.ok) {
			practitioners = result.data;
			error = null;
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;
	}

	/** Re-reads without blanking the table, so a refresh keeps rows on screen. */
	async function refreshPractitioners() {
		refreshing = true;
		try {
			await reloadPractitioners();
		} finally {
			refreshing = false;
		}
	}

	$: facilityIndex = indexBy(facilities, (facility) => facility.id);
	$: filteredPractitioners = facilityFilter
		? practitioners.filter((practitioner) => practitioner.facility_id === facilityFilter)
		: practitioners;

	/** The create/edit dialog state. */
	let editorOpen = false;
	let editing: AdminPractitioner | null = null;
	let saving = false;
	let saveError = '';
	let editorRef: { submit: () => void } | null = null;

	function openCreate() {
		editing = null;
		saveError = '';
		editorOpen = true;
	}

	function openEdit(practitioner: AdminPractitioner) {
		editing = practitioner;
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		editing = null;
		saveError = '';
	}

	async function handleSubmit(values: PractitionerFormValues) {
		saving = true;
		saveError = '';

		// Captured once: `editing` is reassigned by closeEditor, so the
		// closure below cannot rely on the outer narrowing.
		const target = editing;

		const outcome = target
			? await runAdminMutation(
					() =>
						updatePractitioner(
							target.id,
							toPractitionerUpdateRequest(values, {
								facility_id: target.facility_id,
								display_name: target.display_name ?? '',
								role: target.role ?? '',
								is_active: target.is_active ?? true
							})
						),
					{
						subject: values.display_name.trim(),
						fromLabel: '',
						toLabel: 'praktisi diperbarui',
						noun: 'Praktisi',
						reload: reloadPractitioners
					},
					hasSession
				)
			: await runAdminMutation(
					() => createPractitioner(toPractitionerCreateRequest(values)),
					{
						subject: values.display_name.trim(),
						fromLabel: '',
						toLabel: 'praktisi baru',
						noun: 'Praktisi',
						reload: reloadPractitioners
					},
					hasSession
				);

		saving = false;

		if (outcome.ok) {
			closeEditor();
			return;
		}

		// The form keeps its input. Closing on a single refused field would make
		// the operator retype the name to fix one.
		if (outcome.failure) {
			saveError = outcome.failure.message;
		}
	}

	/**
	 * The practitioner `is_active` is a plain boolean on the wire, but the
	 * label is still paired with a glyph and never a colour alone.
	 */
	function practitionerStateLabel(active: boolean): string {
		return active ? 'Aktif' : 'Nonaktif';
	}
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Praktisi"
		subtitle="Praktisi dalam lingkup akses Anda. Jadwal menaut ke praktisi di sini, sehingga daftar jadwal dapat menyatakan siapa yang praktik."
	>
		<svelte:fragment slot="aside">
			<AdminFreshness
				{loadedAt}
				refreshing={refreshing}
				onRefresh={() => void refreshPractitioners()}
			/>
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
			Praktisi baru
		</button>
	</div>

	<FacilityFilter
		{facilities}
		selected={facilityFilter}
		visible={filteredPractitioners.length}
		total={practitioners.length}
		onSelect={(value) => (facilityFilter = value)}
	/>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={filteredPractitioners.length}
		emptyTitle="Belum ada praktisi"
		emptyDescription={facilityFilter
			? 'Tidak ada praktisi di fasilitas ini. Pilih fasilitas lain atau tambah praktisi baru.'
			: 'Tidak ada praktisi dalam lingkup akses Anda. Tambah praktisi baru, atau hubungi administrator fasilitas bila akun Anda seharusnya dapat melihat praktisi tertentu.'}
		onRetry={() => void reloadPractitioners()}
	>
		<DataTable
			caption="Praktisi dalam lingkup akses"
			columns={[
				{ label: 'Nama' },
				{ label: 'Peran / spesialisasi', secondary: true },
				{ label: 'Fasilitas', secondary: true },
				{ label: 'Status' },
				{ label: 'Aksi' }
			]}
		>
			{#each filteredPractitioners as practitioner (practitioner.id)}
				{@const active = practitioner.is_active ?? true}
				<tr>
					<td>{practitioner.display_name}</td>
					<td class="sigap-table-col-secondary">{practitioner.role || '-'}</td>
					<td class="sigap-table-col-secondary"
						>{facilityName(facilityIndex, practitioner.facility_id)}</td
					>
					<td>
						<AdminStatusBadge
							label={practitionerStateLabel(active)}
							tone={active ? 'success' : 'neutral'}
							size="sm"
							icon={activeStateIcon(active)}
						/>
					</td>
					<td>
						<button
							type="button"
							class="sigap-practitioner-row__edit"
							style:border-radius={RADIUS.control}
							on:click={() => openEdit(practitioner)}
						>
							Ubah
						</button>
					</td>
				</tr>
			{/each}
		</DataTable>

		<p class="sigap-practitioner-row__note">
			Menampilkan {formatNumber(filteredPractitioners.length)} praktisi.
		</p>
	</AdminReadState>
</div>

<!-- The create/edit form. Accessible Dialog, no window.confirm. -->
<AdminConfirmDialog
	open={editorOpen}
	title={editing ? 'Ubah praktisi' : 'Praktisi baru'}
	description={editing
		? 'Nama dan peran dapat diubah. Fasilitas tidak dapat dipindah — praktisi yang pindah fasilitas dibuat ulang sebagai entri baru.'
		: 'Praktisi baru langsung dapat ditautkan ke jadwal di fasilitasnya.'}
	confirmLabel="Simpan"
	confirmVariant="primary"
	busy={saving}
	onCancel={closeEditor}
	onConfirm={() => editorRef?.submit()}
>
	<PractitionerEditor
		bind:this={editorRef}
		hideActions
		practitioner={editing}
		facilities={manageableFacilities}
		facilitiesLoading={optionsLoading}
		facilityName={editing ? facilityName(facilityIndex, editing.facility_id) : '-'}
		busy={saving}
		submitError={saveError}
		onSubmit={handleSubmit}
		onCancel={closeEditor}
	/>
</AdminConfirmDialog>

<AdminMutationFeedback />

<style>
	.sigap-admin-page {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-5);
	}

	.sigap-admin-actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
	}

	.sigap-admin-actions__primary {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: 2.75rem;
		padding: 0 var(--sigap-space-4);
		border: 1px solid var(--sigap-color-primary);
		background: var(--sigap-color-primary);
		color: var(--sigap-color-on-primary);
		font: inherit;
		font-weight: 600;
		cursor: pointer;
	}

	.sigap-admin-actions__primary:disabled {
		cursor: not-allowed;
		opacity: 0.6;
	}

	.sigap-practitioner-row__edit {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: 2.25rem;
		padding: 0 var(--sigap-space-3);
		border: 1px solid var(--sigap-color-border);
		background: var(--sigap-color-surface);
		color: var(--sigap-color-text);
		font: inherit;
		cursor: pointer;
	}

	.sigap-practitioner-row__note {
		margin: var(--sigap-space-3) 0 0;
		color: var(--sigap-color-text-secondary);
		font-size: var(--sigap-font-size-sm);
	}
</style>
