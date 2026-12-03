import { beforeEach, describe, expect, it, vi } from 'vitest';
import { actions as keamananActions } from './keamanan/+page.server';
import { totpQrDataUrl } from '$lib/server/two-factor-qr';

/**
 * Two-factor enrolment QR code.
 *
 * The enrolment QR is rendered server-side from the `otpauth://` URI with
 * the `qrcode` package — no external QR service ever sees the secret.
 * `enable` returns the QR as a PNG data URL alongside the URI, the secret
 * and the backup codes; a failed `verify` re-renders it from the
 * round-tripped URI so the QR stays on the page after a wrong code, exactly
 * as the manual secret does. A QR failure must never block enrolment: the
 * helper answers '' and the page falls back to manual entry.
 *
 * Same mocks as `two-factor-headers.test.ts`: the real Better Auth instance
 * is stubbed, the rate limiter always allows, and the actions are called
 * with a real `Request` so `request.formData()` works.
 */

const { api } = vi.hoisted(() => ({
	api: {
		enableTwoFactor: vi.fn(),
		verifyTOTP: vi.fn(),
		disableTwoFactor: vi.fn(),
		generateBackupCodes: vi.fn(),
		verifyBackupCode: vi.fn()
	}
}));

vi.mock('$lib/server/auth.better', () => ({
	auth: { api },
	betterAuthConfigured: () => true
}));

vi.mock('$lib/server/rate-limit', () => ({
	allowTwoFactor: () => true
}));

const backupCodes = [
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
const PNG_PREFIX = 'data:image/png;base64,';

function makeEvent(
	path: string,
	fields: Record<string, string>,
	action: (event: never) => unknown
) {
	const params = new URLSearchParams();
	for (const [key, value] of Object.entries(fields)) params.append(key, value);
	// URL-encoded string body, not a FormData object: the jsdom FormData
	// is not the one undici's Request recognises, so a FormData body loses
	// its multipart content-type and `request.formData()` throws.
	const request = new Request(`http://localhost${path}`, {
		method: 'POST',
		headers: {
			cookie: 'better-auth.session_token=test-session',
			'content-type': 'application/x-www-form-urlencoded'
		},
		body: params.toString()
	});
	const event = {
		request,
		locals: { auth: {} },
		getClientAddress: () => '127.0.0.1'
	};
	return { event, call: () => action(event as never) };
}

beforeEach(() => {
	vi.clearAllMocks();
	api.enableTwoFactor.mockResolvedValue({
		method: 'totp',
		totpURI,
		backupCodes
	});
	api.verifyTOTP.mockResolvedValue({});
});

describe('totpQrDataUrl', () => {
	it('renders the otpauth URI as a PNG data URL', async () => {
		const qr = await totpQrDataUrl(totpURI);
		expect(qr.startsWith(PNG_PREFIX)).toBe(true);
		expect(qr.length).toBeGreaterThan(PNG_PREFIX.length + 100);
	});

	it('is deterministic for the same URI', async () => {
		expect(await totpQrDataUrl(totpURI)).toBe(await totpQrDataUrl(totpURI));
	});

	it('answers empty for an empty URI', async () => {
		expect(await totpQrDataUrl('')).toBe('');
	});

	it('answers empty for a non-otpauth URI', async () => {
		expect(await totpQrDataUrl('https://contoh.id/qr')).toBe('');
	});

	it('answers empty for a malformed otpauth URI', async () => {
		expect(await totpQrDataUrl('otpauth://%')).toBe('');
		expect(await totpQrDataUrl('otpauth://')).toBe('');
	});
});

describe('two-factor actions carry the enrolment QR', () => {
	it('enable returns the QR alongside the URI, secret and codes', async () => {
		const { call } = makeEvent(
			'/auth/keamanan?/enable',
			{ password: 'kata-sandi-benar' },
			(e) => keamananActions.enable(e)
		);
		const result = (await call()) as { totpQR?: string; totpURI?: string };
		expect(result.totpURI).toBe(totpURI);
		expect(result.totpQR?.startsWith(PNG_PREFIX)).toBe(true);
		// The QR the action returns is the one the helper renders.
		expect(result.totpQR).toBe(await totpQrDataUrl(totpURI));
	});

	it('verify re-renders the QR from the round-tripped URI after a wrong code', async () => {
		api.verifyTOTP.mockRejectedValue({
			statusCode: 401,
			body: { code: 'INVALID_CODE' }
		});
		const { call } = makeEvent(
			'/auth/keamanan?/verify',
			{ code: '000000', totpURI, backupCodes: backupCodes.join(',') },
			(e) => keamananActions.verify(e)
		);
		const result = (await call()) as {
			status: number;
			data: { message?: string; totpURI?: string; totpQR?: string; backupCodes?: string[] };
		};
		expect(result.status).toBe(401);
		expect(result.data.message).toBe('Kode tidak cocok. Periksa kode Anda, lalu coba lagi.');
		expect(result.data.totpURI).toBe(totpURI);
		expect(result.data.totpQR).toBe(await totpQrDataUrl(totpURI));
		expect(result.data.backupCodes).toHaveLength(10);
	});

	it('verify keeps the QR when the code format itself is rejected', async () => {
		const { call } = makeEvent(
			'/auth/keamanan?/verify',
			{ code: '12', totpURI, backupCodes: backupCodes.join(',') },
			(e) => keamananActions.verify(e)
		);
		const result = (await call()) as {
			status: number;
			data: { message?: string; totpQR?: string };
		};
		expect(result.status).toBe(400);
		expect(result.data.message).toBe('Kode autentikator terdiri dari 6 angka.');
		expect(result.data.totpQR).toBe(await totpQrDataUrl(totpURI));
	});
});
