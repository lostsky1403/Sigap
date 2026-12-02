<script lang="ts">
	import { RADIUS } from '$lib/design/tokens';
	import type { AdminRole, AdminUser } from '$lib/api/endpoints/admin';

	/**
	 * P-11: the global role editor for one user.
	 *
	 * The checkbox list is built from the `roles` the API returned, never
	 * from a hard-coded set: a role the client invents is a role the server
	 * 400s. The selection REPLACES the user's global roles on submit; an
	 * empty selection revokes every global role.
	 *
	 * Facility/org-scoped assignments are a different axis: they are not
	 * listed here and the server never touches them. A role the user holds
	 * only in a scoped assignment cannot be granted globally from here —
	 * the server answers 409 — because the (user, role) key allows one row
	 * per user and role.
	 */
	export let user: AdminUser;
	export let roles: AdminRole[];
	export let busy: boolean = false;
	export let submitError: string = '';
	export let onSubmit: (selected: string[]) => void = () => {};
	export let onCancel: () => void = () => {};
	/**
	 * Hide the form's own action row. Same reason as FacilityEditor: the
	 * editor is mounted as the BODY of `AdminConfirmDialog`, which already
	 * renders a Batal/Simpan pair in its footer.
	 */
	export let hideActions = false;

	/** Seeded from the user's current global roles, intersected with the known roles. */
	let selected: string[] = (user.roles ?? []).filter((name) =>
		roles.some((role) => role.name === name)
	);

	// Keyed on the user id, for the same reason as FacilityEditor: reacting
	// to the object and writing `selected` inside would be a reactive cycle.
	let seededFor: string | null = user?.id ?? null;
	$: if ((user?.id ?? null) !== seededFor) {
		seededFor = user?.id ?? null;
		selected = (user.roles ?? []).filter((name) => roles.some((role) => role.name === name));
	}

	export function submit() {
		onSubmit([...selected]);
	}

	function toggle(name: string, checked: boolean) {
		selected = checked ? [...selected, name] : selected.filter((item) => item !== name);
	}
</script>

<div class="sigap-user-role-editor">
	<p class="sigap-user-role-editor__note" role="note">
		Peran yang dipilih menjadi seluruh peran global pengguna ini. Penugasan
		dalam lingkup fasilitas atau organisasi tidak berubah.
	</p>

	{#if user.status === 'disabled'}
		<p class="sigap-user-role-editor__warning" role="alert">
			Pengguna ini dinonaktifkan; server akan menolak perubahan peran sampai
			akun diaktifkan kembali.
		</p>
	{/if}

	<fieldset class="sigap-user-role-editor__fields">
		<legend class="sigap-user-role-editor__legend">Peran global</legend>
		{#each roles as role (role.id)}
			<div class="sigap-user-role-editor__checkfield">
				<input
					type="checkbox"
					id={`user-role-${role.name}`}
					checked={selected.includes(role.name)}
					class="sigap-user-role-editor__checkfield-input"
					disabled={busy}
					on:change={(event) => toggle(role.name, event.currentTarget.checked)}
				/>
				<label class="sigap-user-role-editor__checkfield-label" for={`user-role-${role.name}`}>
					{role.name}
				</label>
				{#if role.description}
					<p class="sigap-user-role-editor__description">{role.description}</p>
				{/if}
			</div>
		{/each}
	</fieldset>

	{#if submitError}
		<p class="sigap-user-role-editor__error" role="alert">{submitError}</p>
	{/if}

	{#if !hideActions}
		<div class="sigap-user-role-editor__actions">
			<button
				type="button"
				class="sigap-user-role-editor__cancel"
				style:border-radius={RADIUS.control}
				on:click={onCancel}
			>
				Batal
			</button>
			<button
				type="button"
				class="sigap-user-role-editor__submit"
				style:border-radius={RADIUS.control}
				disabled={busy}
				on:click={submit}
			>
				{busy ? 'Menyimpan...' : 'Simpan'}
			</button>
		</div>
	{/if}
</div>

<style>
	.sigap-user-role-editor {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	.sigap-user-role-editor__note,
	.sigap-user-role-editor__warning {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-muted);
	}

	.sigap-user-role-editor__warning {
		color: var(--sigap-danger);
	}

	.sigap-user-role-editor__fields {
		margin: 0;
		padding: 0;
		border: 0;
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-3);
	}

	.sigap-user-role-editor__legend {
		padding: 0;
		margin-bottom: var(--sigap-space-2);
		font-size: var(--sigap-type-label);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-user-role-editor__checkfield {
		display: grid;
		grid-template-columns: auto 1fr;
		column-gap: var(--sigap-space-2);
		align-items: start;
	}

	.sigap-user-role-editor__checkfield-input {
		width: 16px;
		height: 16px;
		margin-top: var(--sigap-space-1);
		accent-color: var(--sigap-primary);
	}

	.sigap-user-role-editor__checkfield-input:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-user-role-editor__checkfield-label {
		font-size: var(--sigap-type-body);
		font-weight: 500;
		color: var(--sigap-foreground);
	}

	.sigap-user-role-editor__description {
		grid-column: 2;
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-muted);
	}

	.sigap-user-role-editor__error {
		margin: 0;
		font-size: var(--sigap-type-label);
		line-height: 1.45;
		color: var(--sigap-danger);
	}

	.sigap-user-role-editor__actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--sigap-space-2);
		justify-content: flex-end;
	}

	.sigap-user-role-editor__cancel,
	.sigap-user-role-editor__submit {
		height: var(--sigap-control-admin-comfortable);
		padding: 0 var(--sigap-space-4);
		font: inherit;
		font-size: var(--sigap-type-body);
		font-weight: 500;
		cursor: pointer;
	}

	.sigap-user-role-editor__cancel {
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
	}

	.sigap-user-role-editor__submit {
		color: var(--sigap-surface);
		background-color: var(--sigap-primary);
		border: 1px solid var(--sigap-primary);
	}

	.sigap-user-role-editor__submit:disabled {
		background-color: var(--sigap-muted);
		border-color: var(--sigap-muted);
		cursor: not-allowed;
	}

	.sigap-user-role-editor__cancel:focus-visible,
	.sigap-user-role-editor__submit:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
