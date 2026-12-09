import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import { listAuditEvents } from './admin';
import type { AuditEventRow } from '../types/api';

/**
 * Regression: the audit page reads `result.data.data` / `result.data.total`
 * (see `apps/web/src/routes/admin/audit/+page.svelte`), so `listAuditEvents`
 * must return the WHOLE Go envelope as its data — `{data, total, limit,
 * offset}` — not just the rows array.
 *
 * The Go handler (`ListAuditEvents` in `apps/api/internal/handler/audit.go`)
 * answers the standard envelope `{success: true, data: [...], total, limit,
 * offset}`. The plain `apiFetch` unwraps any body carrying a `success` key
 * down to `envelope.data`, so it handed the page a bare array: `total` was
 * `undefined` and `result.data.data` was `undefined`, and `rows.length`
 * threw a TypeError mid-flush — leaving `/admin/audit` on its loading
 * spinner forever (Dec 2026, prod, 3 browsers). This file pins the contract
 * the page actually needs, against the literal body the handler sends.
 */

const fetchMock = vi.fn();

/** One audit row, shaped the way the Go handler serialises it. */
function auditRow(overrides: Partial<AuditEventRow> = {}): AuditEventRow {
	return {
		id: '019a0000-0000-7000-8000-000000000001',
		occurred_at: '2026-12-09T05:15:00Z',
		actor_type: 'user',
		actor_email: 'admin@sigap.local',
		action: 'audit.list',
		action_label: 'Log audit dibaca',
		resource_type: 'audit_events',
		event_hash: 'abcdef0123456789',
		...overrides
	};
}

/** The literal body `ListAuditEvents` writes: success + rows + total on top. */
function auditEnvelopeBody(rows: AuditEventRow[], total = rows.length) {
	return {
		success: true,
		data: rows,
		total,
		limit: 100,
		offset: 0
	};
}

beforeEach(() => {
	fetchMock.mockReset();
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
});

describe('listAuditEvents keeps the whole Go envelope (audit page contract)', () => {
	it('returns total and rows at result.data.total / result.data.data', async () => {
		fetchMock.mockResolvedValue(
			new Response(JSON.stringify(auditEnvelopeBody([auditRow()], 1)), {
				status: 200,
				headers: { 'Content-Type': 'application/json' }
			})
		);

		const result = await listAuditEvents({ limit: 100, offset: 0 });
		expect(result.ok).toBe(true);
		if (!result.ok) return;
		// The page does `rows = result.data.data; total = result.data.total`.
		// Both must be real values, not undefined on an unwrapped array.
		expect(result.data.total).toBe(1);
		expect(result.data.data).toHaveLength(1);
		expect(result.data.data[0].action).toBe('audit.list');
		expect(result.data.limit).toBe(100);
		expect(result.data.offset).toBe(0);
	});

	it('keeps total across pages while rows are only the current page', async () => {
		// Page 2 of a 250-row log: 100 rows in hand, total still 250 — the
		// "Muat lebih banyak" control and the "Menampilkan X dari Y" line
		// both read this, and an unwrapped array has no total to read.
		const rows = Array.from({ length: 100 }, (_, i) =>
			auditRow({ id: `019a0000-0000-7000-8000-0000000000${String(i).padStart(2, '0')}` })
		);
		fetchMock.mockResolvedValue(
			new Response(
				JSON.stringify({ ...auditEnvelopeBody(rows, 250), limit: 100, offset: 100 }),
				{
					status: 200,
					headers: { 'Content-Type': 'application/json' }
				}
			)
		);

		const result = await listAuditEvents({ limit: 100, offset: 100 });
		expect(result.ok).toBe(true);
		if (!result.ok) return;
		expect(result.data.total).toBe(250);
		expect(result.data.data).toHaveLength(100);
		expect(result.data.offset).toBe(100);
	});

	it('lets the page do rows.length without throwing', async () => {
		fetchMock.mockResolvedValue(
			new Response(JSON.stringify(auditEnvelopeBody([auditRow()], 1)), {
				status: 200,
				headers: { 'Content-Type': 'application/json' }
			})
		);

		const result = await listAuditEvents();
		expect(result.ok).toBe(true);
		if (!result.ok) return;
		// Exactly what the page does on mount; on the unwrapped array this
		// threw `TypeError: Cannot read properties of undefined (reading
		// 'length')` because `result.data.data` was undefined.
		const rows = result.data.data;
		expect(() => rows.length).not.toThrow();
		expect(rows.length).toBe(1);
	});
});
