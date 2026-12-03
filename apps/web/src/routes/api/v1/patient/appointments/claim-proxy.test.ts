import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import type { RequestEvent } from '@sveltejs/kit';
import { GET, POST } from './+server';

/**
 * P-14: the patient appointments proxy forwards the claim POST — method,
 * path, and body — to the Go API unchanged, and preserves the upstream
 * status so the client's error model can distinguish 401 (not signed
 * in), 403 (phone mismatch), 404 (unknown code) and 409 (already owned).
 *
 * The GET list proxy is pinned here too, so the new POST export cannot
 * silently change what the list forwards.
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

describe('POST /api/v1/patient/appointments/claim — body forwarding', () => {
	it('forwards the code and phone JSON to the upstream claim path', async () => {
		await POST(
			eventFor('http://origin/api/v1/patient/appointments/claim', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ checkin_code: 'ABCDEF', patient_phone: '081234567890' })
			})
		);

		const { url, init } = lastCall();
		expect(url).toBe('http://127.0.0.1:18080/api/v1/patient/appointments/claim');
		expect(init.method).toBe('POST');
		expect(init.body).toBe(
			JSON.stringify({ checkin_code: 'ABCDEF', patient_phone: '081234567890' })
		);
	});

	it('preserves a 409 already-owned status from upstream', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(
				JSON.stringify({ success: false, error: 'Janji temu ini sudah terdaftar pada akun lain.' }),
				{ status: 409, headers: { 'Content-Type': 'application/json' } }
			)
		);
		const res = await POST(
			eventFor('http://origin/api/v1/patient/appointments/claim', {
				method: 'POST',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ checkin_code: 'ABCDEF', patient_phone: '081234567890' })
			})
		);

		expect(res.status).toBe(409);
		expect(await res.text()).toContain('sudah terdaftar pada akun lain');
	});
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
