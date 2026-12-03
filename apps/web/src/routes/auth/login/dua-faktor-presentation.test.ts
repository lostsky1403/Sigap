import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';

/**
 * Second-factor challenge presentation.
 *
 * Companion to `keamanan-presentation.test.ts`: the same rules, for the page
 * the login action redirects to when the account has 2FA enabled. The
 * server action owns every decision (whether the code matches, whether the
 * account is locked, whether the challenge has expired); this page only
 * renders the two ways in — the 6-digit authenticator code, or one of the
 * 10 backup codes — and the action's own outcome.
 *
 * The page takes `form` and `data` props directly, so no `$app/stores` mock
 * is needed here: the load function already turned the URL into `data`.
 */

const Challenge = (await import('./dua-faktor/+page.svelte')).default;

/**
 * Fields the root layout contributes to every page's data (`+layout.server.ts`
 * merges them into `PageData`). The page under test does not read them, but
 * svelte-check requires the full shape.
 */
const baseData = { userEmail: null, hasSession: false };

beforeEach(() => {
	document.body.innerHTML = '';
});

describe('two-factor challenge page states', () => {
	it('withholds the forms when auth is unconfigured', async () => {
		render(Challenge, {
			data: { ...baseData, authConfigured: false, redirectTo: '/' }
		});
		await waitFor(() => expect(screen.getByTestId('auth-unavailable')).toBeTruthy());
		expect(screen.queryByTestId('totp-form')).toBeNull();
		expect(screen.queryByTestId('backup-code-form')).toBeNull();
	});

	it('shows the authenticator-code form first, with the return-to path preserved', async () => {
		render(Challenge, {
			data: { ...baseData, authConfigured: true, redirectTo: '/admin' }
		});
		await waitFor(() => expect(screen.getByTestId('totp-form')).toBeTruthy());
		expect(screen.queryByTestId('backup-code-form')).toBeNull();
		expect(screen.getByText('Kode autentikator')).toBeTruthy();
		// The form posts the code and the return-to path the action reads.
		const totpForm = screen.getByTestId('totp-form');
		expect(totpForm.querySelector('input[name="code"]')).toBeTruthy();
		expect(
			(totpForm.querySelector('input[name="redirectTo"]') as HTMLInputElement)?.value
		).toBe('/admin');
		expect(
			(totpForm.querySelector('input[name="method"]') as HTMLInputElement)?.value
		).toBe('totp');
	});

	it('shows the action error as a banner and keeps the code form', async () => {
		render(Challenge, {
			data: { ...baseData, authConfigured: true, redirectTo: '/' },
			form: { message: 'Kode tidak cocok. Periksa kode Anda, lalu coba lagi.' }
		});
		await waitFor(() => expect(screen.getByTestId('auth-error')).toBeTruthy());
		expect(screen.getByText('Kode tidak cocok. Periksa kode Anda, lalu coba lagi.')).toBeTruthy();
		expect(screen.getByTestId('totp-form')).toBeTruthy();
	});

	it('switches to the backup-code form and back without submitting', async () => {
		render(Challenge, {
			data: { ...baseData, authConfigured: true, redirectTo: '/' }
		});
		await waitFor(() => expect(screen.getByTestId('totp-form')).toBeTruthy());
		await fireEvent.click(screen.getByText('Gunakan kode cadangan'));
		await waitFor(() => expect(screen.getByTestId('backup-code-form')).toBeTruthy());
		expect(screen.queryByTestId('totp-form')).toBeNull();
		expect(
			(
				screen
					.getByTestId('backup-code-form')
					.querySelector('input[name="method"]') as HTMLInputElement
			)?.value
		).toBe('backup');
		await fireEvent.click(screen.getByText('Kembali ke kode autentikator'));
		await waitFor(() => expect(screen.getByTestId('totp-form')).toBeTruthy());
		expect(screen.queryByTestId('backup-code-form')).toBeNull();
	});
});
