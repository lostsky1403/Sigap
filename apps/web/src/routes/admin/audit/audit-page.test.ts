import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import { writable } from 'svelte/store';
import type { AuditEventRow } from '$lib/api/types/api';

/**
 * /admin/audit (B4 + B5, Dec 2026).
 *
 * `$app/stores` is only populated by a running SvelteKit router, which does
 * not exist in jsdom, so the page store is mocked here — and, unlike the
 * read-only mocks elsewhere, the mocked `goto` UPDATES it, the way the real
 * SvelteKit router does on a client-side navigation. That is the whole point
 * of these tests: the B5 bug was that the page wrote the URL with
 * `history.replaceState` (invisible to `$page`) instead of `goto`, so the
 * derived filters stayed stale. A mock `goto` that does not move the store
 * would let the bug pass.
 *
 * The data is faked at the network boundary, so every assertion passes only
 * if the real client, the real envelope, and the real page agree. The fetch
 * mock also faithfully simulates the server's self-log: `ListAuditEvents`
 * writes its own `audit.list` row AFTER the response is built, so the next
 * call sees one more row at the top and the newest-first page shifts by
 * one — page 2's first row is page 1's last row (the B4 overlap).
 */

const pageHolder = vi.hoisted(() => ({ store: null as ReturnType<typeof writable> | null }));

vi.mock('$app/stores', () => {
	const store = writable({
		url: new URL('http://localhost/admin/audit'),
		params: {} as Record<string, string>
	});
	pageHolder.store = store;
	return { page: store };
});

vi.mock('$app/navigation', () => ({
	goto: vi.fn(async (url: URL | string) => {
		pageHolder.store?.set({
			url: new URL(url.toString(), 'http://localhost'),
			params: {}
		});
	})
}));

const AuditPage = (await import('./+page.svelte')).default;

const fetchMock = vi.fn();

/** One audit row, shaped the way the Go handler serialises it. */
function auditRow(id: string, action = 'audit.list'): AuditEventRow {
	return {
		id,
		occurred_at: '2026-12-09T05:15:00Z',
		actor_type: 'user',
		actor_email: 'admin@sigap.local',
		action,
		action_label: action === 'appointment.created' ? 'Janji temu dibuat' : 'Log audit dibaca',
		resource_type: 'audit',
		metadata: {},
		event_hash: 'abcdef0123456789'
	};
}

/**
 * The 270-row universe the fetch mock serves, newest first. Every 5th row
 * is an `appointment.created` (54 rows) so the action filter has something
 * real to return; the rest are `audit.list`.
 */
function buildUniverse(): AuditEventRow[] {
	return Array.from({ length: 270 }, (_, i) =>
		auditRow(`row-${String(i + 1).padStart(3, '0')}`, (i + 1) % 5 === 0 ? 'appointment.created' : 'audit.list')
	);
}

let universe: AuditEventRow[] = [];
let selfLogCounter = 0;

function installFetchMock() {
	fetchMock.mockImplementation(async (input: string) => {
		const url = new URL(input, 'http://localhost');
		const limit = Number(url.searchParams.get('limit') ?? '100');
		const offset = Number(url.searchParams.get('offset') ?? '0');
		const action = url.searchParams.get('action') ?? '';
		// Slice FIRST, then append the self-log row — exactly like the Go
		// handler, which writes the response before logging the read.
		const pool = action === '' ? universe : universe.filter((row) => row.action === action);
		const data = pool.slice(offset, offset + limit);
		const body = { success: true, data, total: pool.length, limit, offset };
		selfLogCounter += 1;
		universe.unshift(auditRow(`self-log-${selfLogCounter}`));
		return new Response(JSON.stringify(body), {
			status: 200,
			headers: { 'content-type': 'application/json' }
		});
	});
}

function fetchUrls(): string[] {
	return fetchMock.mock.calls.map((call) => String(call[0]));
}

function rowCount(): number {
	return document.querySelectorAll('tbody tr').length;
}

beforeEach(() => {
	document.body.innerHTML = '';
	universe = buildUniverse();
	selfLogCounter = 0;
	fetchMock.mockReset();
	installFetchMock();
	vi.stubGlobal('fetch', fetchMock);
	pageHolder.store?.set({ url: new URL('http://localhost/admin/audit'), params: {} });
});

afterEach(() => {
	vi.unstubAllGlobals();
});

describe('audit page load-more (B4)', () => {
	it('appends page 2 and recovers the button when page 2 overlaps page 1 by one row', async () => {
		render(AuditPage);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 270 kejadian/)).toBeTruthy());
		expect(rowCount()).toBe(100);

		const button = screen.getByRole('button', { name: 'Muat lebih banyak' });
		await fireEvent.click(button);

		// Page 2 arrives with 100 rows whose first id duplicates page 1's
		// last row (the self-log shift). The list must hold 199 unique
		// rows, and the button must come back — on the unfixed page the
		// duplicate key broke the flush, the button stayed "Memuat..."
		// and the count stayed at 100.
		await waitFor(
			() => expect(screen.getByText(/Menampilkan 199 dari 271 kejadian/)).toBeTruthy(),
			{ timeout: 5000 }
		);
		expect(rowCount()).toBe(199);
		expect(screen.getByRole('button', { name: 'Muat lebih banyak' })).toBeTruthy();
		expect(fetchUrls().some((url) => url.includes('offset=100'))).toBe(true);
	});
});

describe('audit page action filter (B5)', () => {
	it('fetches with the chosen action and shows only matching rows', async () => {
		render(AuditPage);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 270 kejadian/)).toBeTruthy());

		const select = screen.getByLabelText('Aksi') as HTMLSelectElement;
		await fireEvent.change(select, { target: { value: 'appointment.created' } });

		// The fetch for the new filter MUST carry the action param — on the
		// unfixed page it went out without one, so the table stayed
		// unfiltered even though the URL said ?action=appointment.created.
		await waitFor(
			() => expect(fetchUrls().some((url) => url.includes('action=appointment.created'))).toBe(true),
			{ timeout: 5000 }
		);
		await waitFor(() => expect(screen.getByText(/Menampilkan 54 dari 54 kejadian/)).toBeTruthy());
		expect(rowCount()).toBe(54);
		// The select keeps showing the chosen filter (on the unfixed page
		// AdminReadState recreated the slot on the loading change and the
		// stale derived filters reset it to "Semua aksi").
		expect((screen.getByLabelText('Aksi') as HTMLSelectElement).value).toBe('appointment.created');
		// Every visible row is the chosen action.
		for (const cell of Array.from(document.querySelectorAll('tbody tr td:nth-child(3)'))) {
			expect(cell.textContent).toBe('Janji temu dibuat');
		}
	});

	it('clearing the filter fetches unfiltered again', async () => {
		render(AuditPage);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 270 kejadian/)).toBeTruthy());

		const select = screen.getByLabelText('Aksi') as HTMLSelectElement;
		await fireEvent.change(select, { target: { value: 'appointment.created' } });
		await waitFor(() => expect(screen.getByText(/Menampilkan 54 dari 54 kejadian/)).toBeTruthy());

		await fireEvent.click(screen.getByRole('button', { name: 'Hapus filter' }));
		await waitFor(
			() =>
				expect(
					fetchUrls().some((url) => url.includes('/api/v1/admin/audit-events') && !url.includes('action='))
				).toBe(true),
			{ timeout: 5000 }
		);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 27[12] kejadian/)).toBeTruthy());
		expect((screen.getByLabelText('Aksi') as HTMLSelectElement).value).toBe('');
	});
});

describe('audit page empty filter result (filter kosong)', () => {
	it('keeps the filter bar visible when the filter matches zero rows', async () => {
		render(AuditPage);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 270 kejadian/)).toBeTruthy());

		const select = screen.getByLabelText('Aksi') as HTMLSelectElement;
		await fireEvent.change(select, { target: { value: 'facility.deleted' } });

		// The filtered fetch returns zero rows — `facility.deleted` has no
		// row in the 270-row universe. On the unfixed page AdminReadState
		// rendered only the EmptyState and the whole filter form vanished,
		// so the operator could not see or clear the filter.
		await waitFor(
			() => expect(fetchUrls().some((url) => url.includes('action=facility.deleted'))).toBe(true),
			{ timeout: 5000 }
		);
		await waitFor(() => expect(screen.getByText('Belum ada kejadian audit')).toBeTruthy());
		expect(rowCount()).toBe(0);
		// The filter bar must stay: the select keeps the chosen value and
		// the reset button stays reachable.
		expect((screen.getByLabelText('Aksi') as HTMLSelectElement).value).toBe('facility.deleted');
		expect(screen.getByRole('button', { name: 'Hapus filter' })).toBeTruthy();
	});

	it('clearing the filter from the empty result brings the list back', async () => {
		render(AuditPage);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 270 kejadian/)).toBeTruthy());

		const select = screen.getByLabelText('Aksi') as HTMLSelectElement;
		await fireEvent.change(select, { target: { value: 'facility.deleted' } });
		await waitFor(() => expect(screen.getByText('Belum ada kejadian audit')).toBeTruthy());
		expect((screen.getByLabelText('Aksi') as HTMLSelectElement).value).toBe('facility.deleted');

		await fireEvent.click(screen.getByRole('button', { name: 'Hapus filter' }));
		await waitFor(
			() =>
				expect(
					fetchUrls().some((url) => url.includes('/api/v1/admin/audit-events') && !url.includes('action='))
				).toBe(true),
			{ timeout: 5000 }
		);
		await waitFor(() => expect(screen.getByText(/Menampilkan 100 dari 27[12] kejadian/)).toBeTruthy());
		expect(rowCount()).toBe(100);
		expect((screen.getByLabelText('Aksi') as HTMLSelectElement).value).toBe('');
	});
});
