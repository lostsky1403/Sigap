import { fail, redirect } from '@sveltejs/kit';
import type { Actions, PageServerLoad } from './$types';
import { auth, betterAuthConfigured } from '$lib/server/auth.better';
import { allowTwoFactor } from '$lib/server/rate-limit';
import { totpQrDataUrl } from '$lib/server/two-factor-qr';
import { describeTwoFactorError } from '$lib/server/two-factor-errors';

/**
 * The two-factor settings page: enroll (TOTP), verify the first code,
 * disable, and regenerate backup codes.
 *
 * The page is for a signed-in account only. The load redirects to the
 * sign-in form when there is no session; the actions refuse the same way
 * (503 when Better Auth is unconfigured, 401-shaped honest messages when
 * the session is gone), so a direct POST cannot enroll or disable 2FA for
 * someone else's account.
 *
 * Named actions, one per form, so each form's intent is explicit and no
 * hidden `intent` field has to be trusted:
 *
 * - `enable` — password → returns the TOTP URI, the secret parsed out of
 *   it, the 10 backup codes, and the enrolment QR code as a PNG data URL.
 *   Nothing is active yet: the row is stored unverified and
 *   `twoFactorEnabled` stays false until `verify` succeeds.
 * - `verify` — 6-digit code → flips the row verified and the account
 *   enabled. The enrollment material (URI + codes) is round-tripped
 *   through hidden fields so a wrong code does not lose the secret the
 *   person has not saved yet; it is already rendered on the page as text
 *   and as a QR code, so the hidden fields add no new exposure. The QR
 *   is re-rendered from the round-tripped URI on a failed verify, so it
 *   stays on the page after a wrong code.
 * - `disable` — password → deletes the two-factor row outright (secret
 *   AND remaining codes) and clears `twoFactorEnabled`. Destructive by
 *   design: re-enabling issues a brand-new secret and code list.
 * - `regenerate` — password → replaces the stored backup-code set; every
 *   previously issued code dies at that moment. Only when 2FA is enabled.
 */
export const load: PageServerLoad = ({ locals, url }) => {
	if (!locals.session) {
		redirect(303, `/auth/login?redirectTo=${encodeURIComponent(url.pathname)}`);
	}
	// `userEmail` is deliberately NOT re-declared here: the root layout
	// already provides it (string | null), and re-declaring it would narrow
	// the type to string and shadow the parent's.
	return {
		authConfigured: betterAuthConfigured(),
		twoFactorEnabled: Boolean(
			(locals.session.user as { twoFactorEnabled?: unknown } | null)?.twoFactorEnabled
		)
	};
};

/** The TOTP secret, parsed out of the `otpauth://` URI the plugin returns. */
function totpSecretFromUri(totpURI: string): string {
	try {
		return new URL(totpURI).searchParams.get('secret') ?? '';
	} catch {
		return '';
	}
}

function backupCodesFromForm(data: FormData): string[] {
	const raw = String(data.get('backupCodes') ?? '');
	if (!raw) return [];
	return raw
		.split(',')
		.map((code) => code.trim())
		.filter(Boolean);
}

export const actions: Actions = {
	async enable(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowTwoFactor(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const password = String(data.get('password') ?? '');
		if (!password) {
			return fail(400, { message: 'Kata sandi wajib diisi.' });
		}
		try {
			// `method` defaults to TOTP inside the plugin; it is passed
			// explicitly so a future default change cannot silently switch
			// enrolment to the OTP factor, which has no delivery channel.
			const result = await auth.api.enableTwoFactor({
				headers: request.headers,
				body: { method: 'totp', password }
			});
			// The return type is a union over the method: narrow to the
			// TOTP arm before reading the URI and codes. An `otp` answer
			// here would mean the method argument did not take effect, which
			// is an outage, not an enrolment.
			if (!result || result.method !== 'totp') {
				return fail(503, { message: 'Layanan sedang bermasalah. Silakan coba lagi.' });
			}
			const totpURI = result.totpURI;
			const backupCodes = result.backupCodes;
			if (!totpURI || backupCodes.length === 0) {
				return fail(503, { message: 'Layanan sedang bermasalah. Silakan coba lagi.' });
			}
			return {
				step: 'verify',
				totpURI,
				totpSecret: totpSecretFromUri(totpURI),
				totpQR: await totpQrDataUrl(totpURI),
				backupCodes
			};
		} catch (err) {
			const { status, message } = describeTwoFactorError(err);
			return fail(status, { message });
		}
	},

	async verify(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowTwoFactor(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const code = String(data.get('code') ?? '').replace(/\s+/g, '');
		const totpURI = String(data.get('totpURI') ?? '');
		const backupCodes = backupCodesFromForm(data);
		if (!/^\d{6}$/.test(code)) {
			return fail(400, {
				message: 'Kode autentikator terdiri dari 6 angka.',
				totpURI,
				totpQR: await totpQrDataUrl(totpURI),
				backupCodes
			});
		}
		try {
			// The request headers carry the session cookie: without them
			// Better Auth cannot see the session and answers UNAUTHORIZED
			// even for a signed-in account (same rule as `logout` and the
			// `hooks.server.ts` session lookup).
			await auth.api.verifyTOTP({ headers: request.headers, body: { code } });
		} catch (err) {
			const { status, message } = describeTwoFactorError(err);
			// Keep the enrollment material on the page: the person still
			// needs the secret to generate the next code, and the backup
			// codes are still valid — a wrong code invalidates nothing.
			// The QR is re-rendered from the round-tripped URI so it stays
			// on the page after a wrong code, exactly as the secret does.
			return fail(status, { message, totpURI, totpQR: await totpQrDataUrl(totpURI), backupCodes });
		}
		return { enabled: true };
	},

	async disable(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowTwoFactor(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const password = String(data.get('password') ?? '');
		if (!password) {
			return fail(400, { message: 'Kata sandi wajib diisi.' });
		}
		try {
			// The plugin requires a live session (not a fresh one — see the
			// correction in design/email-recovery-mfa.md) and the password.
			await auth.api.disableTwoFactor({ headers: request.headers, body: { password } });
		} catch (err) {
			const { status, message } = describeTwoFactorError(err);
			return fail(status, { message });
		}
		return { disabled: true };
	},

	async regenerate(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowTwoFactor(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const password = String(data.get('password') ?? '');
		if (!password) {
			return fail(400, { message: 'Kata sandi wajib diisi.' });
		}
		try {
			const result = await auth.api.generateBackupCodes({
				headers: request.headers,
				body: { password }
			});
			const backupCodes = Array.isArray(result?.backupCodes) ? result.backupCodes : [];
			if (backupCodes.length === 0) {
				return fail(503, { message: 'Layanan sedang bermasalah. Silakan coba lagi.' });
			}
			return { regenerated: true, backupCodes };
		} catch (err) {
			const { status, message } = describeTwoFactorError(err);
			return fail(status, { message });
		}
	}
};
