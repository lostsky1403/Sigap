<script lang="ts">
	import AuthPanel from '$lib/citizen/AuthPanel.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Button from '$lib/ui/Button.svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { AlertTriangle, Eye, EyeOff, ServerCrash } from 'lucide-svelte';
	import type { ActionData, PageData } from './$types';

	export let form: ActionData | undefined = undefined;
	export let data: PageData | undefined = undefined;

	let showPassword = false;
	let showConfirm = false;

	// Same classification as AuthForms: only the confirmation mismatch is
	// attributed to a field. Everything else is about the link or the service
	// as a whole, and belongs in a banner.
	$: confirmInvalid = form?.message === 'Konfirmasi kata sandi tidak sama.';
	$: errorMessage = confirmInvalid ? '' : (form?.message ?? '');
	$: confirmDescribedBy = confirmInvalid ? 'reset-confirm-error' : '';
</script>

<svelte:head>
	<title>Atur ulang kata sandi — Sigap</title>
</svelte:head>

<AuthPanel
	title="Atur ulang kata sandi"
	description="Masukkan kata sandi baru untuk akun Anda."
>
	{#if !data?.authConfigured}
		<div
			class="sigap-auth__notice"
			style:border-radius={RADIUS.panel}
			data-testid="auth-unavailable"
			role="alert"
		>
			<span class="sigap-auth__notice-icon" aria-hidden="true">
				<Icon icon={ServerCrash} size={20} />
			</span>
			<div>
				<p class="sigap-auth__notice-title">Masuk gagal karena terjadi gangguan pada layanan.</p>
				<p class="sigap-auth__notice-hint">Silakan coba lagi dalam beberapa saat.</p>
			</div>
		</div>
	{:else if data?.invalid}
		<div
			class="sigap-auth__notice sigap-auth__notice--error"
			style:border-radius={RADIUS.panel}
			data-testid="reset-invalid"
			role="alert"
		>
			<span class="sigap-auth__notice-icon" aria-hidden="true">
				<Icon icon={AlertTriangle} size={20} />
			</span>
			<div>
				<p class="sigap-auth__notice-title">
					Tautan atur ulang tidak valid atau sudah kedaluwarsa.
				</p>
				<p class="sigap-auth__notice-hint">
					Tautan hanya berlaku satu jam dan hanya dapat dipakai sekali. Silakan
					<a href="/auth/lupa-kata-sandi" class="sigap-auth__inline-link">minta tautan baru</a>.
				</p>
			</div>
		</div>
	{:else}
		<form method="POST" data-testid="reset-form" class="sigap-auth__form">
			{#if errorMessage}
				<div
					class="sigap-auth__notice sigap-auth__notice--error"
					style:border-radius={RADIUS.panel}
					data-testid="auth-error"
					role="alert"
				>
					<span class="sigap-auth__notice-icon" aria-hidden="true">
						<Icon icon={AlertTriangle} size={20} />
					</span>
					<p class="sigap-auth__notice-title">{errorMessage}</p>
				</div>
			{/if}
			<input type="hidden" name="token" value={data?.token ?? ''} />
			<Field id="reset-password" label="Kata sandi baru" helper="Minimal 8 karakter." required>
				<div class="sigap-auth__password-field">
					<Input
						id="reset-password"
						name="password"
						type={showPassword ? 'text' : 'password'}
						autocomplete="new-password"
						placeholder="Kata sandi baru"
						required
					/>
					<button
						type="button"
						class="sigap-auth__password-toggle"
						aria-label={showPassword ? 'Sembunyikan sandi' : 'Tampilkan sandi'}
						aria-pressed={showPassword}
						on:click={() => (showPassword = !showPassword)}
					>
						{#if showPassword}
							<EyeOff size={18} aria-hidden="true" />
						{:else}
							<Eye size={18} aria-hidden="true" />
						{/if}
					</button>
				</div>
			</Field>
			<Field
				id="reset-confirm"
				label="Konfirmasi kata sandi baru"
				helper={confirmInvalid ? '' : 'Ketik ulang kata sandi.'}
				error={confirmInvalid ? (form?.message ?? '') : ''}
				required
			>
				<div class="sigap-auth__password-field">
					<Input
						id="reset-confirm"
						name="confirm"
						type={showConfirm ? 'text' : 'password'}
						autocomplete="new-password"
						placeholder="Ketik ulang kata sandi"
						describedBy={confirmDescribedBy}
						invalid={confirmInvalid}
						required
					/>
					<button
						type="button"
						class="sigap-auth__password-toggle"
						aria-label={showConfirm ? 'Sembunyikan sandi' : 'Tampilkan sandi'}
						aria-pressed={showConfirm}
						on:click={() => (showConfirm = !showConfirm)}
					>
						{#if showConfirm}
							<EyeOff size={18} aria-hidden="true" />
						{:else}
							<Eye size={18} aria-hidden="true" />
						{/if}
					</button>
				</div>
			</Field>
			<Button type="submit" fullWidth>Ubah kata sandi</Button>
		</form>
	{/if}

	<div slot="footer">
		Ingat kata sandi Anda?
		<a href="/auth/login">Masuk</a>
	</div>
</AuthPanel>

<style>
	/* Same notice/form rules as `AuthForms.svelte` — see the forgot-password
	   page for why the rules are duplicated instead of shared. */
	.sigap-auth__form {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	.sigap-auth__notice {
		display: flex;
		align-items: flex-start;
		gap: var(--sigap-space-3);
		margin-bottom: var(--sigap-space-4);
		padding: var(--sigap-space-3);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-auth__notice--error {
		border-color: var(--sigap-danger);
	}

	.sigap-auth__notice-icon {
		display: flex;
		flex: none;
		color: var(--sigap-muted);
	}

	.sigap-auth__notice--error .sigap-auth__notice-icon {
		color: var(--sigap-danger);
	}

	.sigap-auth__notice-title {
		margin: 0;
		font-size: var(--sigap-type-body);
		line-height: 1.45;
		color: var(--sigap-foreground);
	}

	.sigap-auth__notice-hint {
		margin: var(--sigap-space-1) 0 0;
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
	}

	.sigap-auth__inline-link {
		color: var(--sigap-primary);
		font-weight: 600;
		text-decoration: underline;
	}

	/* Show/hide toggle for the password fields. `Input` has no suffix slot,
	   so the button is positioned over the input's right padding instead.
	   The toggle is a button, not a link: it changes state, it navigates
	   nowhere. */
	.sigap-auth__password-field {
		position: relative;
		display: flex;
		align-items: center;
	}

	.sigap-auth__password-field :global(.sigap-input) {
		padding-right: calc(var(--sigap-space-4) + 24px);
	}

	.sigap-auth__password-toggle {
		position: absolute;
		right: var(--sigap-space-2);
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 32px;
		height: 32px;
		padding: 0;
		border: none;
		border-radius: var(--sigap-radius-control);
		background: transparent;
		color: var(--sigap-muted);
		cursor: pointer;
	}

	.sigap-auth__password-toggle:hover {
		color: var(--sigap-foreground);
		background: var(--sigap-surface-sunken);
	}

	.sigap-auth__password-toggle:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}
</style>
