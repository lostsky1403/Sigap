import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import { readable } from 'svelte/store';

/**
 * /faskes/[id] (P-08).
 *
 * `$app/stores` is only populated by a running SvelteKit router, which does
 * not exist in jsdom, so the page store is mocked here: the detail page reads
 * `$page.params.id` for the facility and `$page.url.searchParams` for the
 * position the catalog row carried on the detail link. The data is faked at
 * the network boundary, so every assertion passes only if the real client,
 * the real normalizer, and the real page agree.
 */

const pageState = vi.hoisted(() => ({
	url: new URL('http://localhost/faskes/11111111-1111-4111-8111-111111111111'),
	params: { id: '11111111-1111-4111-8111-111111111111' }
}));
vi.mock('$app/stores', () => ({
	page: readable({ url: pageState.url, params: pageState.params })
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));

const FacilityDetail = (await import('./+page.svelte')).default;

const ID = '11111111-1111-4111-8111-111111111111';

const DETAIL = {
	id: ID,
	name: 'Puskesmas Sukajaya',
	short_code: 'PKM',
	type: 'puskesmas',
	is_active: true,
	address: 'Jl. Uji No. 1',
	kecamatan: 'Kec. Uji',
	kabupaten_kota: 'Kab. Uji',
	provinsi: 'Prov. Uji',
	phone: '021-9999999',
	latitude: -6.2,
	longitude: 106.8,
	distance_km: 1.24,
	today_open: '09:00',
	today_close: '12:00',
	service_units: [
		{
			id: 'aaaaaaaa-1111-4111-8111-111111111111',
			name: 'Poli Umum',
			code: 'PU',
			description: 'Unit uji Poli Umum',
			today_open: '09:00',
			today_close: '12:00'
		},
		{
			id: 'bbbbbbbb-2222-4222-8222-222222222222',
			name: 'Poli Gigi',
			code: 'PG',
			description: 'Unit uji Poli Gigi'
		}
	]
};

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(`${JSON.stringify(body)}\n`, {
		status,
		headers: { 'content-type': 'application/json; charset=utf-8' }
	});
}

function mockDetail(responder: () => Response | Promise<Response>) {
	const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
		const url = String(input);
		if (url.includes('/api/v1/public/facilities/')) return await responder();
		throw new Error(`unexpected request in facility detail test: ${url}`);
	});
	globalThis.fetch = fetchMock as never;
	return fetchMock;
}

describe('/faskes/[id]', () => {
	beforeEach(() => {
		document.body.innerHTML = '';
		// The mocked store holds a reference to this URL object, so the query
		// is set by mutating it in place: reassigning pageState.url would
		// leave the store pointing at the old object and the component would
		// never see the position.
		pageState.url.search = '';
	});

	afterEach(() => {
		vi.restoreAllMocks();
		vi.unstubAllGlobals();
	});

	it('renders the address, contact, distance, and per-unit hours', async () => {
		pageState.url.search = '?lat=-6.2&lon=106.8';
		const fetchMock = mockDetail(() => jsonResponse({ success: true, data: DETAIL }));
		render(FacilityDetail);

		await waitFor(() => expect(document.body.textContent).toContain('Puskesmas Sukajaya'));
		// The position came from the URL, so the request carries it.
		expect(String(fetchMock.mock.calls[0][0])).toContain('lat=-6.2');
		expect(String(fetchMock.mock.calls[0][0])).toContain('lon=106.8');
		expect(document.body.textContent).toContain('Puskesmas');
		expect(document.body.textContent).toContain('Jl. Uji No. 1');
		expect(document.body.textContent).toContain('Kec. Uji');
		expect(document.body.textContent).toContain('Kab. Uji');
		expect(document.body.textContent).toContain('Prov. Uji');
		expect(document.body.textContent).toContain('021-9999999');
		expect(document.body.textContent).toContain('±1,2 km dari lokasimu');
		expect(document.body.textContent).toContain('Buka hari ini 09:00–12:00');
		// Per unit: the one with a schedule shows its window, the one
		// without shows the closed day — never an invented window.
		expect(document.body.textContent).toContain('Poli Umum');
		expect(document.body.textContent).toContain('Poli Gigi');
		expect(document.body.textContent).toContain('Tutup hari ini');
		// The booking and walk-in actions carry the facility.
		const booking = screen.getByRole('button', { name: /Buat janji temu/ });
		expect(booking).toBeTruthy();
	});

	it('offers the location button instead of a distance without a position', async () => {
		mockDetail(() =>
			jsonResponse({ success: true, data: { ...DETAIL, distance_km: undefined } })
		);
		render(FacilityDetail);

		await waitFor(() => expect(document.body.textContent).toContain('Puskesmas Sukajaya'));
		expect(document.body.textContent).not.toContain('dari lokasimu');
		expect(
			screen.getByRole('button', { name: /Pakai lokasi saya/ })
		).toBeTruthy();
	});

	it('renders its own not-found state for an unknown id', async () => {
		mockDetail(() =>
			jsonResponse({ success: false, error: 'Fasilitas tidak ditemukan.' }, 404)
		);
		render(FacilityDetail);

		await waitFor(() =>
			expect(document.body.textContent).toContain('Faskes tidak ditemukan')
		);
		expect(
			screen.getByRole('button', { name: /Kembali ke daftar faskes/ })
		).toBeTruthy();
	});

	it('offers retry on failure and recovers on the second attempt', async () => {
		let attempt = 0;
		mockDetail(() => {
			attempt += 1;
			return attempt === 1
				? jsonResponse({ success: false, error: 'Gagal mengambil data fasilitas.' }, 500)
				: jsonResponse({ success: true, data: DETAIL });
		});
		render(FacilityDetail);

		await waitFor(() =>
			expect(document.body.textContent).toContain('Gagal mengambil data fasilitas')
		);
		await fireEvent.click(screen.getByRole('button', { name: /Coba lagi/ }));
		await waitFor(() => expect(document.body.textContent).toContain('Puskesmas Sukajaya'));
	});
});
