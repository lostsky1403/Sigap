import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import { claimAppointment, listMyAppointments } from './patient';

/**
 * P-14: the patient-portal client contract for the claim.
 *
 * WHY THIS FILE EXISTS. The method, path, and body shape are the facts
 * most likely to drift, and they drift silently: a POST becoming a GET
 * still returns a response, still type-checks, and still renders a page.
 * The only thing that catches it is an assertion naming the exact
 * triple — the same reasoning as the admin mutation contract test.
 *
 * The claim proof is the check-in code AND the booking phone, forwarded
 * verbatim in one JSON body. The server normalizes the phone digits-only;
 * the client never rewrites it, so a formatted number the citizen typed
 * reaches the server exactly as typed.
 */

const fetchMock = vi.fn();

beforeEach(() => {
	fetchMock.mockReset();
	// A FACTORY, not a single shared Response. A Response body can only be read
	// once, and the client reads every response body, so reusing one instance
	// across calls makes the second call throw "Body is unusable" — a test
	// artifact that looks exactly like a client defect.
	fetchMock.mockImplementation(async () =>
		new Response(
			JSON.stringify({
				appointment_id: 'dddddddd-dddd-dddd-dddd-dddddddddddd',
				facility_name: 'Faskes Test',
				appointment_time: '2026-12-05T02:00:00Z',
				appointment_status: 'scheduled'
			}),
			{ status: 200, headers: { 'Content-Type': 'application/json' } }
		)
	);
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
});

function lastCall(): { url: string; init: RequestInit } {
	const [input, init] = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
	return { url: String(input), init: init as RequestInit };
}

describe('claimAppointment (P-14)', () => {
	it('POSTs the code and phone as JSON to the claim path', async () => {
		const result = await claimAppointment('ABCDEF', '0812 3456 7890');

		expect(result.ok).toBe(true);
		const { url, init } = lastCall();
		expect(url).toBe('/api/v1/patient/appointments/claim');
		expect(init.method).toBe('POST');
		expect(init.body).toBe(
			JSON.stringify({ checkin_code: 'ABCDEF', patient_phone: '0812 3456 7890' })
		);
	});

	it('returns the flat claimed appointment without an envelope', async () => {
		const result = await claimAppointment('ABCDEF', '081234567890');

		expect(result.ok).toBe(true);
		if (!result.ok) return;
		expect(result.data.appointment_id).toBe('dddddddd-dddd-dddd-dddd-dddddddddddd');
		expect(result.data.facility_name).toBe('Faskes Test');
		expect(result.data.appointment_status).toBe('scheduled');
	});

	it('surfaces a 409 already-owned failure with the server message', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(
				JSON.stringify({ success: false, error: 'Janji temu ini sudah terdaftar pada akun lain.' }),
				{ status: 409, headers: { 'Content-Type': 'application/json' } }
			)
		);
		const result = await claimAppointment('ABCDEF', '081234567890');

		expect(result.ok).toBe(false);
		if (result.ok) return;
		expect(result.error.status).toBe(409);
		expect(result.error.kind).toBe('conflict');
	});
});

describe('listMyAppointments', () => {
	it('still GETs the account-scoped list, untouched by the claim', async () => {
		fetchMock.mockImplementationOnce(async () =>
			new Response(JSON.stringify({ success: true, data: [] }), {
				status: 200,
				headers: { 'Content-Type': 'application/json' }
			})
		);
		const result = await listMyAppointments();

		expect(result.ok).toBe(true);
		const { url, init } = lastCall();
		expect(url).toBe('/api/v1/patient/appointments');
		expect(init.method).toBe('GET');
	});
});
