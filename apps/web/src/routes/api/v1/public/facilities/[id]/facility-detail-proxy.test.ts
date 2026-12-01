import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET } from './+server';

/**
 * The facility detail proxy's contract rides on the route parameter: the id
 * is the address of one facility, so it travels in the path — never in a
 * query string, which would be a second address for the same thing. The
 * query string is still forwarded, because it carries the citizen's
 * position (?lat=&lon=) for the distance on the detail page. A 404 from
 * upstream reaches the caller with its status intact: the detail page
 * renders its own not-found state from exactly that status.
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
 * (parsed by GET), `params.id` (read by GET), and `locals` (read by
 * `authHeaders`, which needs `locals.session` to exist).
 */
function eventFor(url: string, id: string): RequestEvent {
	return {
		request: new Request(url),
		params: { id },
		locals: {}
	} as unknown as RequestEvent;
}

beforeEach(() => {
	process.env.SIGAP_API_INTERNAL = 'http://127.0.0.1:18080';
	fetchMock.mockReset();
	// A FACTORY, not one shared Response: `proxy` reads the body once per call,
	// and a reused instance would throw "Body is unusable" on the second read.
	fetchMock.mockImplementation(async () =>
		new Response(JSON.stringify({ success: true, data: {} }), {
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

describe('GET /api/v1/public/facilities/[id] — path and query forwarding', () => {
	const ID = '11111111-1111-4111-8111-111111111111';

	it('puts the id in the path and forwards lat and lon', async () => {
		await GET(eventFor(`http://origin/api/v1/public/facilities/${ID}?lat=-6.2&lon=106.8`, ID));

		const url = lastUrl();
		expect(url).toContain(`/api/v1/public/facilities/${ID}?`);
		expect(url).toContain('lat=-6.2');
		expect(url).toContain('lon=106.8');
	});

	it('keeps an absent query absent instead of inventing parameters', async () => {
		await GET(eventFor(`http://origin/api/v1/public/facilities/${ID}`, ID));

		const url = lastUrl();
		expect(url).not.toContain('undefined');
		expect(url.endsWith(`/api/v1/public/facilities/${ID}`)).toBe(true);
	});

	it('passes the upstream 404 and body through unchanged', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(JSON.stringify({ success: false, error: 'Fasilitas tidak ditemukan.' }), {
				status: 404,
				headers: { 'Content-Type': 'application/json' }
			})
		);

		const res = await GET(eventFor(`http://origin/api/v1/public/facilities/${ID}`, ID));

		expect(res.status).toBe(404);
		expect(await res.text()).toContain('Fasilitas tidak ditemukan.');
	});
});
