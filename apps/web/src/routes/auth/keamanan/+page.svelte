<script lang="ts">
	import AuthPanel from '$lib/citizen/AuthPanel.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Button from '$lib/ui/Button.svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { AlertTriangle, CheckCircle2, ServerCrash, ShieldCheck, ShieldOff } from 'lucide-svelte';
	import type { ActionData, PageData } from './$types';

	/**
	 * Two-factor settings: enroll (TOTP), verify the first code, disable,
	 * and regenerate backup codes.
	 *
	 * PRESENTATION ONLY. The `+page.server.ts` actions own every decision:
	 * whether the password matches, whether the code matches, whether the
	 * account is locked. This file renders the states those decisions
	 * produce — not enabled, enrolment pending, enabled, codes just
	 * (re)issued — and the actions' own outcome. It never validates a code
	 * or a password itself.
	 *
	 * Two deliberate v1 limits, stated on the page rather than hidden:
	 * there is no "trust this device" option, because the 30-day
	 * trusted-device cookie is the longest-lived credential in the config.
	 * Enrolment offers both QR scanning (rendered locally, so the secret
	 * never leaves the server) and manual secret entry.
	 */

	export let form: ActionData | undefined = undefined;
	export let data: PageData | undefined = undefined;

	$: errorMessage = form?.message ?? '';
	$: isEnabled = data?.twoFactorEnabled ?? false;
	/** Enrolment pending: the enable action returned the TOTP material. */
	$: pendingTotpURI = typeof form?.totpURI === 'string' ? form.totpURI : '';
	$: pendingSecret = typeof form?.totpSecret === 'string' ? form.totpSecret : '';
	$: pendingTotpQR = typeof form?.totpQR === 'string' ? form.totpQR : '';
	$: pendingCodes = Array.isArray(form?.backupCodes) ? (form.backupCodes as string[]) : [];
	$: pending = pendingTotpURI !== '' && pendingCodes.length > 0;
	/** Freshly regenerated codes, shown once. */
	$: regeneratedCodes = Array.isArray(form?.backupCodes) ? (form.backupCodes as string[]) : [];
	$: justRegenerated = form?.regenerated === true && regeneratedCodes.length > 0;
	$: justEnabled = form?.enabled === true;
	$: justDisabled = form?.disabled === true;

	let copied: string | null = null;

	async function copy(text: string, label: string) {
		try {
			await navigator.clipboard.writeText(text);
			copied = label;
			setTimeout(() => {
				if (copied === label) copied = null;
			}, 2000);
		} catch {
			copied = null;
		}
	}
</script>

<svelte:head>
	<title>Keamanan akun — Sigap</title>
</svelte:head>

<AuthPanel
	title="Keamanan akun"
	description="Autentikasi dua faktor menambah kode dari aplikasi autentikator Anda di samping kata sandi."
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

		{#if justEnabled}
			<div
				class="sigap-auth__notice sigap-auth__notice--success"
				style:border-radius={RADIUS.panel}
				data-testid="two-factor-enabled"
				role="status"
			>
				<span class="sigap-auth__notice-icon" aria-hidden="true">
					<Icon icon={CheckCircle2} size={20} />
				</span>
				<div>
					<p class="sigap-auth__notice-title">Autentikasi dua faktor sudah aktif.</p>
					<p class="sigap-auth__notice-hint">
						Mulai sekarang, setiap masuk meminta kode dari aplikasi autentikator Anda.
						Simpan kode cadangan Anda di tempat yang aman — kode itu satu-satunya jalan
						masuk bila aplikasi autentikator hilang.
					</p>
				</div>
			</div>
		{/if}

		{#if justDisabled}
			<div
				class="sigap-auth__notice sigap-auth__notice--success"
				style:border-radius={RADIUS.panel}
				data-testid="two-factor-disabled"
				role="status"
			>
				<span class="sigap-auth__notice-icon" aria-hidden="true">
					<Icon icon={CheckCircle2} size={20} />
				</span>
				<div>
					<p class="sigap-auth__notice-title">Autentikasi dua faktor sudah dimatikan.</p>
					<p class="sigap-auth__notice-hint">
						Kunci autentikator dan semua kode cadangan lama sudah dihapus. Mengaktifkan
						kembali akan membuat kunci dan kode yang baru.
					</p>
				</div>
			</div>
		{/if}

		{#if justRegenerated}
			<div
				class="sigap-auth__notice sigap-auth__notice--success"
				style:border-radius={RADIUS.panel}
				data-testid="backup-codes-regenerated"
				role="status"
			>
				<span class="sigap-auth__notice-icon" aria-hidden="true">
					<Icon icon={CheckCircle2} size={20} />
				</span>
				<div>
					<p class="sigap-auth__notice-title">Kode cadangan baru sudah dibuat.</p>
					<p class="sigap-auth__notice-hint">
						Semua kode cadangan lama sudah tidak berlaku. Simpan daftar baru di bawah ini —
						kode ini hanya ditampilkan sekali.
					</p>
				</div>
			</div>
			<div class="sigap-auth__codes" data-testid="backup-codes">
				{#each regeneratedCodes as code}
					<code>{code}</code>
				{/each}
			</div>
			<Button
				type="button"
				onClick={() => copy(regeneratedCodes.join('\n'), 'codes')}
			>
				{copied === 'codes' ? 'Disalin' : 'Salin semua kode'}
			</Button>
		{/if}

		{#if isEnabled}
			<div class="sigap-auth__status" data-testid="two-factor-status">
				<span class="sigap-auth__status-icon" aria-hidden="true">
					<Icon icon={ShieldCheck} size={20} />
				</span>
				<div>
					<p class="sigap-auth__status-title">Autentikasi dua faktor aktif</p>
					<p class="sigap-auth__status-hint">
						Akun {data?.userEmail ?? 'Anda'} masuk dengan kata sandi ditambah kode dari
						aplikasi autentikator.
					</p>
				</div>
			</div>

			<form method="POST" action="?/regenerate" data-testid="regenerate-form" class="sigap-auth__form">
				<Field id="regenerate-password" label="Kata sandi" required>
					<Input
						id="regenerate-password"
						name="password"
						type="password"
						autocomplete="current-password"
						required
					/>
				</Field>
				<Button type="submit">Buat ulang kode cadangan</Button>
				<p class="sigap-auth__hint">
					Membuat ulang akan mengganti semua kode cadangan lama. Gunakan ini bila daftar
					kode Anda hilang atau sudah dipakai.
				</p>
			</form>

			<form method="POST" action="?/disable" data-testid="disable-form" class="sigap-auth__form">
				<Field id="disable-password" label="Kata sandi" required>
					<Input
						id="disable-password"
						name="password"
						type="password"
						autocomplete="current-password"
						required
					/>
				</Field>
				<Button type="submit">Matikan autentikasi dua faktor</Button>
				<p class="sigap-auth__hint">
					Mematikan akan menghapus kunci autentikator dan semua kode cadangan. Tindakan ini
					tidak dapat dibatalkan — mengaktifkan kembali membuat kunci yang baru.
				</p>
			</form>
		{:else if pending}
			<div class="sigap-auth__status" data-testid="two-factor-status">
				<span class="sigap-auth__status-icon" aria-hidden="true">
					<Icon icon={ShieldOff} size={20} />
				</span>
				<div>
					<p class="sigap-auth__status-title">Pendaftaran belum selesai</p>
					<p class="sigap-auth__status-hint">
						Ikuti dua langkah di bawah ini. Autentikasi dua faktor baru aktif setelah kode
						pertama terverifikasi.
					</p>
				</div>
			</div>

			<div class="sigap-auth__step">
				<h2 class="sigap-auth__step-title">Langkah 1 — Tambahkan akun ke aplikasi autentikator</h2>
				<p class="sigap-auth__hint">
					Pindai kode QR di bawah ini dengan aplikasi autentikator Anda (Google
					Authenticator, Microsoft Authenticator, atau sejenisnya). Bila pemindai
					tidak tersedia, masukkan kunci manual di bawah ini, atau salin tautan di
					bawah kunci ke aplikasi yang mendukungnya.
				</p>
				{#if pendingTotpQR}
					<img
						class="sigap-auth__qr"
						data-testid="two-factor-qr"
						src={pendingTotpQR}
						alt="Kode QR untuk menambahkan akun ke aplikasi autentikator"
						width="200"
						height="200"
					/>
				{/if}
				<Field id="totp-secret" label="Kunci autentikator">
					<div class="sigap-auth__copy-row">
						<Input id="totp-secret" name="totp-secret" type="text" value={pendingSecret} readonly />
						<Button type="button" onClick={() => copy(pendingSecret, 'secret')}>
							{copied === 'secret' ? 'Disalin' : 'Salin'}
						</Button>
					</div>
				</Field>
				<Field id="totp-uri" label="Tautan autentikator">
					<div class="sigap-auth__copy-row">
						<Input id="totp-uri" name="totp-uri" type="text" value={pendingTotpURI} readonly />
						<Button type="button" onClick={() => copy(pendingTotpURI, 'uri')}>
							{copied === 'uri' ? 'Disalin' : 'Salin'}
						</Button>
					</div>
				</Field>
			</div>

			<div class="sigap-auth__step">
				<h2 class="sigap-auth__step-title">Langkah 2 — Simpan kode cadangan</h2>
				<p class="sigap-auth__hint">
					Kode ini satu-satunya jalan masuk bila aplikasi autentikator Anda hilang. Setiap
					kode hanya dapat dipakai sekali. Simpan di tempat yang aman — kode ini hanya
					ditampilkan sekali.
				</p>
				<div class="sigap-auth__codes" data-testid="backup-codes">
					{#each pendingCodes as code}
						<code>{code}</code>
					{/each}
				</div>
				<Button
					type="button"
					onClick={() => copy(pendingCodes.join('\n'), 'codes')}
				>
					{copied === 'codes' ? 'Disalin' : 'Salin semua kode'}
				</Button>
			</div>

			<div class="sigap-auth__step">
				<h2 class="sigap-auth__step-title">Langkah 3 — Verifikasi kode pertama</h2>
				<form method="POST" action="?/verify" data-testid="verify-form" class="sigap-auth__form">
					<input type="hidden" name="totpURI" value={pendingTotpURI} />
					<input type="hidden" name="backupCodes" value={pendingCodes.join(',')} />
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
						Masukkan kode 6 angka yang tampil di aplikasi autentikator Anda. Kode berubah
						setiap 30 detik.
					</p>
					<Button type="submit" fullWidth>Aktifkan autentikasi dua faktor</Button>
				</form>
			</div>
		{:else}
			<div class="sigap-auth__status" data-testid="two-factor-status">
				<span class="sigap-auth__status-icon" aria-hidden="true">
					<Icon icon={ShieldOff} size={20} />
				</span>
				<div>
					<p class="sigap-auth__status-title">Autentikasi dua faktor belum aktif</p>
					<p class="sigap-auth__status-hint">
						Akun {data?.userEmail ?? 'Anda'} saat ini hanya dilindungi kata sandi.
					</p>
				</div>
			</div>

			<form method="POST" action="?/enable" data-testid="enroll-form" class="sigap-auth__form">
				<Field id="enroll-password" label="Kata sandi" required>
					<Input
						id="enroll-password"
						name="password"
						type="password"
						autocomplete="current-password"
						required
					/>
				</Field>
				<Button type="submit" fullWidth>Mulai pendaftaran</Button>
				<p class="sigap-auth__hint">
					Anda akan diminta memasukkan kata sandi, lalu menambahkan akun ke aplikasi
					autentikator dan memverifikasi kode pertama.
				</p>
			</form>
		{/if}
	{/if}

	<div slot="footer">
		Kembali ke
		<a href="/auth/login">halaman masuk</a>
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

	.sigap-auth__notice--success {
		border-color: var(--sigap-primary);
	}

	.sigap-auth__notice-icon {
		display: flex;
		flex: none;
		color: var(--sigap-muted);
	}

	.sigap-auth__notice--error .sigap-auth__notice-icon {
		color: var(--sigap-danger);
	}

	.sigap-auth__notice--success .sigap-auth__notice-icon {
		color: var(--sigap-primary);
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

	.sigap-auth__hint {
		margin: 0;
		color: var(--sigap-muted);
		font-size: var(--sigap-type-caption);
		line-height: 1.5;
	}

	.sigap-auth__status {
		display: flex;
		align-items: flex-start;
		gap: var(--sigap-space-3);
		margin-bottom: var(--sigap-space-4);
		padding: var(--sigap-space-3);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-auth__status-icon {
		display: flex;
		flex: none;
		color: var(--sigap-muted);
	}

	.sigap-auth__status-title {
		margin: 0;
		font-size: var(--sigap-type-body);
		font-weight: 600;
		line-height: 1.45;
		color: var(--sigap-foreground);
	}

	.sigap-auth__status-hint {
		margin: var(--sigap-space-1) 0 0;
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
	}

	.sigap-auth__step {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-3);
		margin-bottom: var(--sigap-space-4);
	}

	.sigap-auth__step-title {
		margin: 0;
		font-size: var(--sigap-type-body);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	/*
	 * The QR stays on a white card even in dark mode: scanners need the
	 * light quiet zone around the modules, and the PNG itself is black on
	 * white. The fixed 200px box matches the rendered image size.
	 */
	.sigap-auth__qr {
		display: block;
		width: 200px;
		height: 200px;
		padding: var(--sigap-space-2);
		background-color: #fff;
		border: 1px solid var(--sigap-border-subtle);
		border-radius: var(--sigap-radius-control);
	}

	.sigap-auth__copy-row {
		display: flex;
		gap: var(--sigap-space-2);
		align-items: flex-start;
	}

	.sigap-auth__copy-row :global(input) {
		flex: 1;
		min-width: 0;
	}

	.sigap-auth__codes {
		display: grid;
		grid-template-columns: repeat(2, minmax(0, 1fr));
		gap: var(--sigap-space-2);
		margin-bottom: var(--sigap-space-3);
	}

	.sigap-auth__codes code {
		padding: var(--sigap-space-2);
		font-family: ui-monospace, monospace;
		font-size: var(--sigap-type-label);
		text-align: center;
		background-color: var(--sigap-canvas);
		border: 1px solid var(--sigap-border-subtle);
		border-radius: var(--sigap-radius-control);
	}
</style>
