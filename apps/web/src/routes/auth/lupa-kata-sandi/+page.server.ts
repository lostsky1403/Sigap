import { fail } from '@sveltejs/kit';
import type { Actions, PageServerLoad } from './$types';
import { auth, betterAuthConfigured } from '$lib/server/auth.better';
import { mailDeliverable } from '$lib/server/mail';
import { isLocalEnvironment } from '$lib/server/environment';
import { allowForgotPassword } from '$lib/server/rate-limit';

/**
 * Tells the page, before the citizen types anything, whether a reset link can
 * actually reach them. When Better Auth is unconfigured there is no account
 * store to look the address up in; when mail cannot be delivered in this
 * environment (non-local, no SMTP transport) the form is withheld and the
 * page says so honestly, instead of collecting an address for a link that
 * will never arrive.
 */
export const load: PageServerLoad = () => ({
	authConfigured: betterAuthConfigured(),
	mailAvailable: mailDeliverable(),
	isLocal: isLocalEnvironment()
});

export const actions: Actions = {
	async default(event) {
		const { request, locals } = event;
		if (!locals.auth) {
			return fail(503, { message: 'Layanan masuk belum tersedia. Coba lagi nanti.' });
		}
		if (!allowForgotPassword(event.getClientAddress())) {
			return fail(429, { message: 'Terlalu banyak percobaan. Coba lagi nanti.' });
		}
		const data = await request.formData();
		const email = String(data.get('email') ?? '').trim();
		if (!email) {
			return fail(400, { message: 'Email wajib diisi.' });
		}
		// Fail closed when the link cannot be delivered: the page withholds
		// the form in this state, and a direct POST gets the same honest
		// refusal rather than a success message for mail that goes nowhere.
		if (!mailDeliverable()) {
			return fail(503, {
				message: 'Layanan atur ulang kata sandi lewat email belum tersedia. Hubungi petugas.'
			});
		}
		try {
			// `redirectTo` becomes the callbackURL of the reset link: Better
			// Auth validates the token, then hands it to this page as
			// `?token=…`. The endpoint answers the same `{status:true}` for a
			// known and an unknown address (dummy lookup first), so the
			// response below must not say which one was asked about either.
			await auth.api.requestPasswordReset({
				body: { email, redirectTo: '/auth/atur-ulang-kata-sandi' }
			});
		} catch {
			return fail(503, { message: 'Layanan sedang bermasalah. Silakan coba lagi.' });
		}
		return { sent: true };
	}
};
