import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { proxyUpstream, UPSTREAM_TIMEOUT_MS } from './proxy';

/**
 * DEFECT 2 (8 Dec 2026): every /api/v1/* proxy fetched the upstream
 * with no timeout, so a hung API hung the proxy, hung apiFetch, and
 * left the admin page on "Memuat data" for 90+ s. These tests pin the
 * shared proxy: a hang becomes a 504 the page can render, fast.
 */

const ORIGINAL_API_INTERNAL = process.env.SIGAP_API_INTERNAL;
const fetchMock = vi.fn();

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: { 'Content-Type': 'application/json' }
	});
}

/**
 * A fetch that never answers on its own — the DEFECT 2 upstream. It
 * honours the abort signal the way a real fetch does: aborting
 * rejects with an AbortError, so the proxy's timer can actually end
 * the wait.
 */
function hangingFetch(): (url: string, init?: RequestInit) => Promise<Response> {
	return (_url: string, init?: RequestInit) =>
		new Promise<Response>((_resolve, reject) => {
			init?.signal?.addEventListener(
				'abort',
				() => reject(new DOMException('The operation was aborted.', 'AbortError')),
				{ once: true }
			);
		});
}

beforeEach(() => {
	process.env.SIGAP_API_INTERNAL = 'http://127.0.0.1:18080';
	fetchMock.mockReset();
	fetchMock.mockImplementation(async () => jsonResponse({ success: true, data: [] }));
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
	if (ORIGINAL_API_INTERNAL === undefined) delete process.env.SIGAP_API_INTERNAL;
	else process.env.SIGAP_API_INTERNAL = ORIGINAL_API_INTERNAL;
});

describe('proxyUpstream pass-through', () => {
	it('forwards method, headers and body, and passes status and body through', async () => {
		const res = await proxyUpstream('/api/v1/admin/audit-events?limit=5', {
			method: 'GET',
			headers: { Authorization: 'Bearer jwt-from-session', 'Content-Type': 'application/json' }
		});
		expect(fetchMock).toHaveBeenCalledTimes(1);
		const [url, init] = fetchMock.mock.calls[0];
		expect(String(url)).toBe('http://127.0.0.1:18080/api/v1/admin/audit-events?limit=5');
		expect(init.method).toBe('GET');
		expect(init.headers['Authorization']).toBe('Bearer jwt-from-session');
		expect(res.status).toBe(200);
		expect(await res.json()).toEqual({ success: true, data: [] });
	});

	it('passes an upstream error envelope through with its status preserved', async () => {
		fetchMock.mockImplementation(async () => jsonResponse({ success: false, error: 'x' }, 403));
		const res = await proxyUpstream('/api/v1/admin/audit-events');
		expect(res.status).toBe(403);
		expect((await res.json()).success).toBe(false);
	});

	it('uses the 15 s default timeout', () => {
		expect(UPSTREAM_TIMEOUT_MS).toBe(15_000);
	});

	it('drops the upstream Cache-Control by default', async () => {
		// Authenticated/admin proxies must never become cacheable by
		// accident: if the API sent a cache header on a per-user
		// response, the default proxy strips it.
		fetchMock.mockImplementation(async () =>
			new Response(JSON.stringify({ success: true }), {
				status: 200,
				headers: {
					'Content-Type': 'application/json',
					'Cache-Control': 'public, max-age=300'
				}
			})
		);
		const res = await proxyUpstream('/api/v1/admin/audit-events');
		expect(res.headers.get('cache-control')).toBeNull();
	});

	it('copies the upstream Cache-Control only when the route opts in', async () => {
		// The public seal proxies opt in: the API publishes
		// `public, max-age=300` there as a contract with verifiers.
		fetchMock.mockImplementation(async () =>
			new Response(JSON.stringify({ success: true }), {
				status: 200,
				headers: {
					'Content-Type': 'application/json',
					'Cache-Control': 'public, max-age=300'
				}
			})
		);
		const res = await proxyUpstream('/.well-known/sigap-keys', {
			passthroughCacheControl: true
		});
		expect(res.headers.get('cache-control')).toBe('public, max-age=300');
	});

	it('opt-in invents no Cache-Control when the upstream sent none', async () => {
		const res = await proxyUpstream('/.well-known/sigap-keys', {
			passthroughCacheControl: true
		});
		expect(res.headers.get('cache-control')).toBeNull();
	});
});

describe('proxyUpstream timeout', () => {
	it('a hung upstream answers 504 fast, instead of hanging', async () => {
		fetchMock.mockImplementation(hangingFetch());
		const started = Date.now();
		const res = await proxyUpstream('/api/v1/admin/audit-events', { timeoutMs: 50 });
		const elapsedMs = Date.now() - started;
		expect(res.status).toBe(504);
		expect(await res.json()).toMatchObject({ success: false });
		// Fails in seconds, not in the 90+ s the defect showed. The
		// bound is generous on purpose: CI runners are slow, and the
		// point is "bounded", not "exactly 50 ms".
		expect(elapsedMs).toBeLessThan(5_000);
	});

	it('a hung upstream mid-body also answers 504', async () => {
		// Headers arrive, the body never does.
		fetchMock.mockImplementation((_url: string, init?: RequestInit) => {
			const body = new ReadableStream({
				start(controller) {
					init?.signal?.addEventListener(
						'abort',
						() => controller.error(new DOMException('Aborted', 'AbortError')),
						{ once: true }
					);
				}
			});
			return Promise.resolve(
				new Response(body, { status: 200, headers: { 'Content-Type': 'application/json' } })
			);
		});
		const res = await proxyUpstream('/api/v1/admin/audit-events', { timeoutMs: 50 });
		expect(res.status).toBe(504);
	});

	it('a transport failure answers 502, not an unhandled 500', async () => {
		fetchMock.mockImplementation(async () => {
			throw new Error('ECONNREFUSED');
		});
		const res = await proxyUpstream('/api/v1/admin/audit-events');
		expect(res.status).toBe(502);
		expect(await res.json()).toMatchObject({ success: false });
	});

	it('negative control: the same hung fetch, without a timeout, never settles', async () => {
		// This is the old behaviour, reproduced in miniature: a bare
		// fetch with no signal stays pending forever, so the only
		// thing that used to end the wait was the operator reloading.
		// The race proves the mock really hangs — the 504 above comes
		// from the proxy's timer, not from the mock giving up.
		fetchMock.mockImplementation(hangingFetch());
		const pending = fetch('http://127.0.0.1:18080/api/v1/admin/audit-events');
		const outcome = await Promise.race([
			pending.then(() => 'settled' as const),
			new Promise<'hung'>((resolve) => setTimeout(() => resolve('hung'), 200))
		]);
		expect(outcome).toBe('hung');
	});
});

describe('proxyUpstream misconfiguration', () => {
	it('unset base returns 503 and issues no upstream request', async () => {
		delete process.env.SIGAP_API_INTERNAL;
		const res = await proxyUpstream('/api/v1/admin/audit-events');
		expect(res.status).toBe(503);
		expect(fetchMock).not.toHaveBeenCalled();
	});
});
