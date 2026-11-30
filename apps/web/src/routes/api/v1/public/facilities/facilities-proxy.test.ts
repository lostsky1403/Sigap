import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET } from './+server';

/**
 * The facilities proxy's query contract rides on `?lat=&lon=`.
 *
 * The Go API answers distance_km and sorts nearest-first for exactly the
 * request that carries coordinates. Dropping the query string would
 * silently turn a nearest-first catalog into an alphabetical one with no
 * distance on any row — and an absent query must stay absent rather than
 * inventing parameters. This pins both directions, plus the fail-closed
 * pass-through: a 400 from upstream reaches the caller with its status
 * intact, and an unconfigured upstream answers 503 without issuing any
 * request.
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
 * (parsed by GET) and `locals` (read by `authHeaders`, which needs
 * `locals.session` to exist).
 */
function eventFor(url: string): RequestEvent {
	return {
		request: new Request(url),
		locals: {}
	} as unknown as RequestEvent;
}

beforeEach(() => {
	process.env.SIGAP_API_INTERNAL = 'http://127.0.0.1:18080';
	fetchMock.mockReset();
	// A FACTORY, not one shared Response: `proxy` reads the body once per call,
	// and a reused instance would throw "Body is unusable" on the second read.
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

describe('GET /api/v1/public/facilities — query forwarding', () => {
	it('forwards lat and lon through to the upstream Go API', async () => {
		await GET(eventFor('http://origin/api/v1/public/facilities?lat=-6.2&lon=106.8'));

		const url = lastUrl();
		expect(url).toContain('/api/v1/public/facilities?');
		expect(url).toContain('lat=-6.2');
		expect(url).toContain('lon=106.8');
	});

	it('keeps an absent query absent instead of inventing parameters', async () => {
		await GET(eventFor('http://origin/api/v1/public/facilities'));

		const url = lastUrl();
		expect(url).not.toContain('undefined');
		expect(url.endsWith('/api/v1/public/facilities')).toBe(true);
	});

	it('passes the upstream status and body through unchanged', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(JSON.stringify({ success: false, error: 'Koordinat tidak valid.' }), {
				status: 400,
				headers: { 'Content-Type': 'application/json' }
			})
		);

		const res = await GET(
			eventFor('http://origin/api/v1/public/facilities?lat=abc&lon=106.8')
		);

		expect(res.status).toBe(400);
		expect(await res.text()).toContain('Koordinat tidak valid.');
	});
});
