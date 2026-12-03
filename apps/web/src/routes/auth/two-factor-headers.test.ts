import { beforeEach, describe, expect, it, vi } from 'vitest';
import { actions as keamananActions } from './keamanan/+page.server';
import { actions as challengeActions } from './login/dua-faktor/+page.server';

/**
 * Two-factor server actions must forward the request headers.
 *
 * Every 2FA action calls `auth.api.*` directly, and Better Auth reads the
 * session (security page) or the signed `two_factor` challenge cookie
 * (challenge page) out of those headers. Without them the plugin answers
 * UNAUTHORIZED even for a signed-in account — which is exactly what the
 * P-13 scratch E2E caught: enrolment always failed with "Sesi Anda sudah
 * berakhir" while the plugin endpoint itself, called with headers, worked.
 *
 * The presentation tests mock `auth.api` blind, so they could never catch
 * this. These tests stub the API and assert the headers object the actions
 * pass is the request's own headers — same reference, not a copy.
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
	return { event, request, call: () => action(event as never) };
}

beforeEach(() => {
	vi.clearAllMocks();
	api.enableTwoFactor.mockResolvedValue({
		method: 'totp',
		totpURI,
		backupCodes
	});
	api.verifyTOTP.mockResolvedValue({});
	api.disableTwoFactor.mockResolvedValue({});
	api.generateBackupCodes.mockResolvedValue({ backupCodes });
	api.verifyBackupCode.mockResolvedValue({});
});

describe('two-factor actions forward the request headers', () => {
	it('enable passes the session headers to enableTwoFactor', async () => {
		const { event, request, call } = makeEvent(
			'/auth/keamanan?/enable',
			{ password: 'kata-sandi-benar' },
			(e) => keamananActions.enable(e)
		);
		const result = (await call()) as { step?: string; totpSecret?: string };
		expect(result.step).toBe('verify');
		expect(result.totpSecret).toBe('JBSWY3DPEHPK3PXP');
		expect(api.enableTwoFactor).toHaveBeenCalledTimes(1);
		expect(api.enableTwoFactor.mock.calls[0][0].headers).toBe(request.headers);
		expect(api.enableTwoFactor.mock.calls[0][0].body).toEqual({
			method: 'totp',
			password: 'kata-sandi-benar'
		});
		expect(event.request.headers.get('cookie')).toContain('better-auth.session_token');
	});

	it('verify passes the session headers to verifyTOTP', async () => {
		const { request, call } = makeEvent(
			'/auth/keamanan?/verify',
			{ code: '123456', totpURI, backupCodes: backupCodes.join(',') },
			(e) => keamananActions.verify(e)
		);
		const result = (await call()) as { enabled?: boolean };
		expect(result.enabled).toBe(true);
		expect(api.verifyTOTP).toHaveBeenCalledTimes(1);
		expect(api.verifyTOTP.mock.calls[0][0].headers).toBe(request.headers);
		expect(api.verifyTOTP.mock.calls[0][0].body).toEqual({ code: '123456' });
	});

	it('disable passes the session headers to disableTwoFactor', async () => {
		const { request, call } = makeEvent(
			'/auth/keamanan?/disable',
			{ password: 'kata-sandi-benar' },
			(e) => keamananActions.disable(e)
		);
		const result = (await call()) as { disabled?: boolean };
		expect(result.disabled).toBe(true);
		expect(api.disableTwoFactor).toHaveBeenCalledTimes(1);
		expect(api.disableTwoFactor.mock.calls[0][0].headers).toBe(request.headers);
	});

	it('regenerate passes the session headers to generateBackupCodes', async () => {
		const { request, call } = makeEvent(
			'/auth/keamanan?/regenerate',
			{ password: 'kata-sandi-benar' },
			(e) => keamananActions.regenerate(e)
		);
		const result = (await call()) as { regenerated?: boolean; backupCodes?: string[] };
		expect(result.regenerated).toBe(true);
		expect(result.backupCodes).toHaveLength(10);
		expect(api.generateBackupCodes).toHaveBeenCalledTimes(1);
		expect(api.generateBackupCodes.mock.calls[0][0].headers).toBe(request.headers);
	});

	it('challenge passes the challenge headers to verifyTOTP', async () => {
		const { request, call } = makeEvent(
			'/auth/login/dua-faktor',
			{ method: 'totp', code: '123456', redirectTo: '/' },
			(e) => challengeActions.default(e)
		);
		// Success ends in a 303 redirect to the return-to path.
		let thrown: { status?: number; location?: string } | undefined;
		try {
			await call();
		} catch (err) {
			thrown = err as { status?: number; location?: string };
		}
		expect(thrown?.status).toBe(303);
		expect(thrown?.location).toBe('/');
		expect(api.verifyTOTP).toHaveBeenCalledTimes(1);
		expect(api.verifyTOTP.mock.calls[0][0].headers).toBe(request.headers);
		expect(api.verifyTOTP.mock.calls[0][0].body).toEqual({ code: '123456' });
	});

	it('challenge passes the challenge headers to verifyBackupCode', async () => {
		const { request, call } = makeEvent(
			'/auth/login/dua-faktor',
			{ method: 'backup', code: 'Ab3dE-9x2Km', redirectTo: '/' },
			(e) => challengeActions.default(e)
		);
		let thrown: { status?: number; location?: string } | undefined;
		try {
			await call();
		} catch (err) {
			thrown = err as { status?: number; location?: string };
		}
		expect(thrown?.status).toBe(303);
		expect(api.verifyBackupCode).toHaveBeenCalledTimes(1);
		expect(api.verifyBackupCode.mock.calls[0][0].headers).toBe(request.headers);
		expect(api.verifyBackupCode.mock.calls[0][0].body).toEqual({ code: 'Ab3dE-9x2Km' });
	});
});
