<script lang="ts">
	import AuthPanel from '$lib/citizen/AuthPanel.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Button from '$lib/ui/Button.svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { AlertTriangle, ServerCrash } from 'lucide-svelte';
	import type { ActionData, PageData } from './$types';

	/**
	 * The second-factor challenge after the password step.
	 *
	 * PRESENTATION ONLY. The `+page.server.ts` action owns every decision:
	 * whether the code matches, whether the account is locked, whether the
	 * challenge has expired. This file renders the two ways in — the 6-digit
	 * authenticator code, or one of the 10 backup codes — and the action's
	 * own outcome. It never validates a code itself.
	 */

	export let form: ActionData | undefined = undefined;
	export let data: PageData | undefined = undefined;

	$: errorMessage = form?.message ?? '';
	$: redirectTo = data?.redirectTo ?? '/';

	/**
	 * Which factor the person is using. The backup-code form is the way
	 * back in when the authenticator is lost; it stays behind a toggle so
	 * the common path — the 6-digit code — is the only thing on screen
	 * first, and a used backup code is spent, so it is not the default.
	 */
	let useBackupCode = false;
</script>

<svelte:head>
	<title>Verifikasi dua faktor — Sigap</title>
</svelte:head>

<AuthPanel
	title="Verifikasi dua faktor"
	description="Masukkan kode dari aplikasi autentikator Anda untuk menyelesaikan proses masuk."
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
	{:else}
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

		{#if !useBackupCode}
			<form method="POST" data-testid="totp-form" class="sigap-auth__form">
				<input type="hidden" name="method" value="totp" />
				<input type="hidden" name="redirectTo" value={redirectTo} />
				<Field id="two-factor-code" label="Kode autentikator" required>
					<Input
						id="two-factor-code"
						name="code"
						type="text"
						inputmode="numeric"
						autocomplete="one-time-code"
						placeholder="123456"
						required
					/>
				</Field>
				<p class="sigap-auth__hint">
					Kode 6 angka dari aplikasi autentikator Anda. Kode berubah setiap 30 detik.
				</p>
				<Button type="submit" fullWidth>Verifikasi dan masuk</Button>
			</form>
			<p class="sigap-auth__hint">
				Tidak bisa membuka aplikasi autentikator?
				<button type="button" class="sigap-auth__link-button" on:click={() => (useBackupCode = true)}>
					Gunakan kode cadangan
				</button>
			</p>
		{:else}
			<form method="POST" data-testid="backup-code-form" class="sigap-auth__form">
				<input type="hidden" name="method" value="backup" />
				<input type="hidden" name="redirectTo" value={redirectTo} />
				<Field id="two-factor-backup-code" label="Kode cadangan" required>
					<Input
						id="two-factor-backup-code"
						name="code"
						type="text"
						autocomplete="off"
						placeholder="XXXXX-XXXXX"
						required
					/>
				</Field>
				<p class="sigap-auth__hint">
					Satu kode cadangan hanya dapat dipakai sekali. Setelah dipakai, kode itu tidak
					berlaku lagi.
				</p>
				<Button type="submit" fullWidth>Verifikasi dan masuk</Button>
			</form>
			<p class="sigap-auth__hint">
				<button type="button" class="sigap-auth__link-button" on:click={() => (useBackupCode = false)}>
					Kembali ke kode autentikator
				</button>
			</p>
		{/if}

		<p class="sigap-auth__hint">
			Tantangan ini berlaku 10 menit. Jika sudah kedaluwarsa, masuk kembali dengan kata sandi
			Anda dari halaman masuk.
		</p>
	{/if}

	<div slot="footer">
		Bukan akun Anda?
		<a href="/auth/login">Kembali ke halaman masuk</a>
	</div>
</AuthPanel>

<style>
	/*
	 * The notice rules are the same as the other auth pages: the auth pages
	 * are one visual object, and the tokens are the single source of truth.
	 * Duplicated rather than shared because each page's rules are scoped to
	 * that component; a shared notice component would touch tested markup.
	 */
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

	.sigap-auth__hint {
		margin: 0;
		color: var(--sigap-muted);
		font-size: var(--sigap-type-caption);
		line-height: 1.5;
	}

	.sigap-auth__link-button {
		padding: 0;
		font: inherit;
		color: var(--sigap-primary);
		text-decoration: underline;
		background: none;
		border: 0;
		cursor: pointer;
	}
</style>
