import { json } from '@sveltejs/kit';
import { resolveApiBase } from './upstream';

/**
 * The one place a SvelteKit proxy talks to the Go API.
 *
 * Every `/api/v1/*` route used to carry its own inline `fetch` to the
 * upstream with no timeout and no AbortSignal. When the upstream hung —
 * DEFECT 2, 8 Dec 2026: a 4-connection pool queueing 5 parallel
 * dashboard lists — the proxy hung with it, the browser's `apiFetch`
 * hung with the proxy, and the admin page showed "Memuat data" for
 * 90+ seconds with no error and no retry. A hang must become an
 * error the page can render, within seconds, not a spinner that
 * only ends when the operator gives up and reloads.
 *
 * So every non-streaming proxy goes through here:
 *
 *   - `UPSTREAM_TIMEOUT_MS` bounds one upstream call. 15 s sits
 *     between the API's own 10 s handler context (a slow-but-bounded
 *     upstream still answers with its own error first) and the API
 *     server's 30 s WriteTimeout (the proxy never waits out the
 *     whole server budget while the operator stares at a spinner).
 *   - A timeout answers 504 with the `{success, error}` envelope the
 *     client's error model already understands (`kind: 'timeout'`,
 *     retryable). Any other transport failure answers 502 the same
 *     way, instead of SvelteKit's unhandled 500.
 *   - A healthy upstream passes through untouched: status and body
 *     are the API's, including its 401/403/409 envelopes.
 *
 * The SSE live-beds proxy (`routes/api/v1/events/beds`) deliberately
 * does NOT use this helper: a stream is long-lived by design, and a
 * timeout would kill it. It keeps its own direct fetch.
 */

export const UPSTREAM_TIMEOUT_MS = 15_000;

export interface ProxyUpstreamOptions {
	method?: string;
	headers?: Record<string, string>;
	body?: BodyInit | null;
	/**
	 * Copy the upstream `Cache-Control` onto the proxied response.
	 * Opt-in per route, never the default: only the public seal
	 * proxies (node keys + signed checkpoints, identical for every
	 * caller) set this, because the API publishes
	 * `Cache-Control: public, max-age=300` there as part of its
	 * contract with third-party verifiers. Authenticated and admin
	 * proxies must not opt in — if the API ever sent a cache header
	 * on a per-user response, forwarding it by default would let a
	 * shared cache store one user's answer for the next.
	 */
	passthroughCacheControl?: boolean;
	/** Test seam. Production callers never set this. */
	timeoutMs?: number;
}

/** True for a failure raised because the timeout fired, not by the network. */
function isTimeout(cause: unknown): boolean {
	return cause instanceof DOMException && cause.name === 'TimeoutError';
}

export async function proxyUpstream(
	path: string,
	options: ProxyUpstreamOptions = {}
): Promise<Response> {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const timeoutMs = options.timeoutMs ?? UPSTREAM_TIMEOUT_MS;
	// A manual AbortController rather than AbortSignal.timeout: the
	// distinction between "our timer fired" and "something else
	// aborted" is a local flag, not an error-name sniff across
	// runtimes, and the same code runs under Node and under jsdom in
	// tests.
	const controller = new AbortController();
	let timedOut = false;
	const timer = setTimeout(() => {
		timedOut = true;
		controller.abort();
	}, timeoutMs);
	// A pending timer must never hold the server process open on its
	// own; it is always cleared in the finally below, and unref is
	// belt-and-braces for runtimes that support it.
	(timer as unknown as { unref?: () => void }).unref?.();

	try {
		const upstream = await fetch(`${resolved.base}${path}`, {
			method: options.method ?? 'GET',
			headers: options.headers,
			body: options.body ?? undefined,
			signal: controller.signal
		});
		// The timer also bounds a stalled body: aborting the signal
		// rejects the body stream, so text() throws instead of
		// hanging after the headers arrived.
		const text = await upstream.text();
		const headers: Record<string, string> = {
			'Content-Type': upstream.headers.get('content-type') || 'application/json'
		};
		if (options.passthroughCacheControl) {
			const cacheControl = upstream.headers.get('cache-control');
			if (cacheControl) headers['Cache-Control'] = cacheControl;
		}
		return new Response(text, {
			status: upstream.status,
			headers
		});
	} catch (cause) {
		if (timedOut || isTimeout(cause)) {
			return json(
				{ success: false, error: 'Server membutuhkan waktu terlalu lama. Coba lagi.' },
				{ status: 504 }
			);
		}
		return json(
			{ success: false, error: 'Tidak dapat terhubung ke server. Periksa koneksi Anda, lalu coba lagi.' },
			{ status: 502 }
		);
	} finally {
		clearTimeout(timer);
	}
}
