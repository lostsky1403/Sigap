import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import type { ActionData } from './keamanan/$types';

/**
 * Two-factor settings presentation.
 *
 * Companion to `forgot-reset-presentation.test.ts`: the same rules, for the
 * page P-13 added. The server actions own every decision (whether the
 * password matches, whether the code matches, whether the account is
 * locked); this page only renders what the load function and the actions
 * decided. The load-bearing assertions are therefore about the states the
 * page must distinguish — not enabled, enrolment pending, enabled, codes
 * just (re)issued — and about the field names the actions read.
 *
 * The page takes `form` and `data` props directly, so no `$app/stores` mock
 * is needed here: the load function already turned the session into `data`.
 */

const Security = (await import('./keamanan/+page.svelte')).default;

/**
 * Fields the root layout contributes to every page's data (`+layout.server.ts`
 * merges them into `PageData`). The page under test does not read them, but
 * svelte-check requires the full shape.
 */
const baseData = { userEmail: null, hasSession: false };

const codes = [
	'Ab3dE-9x2Km',
	'Qw7Rt-Yu4Io',
	'Zx1Cv-Bn8Mk',
	'Lp0Oa-Sd5Fg',
	'Hj6Kk-Ll3Pp',
	'Mn2Bv-Cx9Za',
	'Qa8Ws-Ed4Rf',
	'Tg5Yh-Uj2Ik',
	'Ol9Pl-Ok8Ij',
	'Uh7Yg-Tf6Rd'
];
const totpURI = 'otpauth://totp/SIGAP:staff%40contoh.id?secret=JBSWY3DPEHPK3PXP&issuer=SIGAP';
// Stand-in for the PNG data URL the server helper renders; the real render
// is covered by `two-factor-qr.test.ts`. Presentation only needs a
// data-URL-shaped string to distinguish "QR present" from "QR absent".
const totpQR = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';

beforeEach(() => {
	document.body.innerHTML = '';
});

describe('two-factor settings page states', () => {
	it('withholds the forms when auth is unconfigured', async () => {
		render(Security, {
			data: { ...baseData, authConfigured: false, userEmail: null, twoFactorEnabled: false }
		});
		await waitFor(() => expect(screen.getByTestId('auth-unavailable')).toBeTruthy());
		expect(screen.queryByTestId('enroll-form')).toBeNull();
		expect(screen.queryByTestId('verify-form')).toBeNull();
		expect(screen.queryByTestId('disable-form')).toBeNull();
	});

	it('shows the enrol form and the not-enabled status when 2FA is off', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			}
		});
		await waitFor(() => expect(screen.getByTestId('enroll-form')).toBeTruthy());
		expect(screen.getByText('Autentikasi dua faktor belum aktif')).toBeTruthy();
		expect(screen.queryByTestId('verify-form')).toBeNull();
		expect(screen.queryByTestId('disable-form')).toBeNull();
		expect(screen.queryByTestId('regenerate-form')).toBeNull();
		// The enrol form posts the password the enable action reads.
		expect(
			screen.getByTestId('enroll-form').querySelector('input[name="password"]')
		).toBeTruthy();
	});

	it('shows the pending enrolment steps after enable returns the TOTP material', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: {
				step: 'verify',
				totpURI,
				totpSecret: 'JBSWY3DPEHPK3PXP',
				totpQR,
				backupCodes: codes
			}
		});
		await waitFor(() => expect(screen.getByTestId('verify-form')).toBeTruthy());
		expect(screen.getByText('Pendaftaran belum selesai')).toBeTruthy();
		// The enrolment QR is shown for scanning, with the manual secret
		// still rendered below it as the fallback.
		const qr = screen.getByTestId('two-factor-qr') as HTMLImageElement;
		expect(qr.src).toBe(totpQR);
		expect(
			(document.querySelector('input#totp-secret') as HTMLInputElement)?.value
		).toBe('JBSWY3DPEHPK3PXP');
		// All ten backup codes are shown, once.
		const codesBlock = screen.getByTestId('backup-codes');
		expect(codesBlock.querySelectorAll('code')).toHaveLength(10);
		expect(screen.queryByTestId('enroll-form')).toBeNull();
		// The verify form round-trips the enrolment material so a wrong
		// code does not lose the secret the person has not saved yet.
		const verifyForm = screen.getByTestId('verify-form');
		expect(verifyForm.querySelector('input[name="totpURI"]')).toBeTruthy();
		expect(verifyForm.querySelector('input[name="backupCodes"]')).toBeTruthy();
		expect(verifyForm.querySelector('input[name="code"]')).toBeTruthy();
	});

	it('falls back to manual entry when the QR could not be rendered', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: {
				step: 'verify',
				totpURI,
				totpSecret: 'JBSWY3DPEHPK3PXP',
				// The server answers '' when the QR could not be rendered:
				// enrolment still works from the manual secret.
				totpQR: '',
				backupCodes: codes
			}
		});
		await waitFor(() => expect(screen.getByTestId('verify-form')).toBeTruthy());
		expect(screen.queryByTestId('two-factor-qr')).toBeNull();
		expect(
			(document.querySelector('input#totp-secret') as HTMLInputElement)?.value
		).toBe('JBSWY3DPEHPK3PXP');
	});

	it('keeps the pending steps visible after a wrong verification code', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: {
				message: 'Kode tidak cocok. Periksa kode Anda, lalu coba lagi.',
				totpURI,
				totpQR,
				backupCodes: codes
				// The literal is the verify action's failure payload. It goes
				// through `unknown` because the generated ActionData union
				// only carries `{ message }` failure payloads — the
				// round-tripped enrolment material the verify action returns
				// on failure is not represented in it. The page itself reads
				// exactly these fields and type-checks against ActionData.
			} as unknown as ActionData
		});
		await waitFor(() => expect(screen.getByTestId('auth-error')).toBeTruthy());
		expect(screen.getByText('Kode tidak cocok. Periksa kode Anda, lalu coba lagi.')).toBeTruthy();
		await waitFor(() => expect(screen.getByTestId('verify-form')).toBeTruthy());
		// The QR is re-rendered from the round-tripped URI, so it stays on
		// the page after a wrong code exactly as the secret does.
		expect((screen.getByTestId('two-factor-qr') as HTMLImageElement).src).toBe(totpQR);
		expect(screen.getByTestId('backup-codes').querySelectorAll('code')).toHaveLength(10);
	});

	it('shows the enabled status with disable and regenerate forms when 2FA is on', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: true
			}
		});
		await waitFor(() => expect(screen.getByTestId('two-factor-status')).toBeTruthy());
		expect(screen.getByText('Autentikasi dua faktor aktif')).toBeTruthy();
		expect(screen.getByTestId('disable-form')).toBeTruthy();
		expect(screen.getByTestId('regenerate-form')).toBeTruthy();
		expect(screen.queryByTestId('enroll-form')).toBeNull();
		expect(screen.queryByTestId('verify-form')).toBeNull();
		// Both management forms post the password their actions read.
		expect(
			screen.getByTestId('disable-form').querySelector('input[name="password"]')
		).toBeTruthy();
		expect(
			screen.getByTestId('regenerate-form').querySelector('input[name="password"]')
		).toBeTruthy();
	});

	it('announces a successful enrolment', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: true
			},
			form: { enabled: true }
		});
		await waitFor(() => expect(screen.getByTestId('two-factor-enabled')).toBeTruthy());
		expect(screen.getByText('Autentikasi dua faktor sudah aktif.')).toBeTruthy();
	});

	it('announces a successful disable and offers enrolment again', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: { disabled: true }
		});
		await waitFor(() => expect(screen.getByTestId('two-factor-disabled')).toBeTruthy());
		expect(screen.getByText('Autentikasi dua faktor sudah dimatikan.')).toBeTruthy();
		expect(screen.getByTestId('enroll-form')).toBeTruthy();
	});

	it('shows regenerated backup codes once, with the old set dead', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: true
			},
			form: { regenerated: true, backupCodes: codes }
		});
		await waitFor(() =>
			expect(screen.getByTestId('backup-codes-regenerated')).toBeTruthy()
		);
		expect(screen.getByText('Kode cadangan baru sudah dibuat.')).toBeTruthy();
		expect(screen.getByTestId('backup-codes').querySelectorAll('code')).toHaveLength(10);
	});

	it('shows the action error as a banner and keeps the enrol form', async () => {
		render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: { message: 'Kata sandi salah.' }
		});
		await waitFor(() => expect(screen.getByTestId('auth-error')).toBeTruthy());
		expect(screen.getByText('Kata sandi salah.')).toBeTruthy();
		expect(screen.getByTestId('enroll-form')).toBeTruthy();
	});

	it('switching to the backup-code hint does not submit anything', async () => {
		const { container } = render(Security, {
			data: {
				...baseData,
				authConfigured: true,
				userEmail: 'staff@contoh.id',
				twoFactorEnabled: false
			},
			form: {
				step: 'verify',
				totpURI,
				totpSecret: 'JBSWY3DPEHPK3PXP',
				totpQR: '',
				backupCodes: codes
			}
		});
		await waitFor(() => expect(screen.getByTestId('verify-form')).toBeTruthy());
		// The copy buttons are plain buttons, not submits: clicking one must
		// not post the form. jsdom has no clipboard, so the handler no-ops.
		const copyButtons = [...container.querySelectorAll('button')].filter((button) =>
			button.textContent?.includes('Salin')
		);
		expect(copyButtons.length).toBeGreaterThan(0);
		await fireEvent.click(copyButtons[0]);
		expect(screen.getByTestId('verify-form')).toBeTruthy();
	});
});
