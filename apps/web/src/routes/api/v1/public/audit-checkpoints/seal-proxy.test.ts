import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import * as keysRoute from '../../../../.well-known/sigap-keys/+server';
import * as checkpointsRoute from './+server';
import * as latestRoute from './latest/+server';

/**
 * Fase 2 seal publication, codified in tracked code.
 *
 * The three public seal paths (node keys + signed audit checkpoints)
 * were first opened on the production host by an untracked operator
 * overlay that put the Go API itself on the shared Traefik edge
 * network behind a path-restricted router. That worked, but a deploy
 * that forgot the overlay would silently close the endpoints again,
 * and every other container on the shared edge network could reach
 * `sigap-api:8080` directly, past the router's path restriction
 * (still behind API auth, but wider than the design).
 *
 * These SvelteKit proxy routes are the tracked replacement: the web
 * tier — already the only Sigap service on the edge network —
 * forwards exactly three GET paths to the API over the internal
 * network, so the API never joins the edge. The surface pinned here:
 *
 *   - GET only. No other method handler is exported, so SvelteKit
 *     answers POST/PUT/PATCH/DELETE with 405 and nothing reaches
 *     the API. There is no catch-all: sibling paths
 *     (`.../latest/extra`, `/.well-known/sigap-keys/extra`) have no
 *     route file and stay 404, and no admin path is proxied here.
 *   - No credentials forwarded. These endpoints are public by design
 *     (public keys, chain hashes, signatures — no patient or audit
 *     content), so the proxy sends neither the session JWT from
 *     `locals` nor any client-supplied Authorization/Cookie header.
 *     The answer is identical for anonymous and signed-in callers.
 *   - Only `?limit=` is forwarded, and only on the history route;
 *     every other query parameter is dropped rather than smuggled
 *     upstream. The Go handler validates the limit itself.
 *   - The upstream `Cache-Control: public, max-age=300` survives the
 *     proxy (opt-in passthrough), so verifiers and CDNs keep the
 *     caching contract the API published. Error statuses and bodies
 *     pass through unchanged — a 503 from an unsealed node must not
 *     become a 200 or a generic 500 here.
 */

const ORIGINAL_API_INTERNAL = process.env.SIGAP_API_INTERNAL;
const fetchMock = vi.fn();

function eventFor(url: string, init: RequestInit = {}, jwt?: string): RequestEvent {
	return {
		request: new Request(url, init),
		locals: jwt ? { jwt } : {}
	} as unknown as RequestEvent;
}

/** The [url, init] of the single upstream call the proxy issued. */
function upstreamCall(): [string, RequestInit] {
	expect(fetchMock).toHaveBeenCalledTimes(1);
	const [url, init] = fetchMock.mock.calls[0];
	return [String(url), init as RequestInit];
}

beforeEach(() => {
	process.env.SIGAP_API_INTERNAL = 'http://127.0.0.1:18080';
	fetchMock.mockReset();
	// A FACTORY, not one shared Response: the proxy reads the body
	// once per call, and a reused instance would throw on re-read.
	fetchMock.mockImplementation(async () =>
		new Response(JSON.stringify({ success: true, data: [] }), {
			status: 200,
			headers: {
				'Content-Type': 'application/json',
				'Cache-Control': 'public, max-age=300'
			}
		})
	);
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
	if (ORIGINAL_API_INTERNAL === undefined) delete process.env.SIGAP_API_INTERNAL;
	else process.env.SIGAP_API_INTERNAL = ORIGINAL_API_INTERNAL;
});

describe('public seal proxies — surface', () => {
	it('each route exports GET and no other method handler', () => {
		expect(Object.keys(keysRoute)).toEqual(['GET']);
		expect(Object.keys(checkpointsRoute)).toEqual(['GET']);
		expect(Object.keys(latestRoute)).toEqual(['GET']);
	});

	it('GET /.well-known/sigap-keys forwards to the exact upstream path', async () => {
		const res = await keysRoute.GET(eventFor('http://origin/.well-known/sigap-keys'));
		const [url, init] = upstreamCall();
		expect(url).toBe('http://127.0.0.1:18080/.well-known/sigap-keys');
		expect(init.method).toBe('GET');
		expect(res.status).toBe(200);
	});

	it('GET /api/v1/public/audit-checkpoints/latest forwards to the exact upstream path', async () => {
		const res = await latestRoute.GET(
			eventFor('http://origin/api/v1/public/audit-checkpoints/latest')
		);
		const [url, init] = upstreamCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/public/audit-checkpoints/latest');
		expect(init.method).toBe('GET');
		expect(res.status).toBe(200);
	});

	it('forwards no session JWT and no client credentials upstream', async () => {
		await keysRoute.GET(
			eventFor(
				'http://origin/.well-known/sigap-keys',
				{ headers: { Authorization: 'Bearer client-supplied', Cookie: 'session=abc' } },
				'jwt-from-session'
			)
		);
		const [, init] = upstreamCall();
		const headers = (init.headers ?? {}) as Record<string, string>;
		expect(headers['Authorization']).toBeUndefined();
		expect(headers['Cookie']).toBeUndefined();
		expect(JSON.stringify(headers)).not.toContain('jwt-from-session');
		expect(JSON.stringify(headers)).not.toContain('client-supplied');
	});
});

describe('GET /api/v1/public/audit-checkpoints — limit forwarding', () => {
	it('forwards ?limit= to the upstream history endpoint', async () => {
		await checkpointsRoute.GET(
			eventFor('http://origin/api/v1/public/audit-checkpoints?limit=5')
		);
		const [url] = upstreamCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/public/audit-checkpoints?limit=5');
	});

	it('drops every query parameter except limit', async () => {
		await checkpointsRoute.GET(
			eventFor(
				'http://origin/api/v1/public/audit-checkpoints?limit=5&admin=true&redirect=/api/v1/admin/facilities'
			)
		);
		const [url] = upstreamCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/public/audit-checkpoints?limit=5');
	});

	it('keeps an absent limit absent instead of inventing one', async () => {
		await checkpointsRoute.GET(eventFor('http://origin/api/v1/public/audit-checkpoints'));
		const [url] = upstreamCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/public/audit-checkpoints');
	});

	it('passes an invalid limit through for the API to reject with its own 400', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(
				JSON.stringify({ success: false, error: 'Parameter limit harus angka positif.' }),
				{ status: 400, headers: { 'Content-Type': 'application/json' } }
			)
		);
		const res = await checkpointsRoute.GET(
			eventFor('http://origin/api/v1/public/audit-checkpoints?limit=abc')
		);
		const [url] = upstreamCall();
		expect(url).toContain('limit=abc');
		expect(res.status).toBe(400);
	});
});

describe('public seal proxies — response contract', () => {
	it('preserves the upstream public Cache-Control on all three routes', async () => {
		for (const [route, path] of [
			[keysRoute, '/.well-known/sigap-keys'],
			[checkpointsRoute, '/api/v1/public/audit-checkpoints'],
			[latestRoute, '/api/v1/public/audit-checkpoints/latest']
		] as const) {
			fetchMock.mockClear();
			const res = await route.GET(eventFor(`http://origin${path}`));
			expect(res.headers.get('cache-control'), path).toBe('public, max-age=300');
		}
	});

	it('passes an upstream 503 through unchanged, never as success', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(
				JSON.stringify({ success: false, error: 'Data segel audit sedang tidak tersedia.' }),
				{ status: 503, headers: { 'Content-Type': 'application/json' } }
			)
		);
		const res = await latestRoute.GET(
			eventFor('http://origin/api/v1/public/audit-checkpoints/latest')
		);
		expect(res.status).toBe(503);
		expect((await res.json()).success).toBe(false);
	});

	it('unset API base fails closed with 503 and issues no upstream request', async () => {
		delete process.env.SIGAP_API_INTERNAL;
		const res = await keysRoute.GET(eventFor('http://origin/.well-known/sigap-keys'));
		expect(res.status).toBe(503);
		expect(fetchMock).not.toHaveBeenCalled();
	});
});
