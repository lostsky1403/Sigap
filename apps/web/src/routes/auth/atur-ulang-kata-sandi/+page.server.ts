import { fail, redirect } from '@sveltejs/kit';
import type { Actions, PageServerLoad } from './$types';
import { auth, betterAuthConfigured } from '$lib/server/auth.better';
import { allowResetPassword } from '$lib/server/rate-limit';

/**
 * Better Auth validates the token first and then hands it to this page:
 * a valid token arrives as `?token=…`, an invalid or expired one as
 * `?error=INVALID_TOKEN` (see `better-auth/dist/api/routes/password.mjs`,
 * `getResetPasswordCallback`). The load function only reports which of the
 * two arrived; the token itself is never validated here — that is the
 * action's job, via `auth.api.resetPassword`, which spends it single-use.
 */
export const load: PageServerLoad = ({ url }) => ({
	authConfigured: betterAuthConfigured(),
	token: url.searchParams.get('token') ?? '',
	invalid: !url.searchParams.get('token') || url.searchParams.has('error')
});

export const actions: Actions = {
	async default(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowResetPassword(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const token = String(data.get('token') ?? '').trim();
		const password = String(data.get('password') ?? '');
		const confirm = String(data.get('confirm') ?? '');
		if (!token) {
			return fail(400, {
				message: 'Tautan atur ulang tidak valid atau sudah kedaluwarsa. Minta tautan baru.'
			});
		}
		if (!password || !confirm) {
			return fail(400, { message: 'Kata sandi baru wajib diisi.' });
		}
		if (password.length < 8) {
			return fail(400, { message: 'Kata sandi minimal 8 karakter.' });
		}
		if (password.length > 128) {
			return fail(400, { message: 'Kata sandi terlalu panjang.' });
		}
		if (password !== confirm) {
			return fail(400, { message: 'Konfirmasi kata sandi tidak sama.' });
		}
		try {
			// Revokes all sessions first, then spends the token single-use.
			await auth.api.resetPassword({ body: { newPassword: password, token } });
		} catch (err) {
			// Better Auth throws an APIError whose body carries `code:
			// "INVALID_TOKEN"` for a missing, spent, or expired token.
			// Anything else is a server problem, not a bad link.
			const code = (err as { body?: { code?: unknown } })?.body?.code;
			if (code === 'INVALID_TOKEN') {
				return fail(400, {
					message: 'Tautan atur ulang tidak valid atau sudah kedaluwarsa. Minta tautan baru.'
				});
			}
			return fail(503, { message: 'Layanan sedang bermasalah. Silakan coba lagi.' });
		}
		// A redirect, not a `sent` flag: the next page needs to know the
		// password actually changed, and the token must not stay in the URL.
		throw redirect(303, '/auth/login?reset=1');
	}
};
