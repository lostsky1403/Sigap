<script lang="ts">
	import { page } from '$app/stores';
	import { RADIUS } from '$lib/design/tokens';

	/**
	 * Root error page (P-21).
	 *
	 * Before this file existed, an unknown URL or an unhandled failure fell
	 * through to SvelteKit's built-in error page: English, technical, and with
	 * no way back into the product. This replaces it with plain Indonesian and
	 * a clear next step.
	 *
	 * Three deliberate choices:
	 *
	 * 1. The raw `$page.error.message` is never rendered. It is written for
	 *    developers ("Not Found", upstream failures, internals) and a visitor
	 *    cannot act on it. The copy below is derived from the status alone.
	 * 2. 404 is distinguished from everything else, because the honest next
	 *    step differs: a missing page will still be missing on retry, while a
	 *    server failure might succeed. Retry is only offered where it can work.
	 * 3. It stands alone. A root error renders inside the root layout but
	 *    outside the admin shell, so nothing here may assume either chrome —
	 *    the page carries its own container, heading, and actions.
	 */
	$: status = $page.status;
	$: isNotFound = status === 404;
	$: isServerError = status >= 500;

	$: title = isNotFound
		? 'Halaman tidak ditemukan'
		: isServerError
			? 'Ada gangguan di layanan kami'
			: 'Halaman tidak dapat dibuka';

	$: message = isNotFound
		? 'Alamat yang Anda buka tidak ada atau sudah dipindahkan. Periksa kembali alamatnya, atau kembali ke beranda untuk melanjutkan.'
		: isServerError
			? 'Maaf, layanan kami sedang bermasalah. Data Anda aman. Silakan coba lagi sebentar lagi.'
			: 'Halaman ini tidak dapat dibuka saat ini. Silakan kembali ke beranda untuk melanjutkan.';

	function retry() {
		window.location.reload();
	}
</script>

<svelte:head>
	<title>{title} | SIGAP</title>
</svelte:head>

<div class="sigap-page">
	<div class="sigap-error-page" style:border-radius={RADIUS.panel}>
		<div class="sigap-rule" aria-hidden="true"></div>
		<p class="sigap-eyebrow">SIGAP</p>
		<h1 class="sigap-page-title">{title}</h1>
		<p class="sigap-error-page__message">{message}</p>
		<div class="sigap-error-page__actions">
			<a class="sigap-error-page__home" href="/">Kembali ke beranda</a>
			{#if !isNotFound}
				<button class="sigap-error-page__retry" type="button" on:click={retry}>Coba lagi</button>
			{/if}
		</div>
	</div>
</div>

<style>
	.sigap-error-page {
		display: flex;
		flex-direction: column;
		align-items: flex-start;
		gap: 12px;
		max-width: 620px;
		padding: 32px 24px;
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-error-page__message {
		margin: 0;
		max-width: 52ch;
		font-size: 15px;
		line-height: 1.6;
		color: var(--sigap-muted);
	}

	.sigap-error-page__actions {
		display: flex;
		flex-wrap: wrap;
		gap: 12px;
		align-items: center;
		margin-top: 8px;
	}

	/*
	 * Both actions are native elements — a link for navigation, a button for
	 * retry — sized past the 24px minimum target, with a visible focus ring
	 * for keyboard users.
	 */
	.sigap-error-page__home,
	.sigap-error-page__retry {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: 44px;
		padding: 10px 20px;
		border-radius: 8px;
		font-size: 15px;
		font-weight: 600;
		cursor: pointer;
	}

	.sigap-error-page__home {
		background-color: var(--sigap-primary);
		color: var(--sigap-on-primary);
		text-decoration: none;
	}

	.sigap-error-page__retry {
		background-color: var(--sigap-surface);
		color: var(--sigap-foreground);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-error-page__home:focus-visible,
	.sigap-error-page__retry:focus-visible {
		outline: 3px solid var(--sigap-primary);
		outline-offset: 3px;
	}
</style>
