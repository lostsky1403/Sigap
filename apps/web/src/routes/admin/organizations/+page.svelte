<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import AdminStatusBadge, { activeStateIcon } from '$lib/admin/AdminStatusBadge.svelte';
	import OrganizationEditor from '$lib/admin/OrganizationEditor.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import {
		createOrganization,
		listOrganizations,
		type AdminOrganization
	} from '$lib/api/endpoints/admin';
	import {
		toOrganizationCreateRequest,
		type OrganizationFormValues
	} from '$lib/admin/organizationForm';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { formatNumber } from '$lib/domain/format';
	import { RADIUS } from '$lib/design/tokens';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';

	/**
	 * T-regional: the organization directory.
	 *
	 * Scoped by the backend. `ListOrganizations` returns only the
	 * organizations inside the caller's organization scope — an org-scoped
	 * `organization_admin` sees its one org, a `regional_admin`/`super_admin`
	 * sees all, and a caller without `organization.read` gets an empty list. The
	 * page renders exactly what it receives and never invents a row, so the
	 * directory is the backend's answer, not a client-side reconstruction.
	 *
	 * Because a missing permission and an empty scope both arrive as `[]`, there
	 * is no separate "denied" pane here: an empty directory is rendered as the
	 * ordinary empty state with copy that points a wrongly-scoped operator at
	 * their regional administrator rather than claiming a permission fact the
	 * client does not hold.
	 *
	 * P-11: creation lives here. Only a caller with `organization.manage`
	 * and unrestricted scope (a global super_admin in production) can create;
	 * everyone else gets the server's 403 as an inline form error, and the
	 * button is offered to all readers because the client holds no
	 * authorization fact of its own.
	 */
	let organizations: AdminOrganization[] = [];
	let loading = true;
	let error: ApiError | null = null;
	let refreshing = false;
	let loadedAt: Date | null = null;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	onDestroy(() => unsubscribeSession?.());

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		const result = await listOrganizations();
		if (result.ok) {
			organizations = result.data;
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;
	});

	async function reloadOrganizations() {
		const result = await listOrganizations();
		if (result.ok) {
			organizations = result.data;
			error = null;
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;
	}

	/** Re-reads without blanking the table, so a refresh keeps rows on screen. */
	async function refreshOrganizations() {
		refreshing = true;
		try {
			await reloadOrganizations();
		} finally {
			refreshing = false;
		}
	}

	/** The create form state. Creation is the only mutation on this page; edits live on the detail page. */
	let editorOpen = false;
	let saving = false;
	let saveError = '';
	let editorRef: { submit: () => void } | null = null;

	function openCreate() {
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		saveError = '';
	}

	async function handleSubmit(values: OrganizationFormValues) {
		saving = true;
		saveError = '';

		const outcome = await runAdminMutation(
			() => createOrganization(toOrganizationCreateRequest(values)),
			{
				subject: values.name.trim(),
				fromLabel: '',
				toLabel: 'organisasi baru',
				noun: 'Organisasi',
				reload: reloadOrganizations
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
	 * The org `is_active` is a plain boolean on the wire, but the label is still
	 * paired with a glyph and never a colour alone.
	 */
	function orgStateLabel(active: boolean): string {
		return active ? 'Aktif' : 'Nonaktif';
	}
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Organisasi"
		subtitle="Organisasi dalam lingkup akses Anda. Daftar ini hanya memuat organisasi yang diberikan kepada akun Anda."
	>
		<svelte:fragment slot="aside">
			<AdminFreshness
				{loadedAt}
				refreshing={refreshing}
				onRefresh={() => void refreshOrganizations()}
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
			Organisasi baru
		</button>
	</div>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={organizations.length}
		emptyTitle="Belum ada organisasi"
		emptyDescription="Tidak ada organisasi dalam lingkup akses Anda. Hubungi administrator regional bila akun Anda seharusnya dapat melihat organisasi tertentu."
		onRetry={() => void reloadOrganizations()}
	>
		<DataTable
			caption="Organisasi dalam lingkup akses"
			columns={[
				{ label: 'Nama' },
				{ label: 'Wilayah', secondary: true },
				{ label: 'Status' }
			]}
		>
			{#each organizations as organization (organization.id)}
				{@const active = organization.is_active}
				<tr>
					<td>
						<a
							class="sigap-org-row__name"
							href={`/admin/organizations/${organization.id}`}
						>
							{organization.name}
						</a>
					</td>
					<td class="sigap-table-col-secondary">{organization.region || '-'}</td>
					<td>
						<AdminStatusBadge
							label={orgStateLabel(active)}
							tone={active ? 'success' : 'neutral'}
							size="sm"
							icon={activeStateIcon(active)}
						/>
					</td>
				</tr>
			{/each}
		</DataTable>

		<p class="sigap-org-row__note">
			Menampilkan {formatNumber(organizations.length)} organisasi.
		</p>
	</AdminReadState>
</div>

<!-- The create form. Accessible Dialog, no window.confirm. -->
<AdminConfirmDialog
	open={editorOpen}
	title="Organisasi baru"
	description="Organisasi baru langsung dapat menaungi fasilitas. Nama organisasi harus unik."
	confirmLabel="Simpan"
	confirmVariant="primary"
	busy={saving}
	onCancel={closeEditor}
	onConfirm={() => editorRef?.submit()}
>
	<OrganizationEditor
		bind:this={editorRef}
		hideActions
		organization={null}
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

	.sigap-org-row__name {
		color: var(--sigap-primary-strong);
		font-weight: 600;
		text-decoration: none;
	}

	.sigap-org-row__name:hover {
		text-decoration: underline;
	}

	.sigap-org-row__note {
		margin: var(--sigap-space-3) 0 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-muted);
	}
</style>