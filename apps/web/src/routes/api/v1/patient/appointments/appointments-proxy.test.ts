import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET } from './+server';

/**
 * P-14: the patient appointments list proxy forwards the GET to the Go API
 * unchanged.
 *
 * The GET list proxy is pinned here so a change to this file cannot silently
 * change what the list forwards. The claim POST used to live in this file
 * too; it now lives in claim/+server.ts (see claim/claim-proxy.test.ts),
 * because SvelteKit routing is filesystem routing and the client POSTs
 * /api/v1/patient/appointments/claim.
 */

const ORIGINAL_API_INTERNAL = process.env.SIGAP_API_INTERNAL;

const fetchMock = vi.fn();

function lastCall(): { url: string; init: RequestInit } {
	const [input, init] = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
	return { url: String(input), init: init as RequestInit };
}

/**
 * A minimal RequestEvent carrying only what this proxy reads: `request.url`,
 * `request.method`/`request.headers`/`request.text()` (read by `proxy`), and
 * `locals` (read by `authHeaders`, which needs `locals.session` to exist).
 */
function eventFor(url: string, init?: RequestInit): RequestEvent {
	return {
		request: new Request(url, init),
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

describe('GET /api/v1/patient/appointments — list forwarding, unchanged', () => {
	it('still proxies the list to the upstream path', async () => {
		await GET(eventFor('http://origin/api/v1/patient/appointments'));

		const { url, init } = lastCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/patient/appointments');
		expect(init.method).toBe('GET');
		expect(init.body).toBeUndefined();
	});
});
