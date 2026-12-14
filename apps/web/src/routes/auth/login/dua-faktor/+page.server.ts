import { fail, redirect } from '@sveltejs/kit';
import type { Actions, PageServerLoad } from './$types';
import { auth, betterAuthConfigured } from '$lib/server/auth.better';
import { allowTwoFactor } from '$lib/server/rate-limit';
import { describeTwoFactorError } from '$lib/server/two-factor-errors';

/**
 * Same-origin return-to path only, the same rule the login action applies:
 * must start with `/`, must not start with `//` (protocol-relative), and
 * must not contain a backslash (browsers normalise `/\evil.com` to
 * `//evil.com`). Anything else falls back to `/`.
 */
function safeRedirectTo(raw: string): string {
	const value = raw.trim();
	return value.startsWith('/') && !value.startsWith('//') && !value.includes('\\')
		? value
		: '/';
}

/**
 * The challenge page carries no session of its own — the password step
 * deleted it and left only the signed `two_factor` challenge cookie, which
 * the action below consumes. So the load has nothing to prove about the
 * visitor; it only hands the page the return-to path and whether signing in
 * can work at all in this environment.
 */
export const load: PageServerLoad = ({ url }) => ({
	authConfigured: betterAuthConfigured(),
	redirectTo: safeRedirectTo(url.searchParams.get('redirectTo') ?? '/')
});

export const actions: Actions = {
	async default(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowTwoFactor(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const method = String(data.get('method') ?? 'totp');
		const redirectTo = safeRedirectTo(String(data.get('redirectTo') ?? '/'));
		const rawCode = String(data.get('code') ?? '').trim();
		if (!rawCode) {
			return fail(400, { message: 'Kode wajib diisi.' });
		}
		// Backup codes are compared EXACTLY by the plugin (`codes.includes`,
		// case-sensitive, dash included: `XXXXX-XXXXX`). Only whitespace is
		// stripped; a dash-less 10-character input gets its dash back, and
		// the case is never changed — upper-casing or dash-stripping would
		// make every code fail.
		let code = rawCode;
		if (method === 'backup') {
			if (/^[A-Za-z0-9]{10}$/.test(code)) {
				code = `${code.slice(0, 5)}-${code.slice(5)}`;
			}
			if (!/^[A-Za-z0-9]{5}-[A-Za-z0-9]{5}$/.test(code)) {
				return fail(400, { message: 'Kode cadangan terdiri dari 10 karakter.' });
			}
		} else {
			// TOTP codes are 6 digits; spaces between digit groups are
			// tolerated, anything else is not a code.
			code = rawCode.replace(/\s+/g, '');
			if (!/^\d{6}$/.test(code)) {
				return fail(400, { message: 'Kode autentikator terdiri dari 6 angka.' });
			}
		}
		try {
			// The request headers must be forwarded: the plugin reads the
			// session (security page) or the signed `two_factor` challenge
			// cookie (this page) out of them, and without them it answers
			// UNAUTHORIZED even when the cookie is present. Same rule as
			// `logout` and the `hooks.server.ts` session lookup. On success
			// the plugin creates the session and sets its cookie; the
			// challenge row is spent, so it cannot be replayed.
			//
			// No "trust this device" option is offered: the 30-day trusted
			// device cookie is the longest-lived credential in the config,
			// and staff must not enable it on shared equipment. Deliberate
			// v1 scope, recorded in the PR.
			if (method === 'backup') {
				await auth.api.verifyBackupCode({ headers: request.headers, body: { code } });
			} else {
				await auth.api.verifyTOTP({ headers: request.headers, body: { code } });
			}
		} catch (err) {
			const { status, message } = describeTwoFactorError(err);
			return fail(status, { message });
		}
		redirect(303, redirectTo);
	}
};
