import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET } from './+server';

/**
 * The nearby proxy's contract rides on the query string: lat/lon are
 * required by the Go API (missing or invalid → 400 fail-closed), exclude
 * drops one facility id, and include_demo=true reveals demo rows. The Go
 * API sorts by haversine distance, so dropping the query string would
 * silently turn a "nearest facilities" request into a 400 — or worse, into
 * invented data if the proxy ever guessed coordinates. This pins both
 * directions of the forwarding, plus the fail-closed pass-through: a 400 or
 * 503 from upstream reaches the caller with its status intact, and an
 * unconfigured upstream answers 503 without issuing any request.
 */

const ORIGINAL_API_INTERNAL = process.env.SIGAP_API_INTERNAL;

const fetchMock = vi.fn();

/** The URL of the last request the proxy issued to the Go API. */
function lastUrl(): string {
	const [input] = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
	return String(input);
}

/**
 * A minimal RequestEvent carrying only what this proxy reads: `request.url`
 * (parsed by GET) and `locals` (read by `authHeaders`, which forwards the
 * session JWT when one exists).
 */
function eventFor(url: string, jwt?: string): RequestEvent {
	return {
		request: new Request(url),
		locals: jwt ? { jwt } : {}
	} as unknown as RequestEvent;
}

beforeEach(() => {
	process.env.SIGAP_API_INTERNAL = 'http://127.0.0.1:18080';
	fetchMock.mockReset();
	// A FACTORY, not one shared Response: the proxy reads the body once per
	// call, and a reused instance would throw "Body is unusable" on the
	// second read.
	fetchMock.mockImplementation(async () =>
		new Response(JSON.stringify({ success: true, data: [] }), {
			status: 200,
			headers: { 'Content-Type': 'application/json' }
		})
	);
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
	if (ORIGINAL_API_INTERNAL === undefined) delete process.env.SIGAP_API_INTERNAL;
	else process.env.SIGAP_API_INTERNAL = ORIGINAL_API_INTERNAL;
});

describe('GET /api/v1/facilities/nearby — query forwarding', () => {
	it('forwards lat, lon, exclude and include_demo through to the upstream Go API', async () => {
		await GET(
			eventFor(
				'http://origin/api/v1/facilities/nearby?lat=-6.2088&lon=106.8456&exclude=fac-1&include_demo=true'
			)
		);

		expect(fetchMock).toHaveBeenCalledTimes(1);
		const url = lastUrl();
		expect(url).toContain('/api/v1/facilities/nearby?lat=-6.2088&lon=106.8456');
		expect(url).toContain('exclude=fac-1');
		expect(url).toContain('include_demo=true');
	});

	it('forwards no query params when the request has no query string', async () => {
		await GET(eventFor('http://origin/api/v1/facilities/nearby'));

		expect(fetchMock).toHaveBeenCalledTimes(1);
		const url = lastUrl();
		expect(url).toContain('/api/v1/facilities/nearby');
		expect(url).not.toContain('lat=undefined');
		expect(url).not.toContain('lon=undefined');
		expect(url).not.toContain('?');
	});

	it('forwards the session JWT when one exists', async () => {
		await GET(
			eventFor(
				'http://origin/api/v1/facilities/nearby?lat=-6.2088&lon=106.8456',
				'jwt-from-session'
			)
		);

		expect(fetchMock).toHaveBeenCalledTimes(1);
		const [, init] = fetchMock.mock.calls[0];
		expect(init.headers['Authorization']).toBe('Bearer jwt-from-session');
	});
});

describe('GET /api/v1/facilities/nearby — fail-closed pass-through', () => {
	it('passes an upstream 400 (invalid coordinates) through with its status preserved', async () => {
		fetchMock.mockImplementation(async () =>
			new Response(
				JSON.stringify({
					success: false,
					error: 'Parameter lat dan lon wajib diisi dengan koordinat yang valid.'
				}),
				{ status: 400 }
			)
		);
		const res = await GET(
			eventFor('http://origin/api/v1/facilities/nearby?lat=abc&lon=106.8456')
		);
		expect(res.status).toBe(400);
		expect((await res.json()).success).toBe(false);
	});

	it('passes an upstream 503 (facility data unavailable) through with its status preserved', async () => {
		fetchMock.mockImplementation(async () =>
			new Response(
				JSON.stringify({ success: false, error: 'Data fasilitas sedang tidak tersedia. Coba lagi nanti.' }),
				{ status: 503 }
			)
		);
		const res = await GET(
			eventFor('http://origin/api/v1/facilities/nearby?lat=-6.2088&lon=106.8456')
		);
		expect(res.status).toBe(503);
		expect((await res.json()).success).toBe(false);
	});

	it('unset base returns a 503 envelope and issues no upstream request', async () => {
		delete process.env.SIGAP_API_INTERNAL;
		const res = await GET(
			eventFor('http://origin/api/v1/facilities/nearby?lat=-6.2088&lon=106.8456')
		);
		expect(res.status).toBe(503);
		const body = await res.json();
		expect(body).toMatchObject({ success: false });
		expect(fetchMock).not.toHaveBeenCalled();
	});
});
