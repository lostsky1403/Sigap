// apps/web/src/lib/server/two-factor-errors.ts
//
// Maps a Better Auth two-factor failure to the honest Indonesian message the
// form shows, and the HTTP status the action answers with.
//
// The shape being read here is better-call's APIError: the numeric code in
// `statusCode`, the status NAME in `status`, and the plugin's error code in
// `body.code` (e.g. `INVALID_CODE`, `ACCOUNT_TEMPORARILY_LOCKED`). The
// mapping is deliberately narrow: a code the mapper does not recognise is
// an outage (503), never a guess about what went wrong — and no message
// ever reveals whether an account exists, whether 2FA is enabled on it, or
// how many attempts remain.

/** The `{ status, message }` pair a server action passes to `fail()`. */
export interface TwoFactorFailure {
	status: number;
	message: string;
}

function errorCode(err: unknown): string | null {
	if (!err || typeof err !== 'object') return null;
	if (!('body' in err) || !err.body || typeof err.body !== 'object') return null;
	if (!('code' in err.body) || typeof err.body.code !== 'string') return null;
	return err.body.code;
}

function errorStatusCode(err: unknown): number | null {
	if (!err || typeof err !== 'object') return null;
	if ('statusCode' in err && typeof err.statusCode === 'number') return err.statusCode;
	return null;
}

export function describeTwoFactorError(err: unknown): TwoFactorFailure {
	const code = errorCode(err);
	const statusCode = errorStatusCode(err);

	// Account-level lockout across all factors (10 consecutive failures):
	// the plugin answers 429 with this code. Say so plainly, with the
	// duration, so the person knows waiting is the only move.
	if (code === 'ACCOUNT_TEMPORARILY_LOCKED' || statusCode === 429) {
		return {
			status: 429,
			message: 'Terlalu banyak percobaan yang gagal. Akun dikunci sementara — coba lagi setelah 15 menit.'
		};
	}
	// The challenge cookie is missing, expired (10 minutes), or already
	// spent. Nothing about the account is revealed; the way back is the
	// password step.
	if (code === 'INVALID_TWO_FACTOR_COOKIE') {
		return {
			status: 401,
			message: 'Sesi verifikasi sudah berakhir. Masuk kembali dengan kata sandi Anda.'
		};
	}
	// Wrong TOTP code or wrong/used backup code. One message for both:
	// distinguishing them would tell an attacker which factor to attack.
	if (code === 'INVALID_CODE' || code === 'INVALID_BACKUP_CODE') {
		return {
			status: 401,
			message: 'Kode tidak cocok. Periksa kode Anda, lalu coba lagi.'
		};
	}
	// Password-gated calls (enable / disable / regenerate backup codes).
	if (code === 'INVALID_PASSWORD') {
		return { status: 401, message: 'Kata sandi salah.' };
	}
	// The session the page was rendered with is gone (signed out or
	// expired between load and submit). The way back is signing in again.
	if (code === 'UNAUTHORIZED') {
		return { status: 401, message: 'Sesi Anda sudah berakhir. Masuk kembali, lalu coba lagi.' };
	}
	// Enable when already verified, disable/regenerate when not enabled.
	// These are state errors, not credential errors.
	if (code === 'TOTP_ALREADY_ENABLED') {
		return { status: 400, message: 'Autentikasi dua faktor sudah aktif.' };
	}
	if (code === 'TWO_FACTOR_NOT_ENABLED' || code === 'TOTP_NOT_ENABLED') {
		return { status: 400, message: 'Autentikasi dua faktor belum aktif.' };
	}
	return { status: 503, message: 'Layanan sedang bermasalah. Silakan coba lagi.' };
}
