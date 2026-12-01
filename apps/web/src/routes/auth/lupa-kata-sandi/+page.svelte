<script lang="ts">
	import AuthPanel from '$lib/citizen/AuthPanel.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Button from '$lib/ui/Button.svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { AlertTriangle, CheckCircle2, ServerCrash } from 'lucide-svelte';
	import type { ActionData, PageData } from './$types';

	export let form: ActionData | undefined = undefined;
	export let data: PageData | undefined = undefined;

	$: sent = Boolean(form?.sent);
	$: errorMessage = form?.message ?? '';
</script>

<svelte:head>
	<title>Lupa kata sandi — Sigap</title>
</svelte:head>

<AuthPanel
	title="Lupa kata sandi"
	description="Masukkan alamat email akun Anda. Kami akan mengirim tautan untuk mengatur kata sandi baru."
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
	{:else if !data?.mailAvailable}
		<div
			class="sigap-auth__notice"
			style:border-radius={RADIUS.panel}
			data-testid="mail-unavailable"
			role="alert"
		>
			<span class="sigap-auth__notice-icon" aria-hidden="true">
				<Icon icon={AlertTriangle} size={20} />
			</span>
			<div>
				<p class="sigap-auth__notice-title">
					Layanan atur ulang kata sandi lewat email belum tersedia.
				</p>
				<p class="sigap-auth__notice-hint">
					Lingkungan ini belum memiliki pengiriman email. Silakan hubungi petugas di fasilitas
					Anda untuk bantuan.
				</p>
			</div>
		</div>
	{:else if sent}
		<div
			class="sigap-auth__notice sigap-auth__notice--success"
			style:border-radius={RADIUS.panel}
			data-testid="forgot-sent"
			role="status"
		>
			<span class="sigap-auth__notice-icon" aria-hidden="true">
				<Icon icon={CheckCircle2} size={20} />
			</span>
			<div>
				<p class="sigap-auth__notice-title">
					Jika alamat email ini terdaftar, tautan atur ulang kata sandi telah dikirim.
				</p>
				<p class="sigap-auth__notice-hint">
					Periksa kotak masuk Anda — tautan berlaku satu jam dan hanya dapat dipakai sekali. Jika
					tidak ada email, periksa juga folder spam.
				</p>
			</div>
		</div>
	{:else}
		<form method="POST" data-testid="forgot-form" class="sigap-auth__form">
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
			<Field id="forgot-email" label="Email" required>
				<Input
					id="forgot-email"
					name="email"
					type="email"
					autocomplete="email"
					placeholder="siti@contoh.id"
					required
				/>
			</Field>
			<Button type="submit" fullWidth>Kirim tautan atur ulang</Button>
			{#if data?.isLocal}
				<p class="sigap-auth__hint">
					Mode pengembangan: tautan tercatat di `.local-preview/mail.log`.
				</p>
			{/if}
		</form>
	{/if}

	<div slot="footer">
		Ingat kata sandi Anda?
		<a href="/auth/login">Masuk</a>
	</div>
</AuthPanel>

<style>
	/*
	 * The notice rules are the same as `AuthForms.svelte`: the auth pages are
	 * one visual object, and the tokens are the single source of truth.
	 * Duplicated rather than shared because AuthForms' rules are scoped to
	 * that component; a shared notice component would touch its tested markup.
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
</style>
