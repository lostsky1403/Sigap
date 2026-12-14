<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import AdminStatusBadge, { activeStateIcon } from '$lib/admin/AdminStatusBadge.svelte';
	import UserRoleEditor from '$lib/admin/UserRoleEditor.svelte';
	import AdminConfirmDialog from '$lib/admin/AdminConfirmDialog.svelte';
	import AdminMutationFeedback from '$lib/admin/AdminMutationFeedback.svelte';
	import {
		disableUser,
		enableUser,
		listRoles,
		listUsers,
		updateUserRoles,
		type AdminRole,
		type AdminUser
	} from '$lib/api/endpoints/admin';
	import { runAdminMutation } from '$lib/admin/adminMutation';
	import { formatNumber } from '$lib/domain/format';
	import { RADIUS } from '$lib/design/tokens';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';

	/**
	 * P-11: the admin user directory.
	 *
	 * Before this page there was no user/role management at all: roles could
	 * only be granted via seed SQL or `cmd/bootstrap`. The table lists every
	 * application user with their GLOBAL roles; the editor replaces that
	 * global set. Facility/org-scoped assignments are never shown or
	 * touched here — they are a different axis, and the server refuses a
	 * global grant for a role the user holds only in a scoped assignment.
	 *
	 * Users are NOT created here: an account is born from Better Auth
	 * sign-up, and the provisioning hook keys by subject rather than email,
	 * so there is deliberately no "create user" control on this page.
	 *
	 * Disable/enable is the offboarding flip: a disabled account cannot
	 * sign in again and the API stops honouring its existing token
	 * immediately, while roles and history stay intact for a later
	 * re-enable. The server refuses disabling your own account and the
	 * last active super_admin; those refusals render verbatim in the
	 * confirmation dialog.
	 */
	const PAGE_SIZE = 100;

	let users: AdminUser[] = [];
	let roles: AdminRole[] = [];
	let loading = true;
	let error: ApiError | null = null;
	let rolesError: ApiError | null = null;
	let refreshing = false;
	let loadingMore = false;
	let hasMore = false;
	let loadedAt: Date | null = null;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;

	onDestroy(() => unsubscribeSession?.());

	onMount(async () => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});

		const [usersResult, rolesResult] = await Promise.all([listUsers({ limit: PAGE_SIZE }), listRoles()]);
		if (usersResult.ok) {
			users = usersResult.data;
			hasMore = usersResult.data.length === PAGE_SIZE;
			loadedAt = new Date();
		} else {
			error = usersResult.error;
		}
		if (rolesResult.ok) {
			roles = rolesResult.data;
		} else {
			rolesError = rolesResult.error;
		}
		loading = false;
	});

	async function reloadUsers() {
		const result = await listUsers({ limit: PAGE_SIZE });
		if (result.ok) {
			users = result.data;
			hasMore = result.data.length === PAGE_SIZE;
			error = null;
			loadedAt = new Date();
		} else {
			error = result.error;
		}
		loading = false;
	}

	/** Re-reads without blanking the table, so a refresh keeps rows on screen. */
	async function refreshUsers() {
		refreshing = true;
		try {
			await reloadUsers();
		} finally {
			refreshing = false;
		}
	}

	async function loadMoreUsers() {
		loadingMore = true;
		try {
			const result = await listUsers({ limit: PAGE_SIZE, offset: users.length });
			if (result.ok) {
				users = [...users, ...result.data];
				hasMore = result.data.length === PAGE_SIZE;
			} else {
				error = result.error;
			}
		} finally {
			loadingMore = false;
		}
	}

	/** The user being edited, or null. */
	let editing: AdminUser | null = null;
	let editorOpen = false;
	let saving = false;
	let saveError = '';
	let editorRef: { submit: () => void } | null = null;

	function displayName(user: AdminUser): string {
		return user.display_name?.trim() || user.email?.trim() || user.id;
	}

	function rolesLabel(user: AdminUser): string {
		const names = user.roles ?? [];
		return names.length > 0 ? names.join(', ') : 'tanpa peran';
	}

	function openEditor(user: AdminUser) {
		editing = user;
		saveError = '';
		editorOpen = true;
	}

	function closeEditor() {
		editorOpen = false;
		editing = null;
		saveError = '';
	}

	async function handleSubmit(selected: string[]) {
		if (!editing) return;
		saving = true;
		saveError = '';

		const target = editing;
		const outcome = await runAdminMutation(
			() => updateUserRoles(target.id, selected),
			{
				subject: displayName(target),
				fromLabel: rolesLabel(target),
				toLabel: selected.length > 0 ? selected.join(', ') : 'tanpa peran',
				noun: 'Pengguna',
				reload: reloadUsers
			},
			hasSession
		);

		saving = false;

		if (outcome.ok) {
			closeEditor();
			return;
		}

		// The editor keeps its selection. Closing on a refused change would
		// make the operator re-pick every role to fix one.
		if (outcome.failure) {
			saveError = outcome.failure.message;
		}
	}

	function userStateLabel(user: AdminUser): string {
		return user.status === 'active' ? 'Aktif' : 'Nonaktif';
	}

	/** The user whose status flip is being confirmed, or null. */
	let statusTarget: AdminUser | null = null;
	let statusBusy = false;
	let statusError = '';

	function requestStatusFlip(user: AdminUser) {
		statusError = '';
		statusTarget = user;
	}

	function dismissStatusFlip() {
		statusTarget = null;
		statusError = '';
	}

	/**
	 * The consequence in plain words, stated before the flip: what stops
	 * working, what is kept, and that it can be undone from this table.
	 */
	$: statusDescription = statusTarget
		? statusTarget.status === 'active'
			? `${displayName(statusTarget)} tidak akan bisa masuk lagi, dan aksesnya berhenti sekarang juga. Data dan perannya tetap tersimpan, jadi akun ini bisa diaktifkan kembali kapan saja dari tabel ini.`
			: `${displayName(statusTarget)} akan bisa masuk lagi dengan peran yang sama seperti sebelumnya.`
		: '';

	async function confirmStatusFlip() {
		const target = statusTarget;
		if (!target) return;
		const disabling = target.status === 'active';
		statusBusy = true;
		statusError = '';

		const outcome = await runAdminMutation(
			() => (disabling ? disableUser(target.id) : enableUser(target.id)),
			{
				subject: displayName(target),
				fromLabel: disabling ? 'aktif' : 'nonaktif',
				toLabel: disabling ? 'nonaktif' : 'aktif',
				noun: 'Pengguna',
				reload: reloadUsers
			},
			hasSession
		);

		statusBusy = false;

		if (outcome.ok) {
			statusTarget = null;
			return;
		}

		// Keep the dialog open with the server's refusal verbatim: a 409
		// here names the guard (own account, last super_admin), and the
		// operator needs that sentence, not a disappearing toast.
		if (outcome.failure) {
			statusError = outcome.failure.message;
		}
	}
</script>

<div class="sigap-admin-page">
	<AdminPageHeader
		title="Pengguna"
		subtitle="Pengguna aplikasi beserta peran globalnya. Akun baru lahir dari pendaftaran, bukan dari halaman ini."
	>
		<svelte:fragment slot="aside">
			<AdminFreshness
				{loadedAt}
				refreshing={refreshing}
				onRefresh={() => void refreshUsers()}
			/>
		</svelte:fragment>
	</AdminPageHeader>

	<AdminReadState
		{loading}
		{error}
		{hasSession}
		rowCount={users.length}
		emptyTitle="Belum ada pengguna"
		emptyDescription="Tidak ada pengguna yang dapat ditampilkan. Pengguna baru muncul di sini setelah mendaftar."
		onRetry={() => void reloadUsers()}
	>
		<DataTable
			caption="Pengguna beserta peran global"
			columns={[
				{ label: 'Pengguna' },
				{ label: 'Status' },
				{ label: 'Peran global', secondary: true },
				{ label: 'Aksi' }
			]}
		>
			{#each users as user (user.id)}
				<tr>
					<td>
						<span class="sigap-user-row__name">{displayName(user)}</span>
						{#if user.display_name?.trim() && user.email?.trim()}
							<span class="sigap-user-row__email">{user.email}</span>
						{/if}
					</td>
					<td>
						<AdminStatusBadge
							label={userStateLabel(user)}
							tone={user.status === 'active' ? 'success' : 'neutral'}
							size="sm"
							icon={activeStateIcon(user.status === 'active')}
						/>
					</td>
					<td class="sigap-table-col-secondary">{rolesLabel(user)}</td>
					<td class="sigap-user-row__actions">
						<button
							type="button"
							class="sigap-user-row__edit"
							style:border-radius={RADIUS.control}
							disabled={roles.length === 0 || user.status !== 'active'}
							title={user.status !== 'active'
								? 'Akun nonaktif; aktifkan kembali dulu untuk mengubah peran.'
								: roles.length === 0
									? 'Daftar peran gagal dimuat; peran tidak dapat diubah.'
									: undefined}
							on:click={() => openEditor(user)}
						>
							Ubah peran
						</button>
						<button
							type="button"
							class="sigap-user-row__edit"
							style:border-radius={RADIUS.control}
							aria-label={user.status === 'active'
								? `Nonaktifkan ${displayName(user)}`
								: `Aktifkan kembali ${displayName(user)}`}
							on:click={() => requestStatusFlip(user)}
						>
							{user.status === 'active' ? 'Nonaktifkan' : 'Aktifkan kembali'}
						</button>
					</td>
				</tr>
			{/each}
		</DataTable>

		<p class="sigap-user-row__note">
			Menampilkan {formatNumber(users.length)} pengguna. Peran yang diubah di sini
			hanya peran global; penugasan dalam lingkup fasilitas atau organisasi tidak
			berubah.
		</p>

		{#if rolesError}
			<p class="sigap-admin-inline-error" role="alert">
				Daftar peran gagal dimuat, jadi peran tidak dapat diubah. Coba muat ulang
				halaman.
			</p>
		{/if}

		{#if hasMore}
			<div class="sigap-admin-actions">
				<button
					type="button"
					class="sigap-admin-actions__primary"
					style:border-radius={RADIUS.control}
					disabled={loadingMore}
					on:click={() => void loadMoreUsers()}
				>
					{loadingMore ? 'Memuat...' : 'Muat lebih banyak'}
				</button>
			</div>
		{/if}
	</AdminReadState>
</div>

<!-- The role editor. Accessible Dialog, no window.confirm. -->
{#if editing}
	<AdminConfirmDialog
		open={editorOpen}
		title="Ubah peran pengguna"
		description="Peran global pengguna ini akan diganti dengan pilihan Anda. Penugasan dalam lingkup fasilitas atau organisasi tidak berubah. Server menolak pencabutan super_admin dari diri sendiri dan dari super_admin aktif terakhir."
		confirmLabel="Simpan"
		confirmVariant="primary"
		busy={saving}
		onCancel={closeEditor}
		onConfirm={() => editorRef?.submit()}
	>
		<UserRoleEditor
			bind:this={editorRef}
			hideActions
			user={editing}
			{roles}
			busy={saving}
			submitError={saveError}
			onSubmit={handleSubmit}
			onCancel={closeEditor}
		/>
	</AdminConfirmDialog>
{/if}

<!-- Disable/enable confirmation. Same accessible native Dialog as the
     role editor: focus is contained, Escape cancels, and the safe
     action (Batal) comes first in the footer. -->
{#if statusTarget}
	<AdminConfirmDialog
		open={true}
		title={statusTarget.status === 'active'
			? 'Nonaktifkan pengguna ini?'
			: 'Aktifkan kembali pengguna ini?'}
		description={statusDescription}
		confirmLabel={statusTarget.status === 'active' ? 'Ya, nonaktifkan' : 'Ya, aktifkan kembali'}
		confirmVariant={statusTarget.status === 'active' ? 'danger' : 'primary'}
		busy={statusBusy}
		onCancel={dismissStatusFlip}
		onConfirm={() => void confirmStatusFlip()}
	>
		{#if statusError}
			<p class="sigap-admin-inline-error" role="alert">{statusError}</p>
		{/if}
	</AdminConfirmDialog>
{/if}

<AdminMutationFeedback />

<style>
	.sigap-admin-page {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-5);
	}

	.sigap-user-row__name {
		display: block;
		color: var(--sigap-foreground);
		font-weight: 600;
	}

	.sigap-user-row__email {
		display: block;
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
	}

	.sigap-user-row__actions {
		white-space: nowrap;
	}

	.sigap-user-row__edit {
		/* The frozen compact admin control height. A 32px row action is a third
		   density the system does not have, and e2e/admin-table-density.spec.ts
		   asserts row action controls stay at or above 36px. */
		height: var(--sigap-control-admin-compact);
		padding: 0 var(--sigap-space-3);
		font: inherit;
		font-size: var(--sigap-type-label);
		font-weight: 500;
		color: var(--sigap-primary);
		background-color: var(--sigap-surface);
		/* A control boundary: these are buttons, so the essential token. */
		border: 1px solid var(--sigap-border);
		cursor: pointer;
	}

	.sigap-user-row__edit:disabled {
		color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-user-row__edit:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-user-row__note {
		margin: var(--sigap-space-3) 0 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-muted);
	}

	.sigap-admin-actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
		margin-top: var(--sigap-space-3);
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
</style>
