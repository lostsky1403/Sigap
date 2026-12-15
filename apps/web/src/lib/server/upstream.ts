import { json } from '@sveltejs/kit';
import { apiBase } from './auth';

/**
 * Resolves the upstream Go API base, or produces the response to send instead.
 *
 * Every `/api/v1/*` proxy used to carry its own
 * `process.env.SIGAP_API_INTERNAL || 'http://api:8080'`. That fallback is worse
 * than no fallback:
 *
 *  - `api:8080` is a Docker Compose service name. On a bare-metal dev machine
 *    it does not resolve, so the request fails as a transport error and the
 *    citizen is told "Layanan sedang bermasalah" — the same sentence a genuine
 *    outage produces. A missing environment variable and a dead database were
 *    indistinguishable, which is exactly the confusion this project keeps
 *    paying for.
 *  - It silently disagrees with `apiBase()` above, which throws on purpose
 *    (AUDIT-1805). Two answers to the same question means one of them is wrong.
 *
 * So the configuration question is answered once, here. When it is unset the
 * caller returns a 503 with the JSON envelope the client's error model already
 * understands (`kind: 'server'` → retryable "layanan bermasalah"), and the
 * server logs the precise cause. The citizen still gets a plain answer; the
 * operator gets the actual reason.
 */
export function resolveApiBase(): { base: string } | { unavailable: Response } {
	try {
		const base = apiBase();
		// Internal TLS (Fase 3 slice 6): outside local the web -> api hop
		// carries patient data and session headers, so a plaintext http://
		// upstream is a misconfiguration, not a mode. Refuse it the same
		// way an unset upstream is refused (503 + precise server log)
		// instead of silently sending patient data in cleartext. The api
		// leaf chains to the internal CA, trusted via NODE_EXTRA_CA_CERTS
		// (docs/operations/internal-tls.md); a wrong CA fails the fetch.
		const env = (process.env.SIGAP_ENV || '').trim().toLowerCase();
		if (env !== '' && env !== 'local' && !base.startsWith('https://')) {
			throw new Error(
				`SIGAP_API_INTERNAL must be https:// outside local (SIGAP_ENV=${env}); ` +
					'refusing plaintext web -> api transport for patient data.'
			);
		}
		return { base };
	} catch (cause) {
		console.error(
			'[sigap] upstream API is not configured; refusing to guess a host.',
			cause instanceof Error ? cause.message : cause
		);
		return {
			unavailable: json(
				{ success: false, error: 'Layanan sedang tidak tersedia. Coba lagi nanti.' },
				{ status: 503 }
			)
		};
	}
}
