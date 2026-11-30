import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET } from './+server';

/**
 * The schedules proxy's query contract rides on `?facility_id=`,
 * `?service_unit_id=`, and `?date=YYYY-MM-DD`.
 *
 * The Go API defaults `date` to "today (WIB)" when the query string is
 * missing, so dropping `?date=` silently renders a different day's slots as
 * if they were the requested day's — a wrong-result regression with no error
 * to look for. This pins all three parameters through the `URL().search`
 * round-trip, and that an absent query stays absent (no stray
 * `?date=undefined`).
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
 * (parsed by GET), `request.method`/`request.headers` (read by `proxy`), and
 * `locals` (read by `authHeaders`, which needs `locals.session` to exist).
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
		new Response(JSON.stringify({ success: true, data: { slots: [] } }), {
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

describe('GET /api/v1/public/schedules — query forwarding', () => {
	it('forwards facility_id, service_unit_id, and date through to the upstream Go API', async () => {
		await GET(
			eventFor(
				'http://origin/api/v1/public/schedules?facility_id=11111111-1111-4111-8111-111111111111&service_unit_id=aaaaaaaa-1111-4111-8111-111111111111&date=2026-12-01'
			)
		);

		const url = lastUrl();
		expect(url).toContain('/api/v1/public/schedules?');
		expect(url).toContain('facility_id=11111111-1111-4111-8111-111111111111');
		expect(url).toContain('service_unit_id=aaaaaaaa-1111-4111-8111-111111111111');
		expect(url).toContain('date=2026-12-01');
	});

	it('keeps an absent query absent instead of inventing parameters', async () => {
		await GET(eventFor('http://origin/api/v1/public/schedules'));

		const url = lastUrl();
		expect(url).not.toContain('undefined');
		expect(url.endsWith('/api/v1/public/schedules')).toBe(true);
	});

	it('passes the upstream status and body through unchanged', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(JSON.stringify({ success: false, error: 'Fasilitas tidak ditemukan.' }), {
				status: 404,
				headers: { 'Content-Type': 'application/json' }
			})
		);

		const res = await GET(
			eventFor(
				'http://origin/api/v1/public/schedules?facility_id=11111111-1111-4111-8111-111111111111&service_unit_id=aaaaaaaa-1111-4111-8111-111111111111&date=2026-12-01'
			)
		);

		expect(res.status).toBe(404);
		expect(await res.text()).toContain('Fasilitas tidak ditemukan.');
	});
});
