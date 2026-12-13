import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';

/**
 * The audit page shows one action in two places: the filter dropdown
 * (`ACTION_OPTIONS` in +page.svelte, written by hand) and the table row
 * (`action_label`, rendered by the Go handler's `auditActionLabels` map).
 * The two lists drifted: the dropdown said "Janji dibuat" / "Faskes
 * dibuat" while rows said "Janji temu dibuat" / "Fasilitas dibuat", and
 * eight dropdown options named actions the server never emits (so the
 * filter could only ever return zero rows, and a row for the real
 * action — e.g. `user.role.granted` — rendered its raw machine name).
 *
 * This test reads both sources the way appointmentForm.test.ts reads
 * booking.go, and pins them together: every dropdown option must carry
 * exactly the label the server puts on the row. A new option without a
 * server label, or a rename on only one side, fails here instead of
 * confusing the operator.
 */

const here = dirname(fileURLToPath(import.meta.url));

const pageSource = readFileSync(join(here, '+page.svelte'), 'utf-8');
const auditGo = readFileSync(
	join(here, '..', '..', '..', '..', '..', 'api', 'internal', 'handler', 'audit.go'),
	'utf-8'
);

/** Dropdown options as written in the page: `{ value: '…', label: '…' }`. */
function dropdownOptions(): Array<{ value: string; label: string }> {
	return [...pageSource.matchAll(/\{ value: '([^']+)', label: '([^']+)' \}/g)].map((match) => ({
		value: match[1],
		label: match[2]
	}));
}

/** Server row labels: the `auditActionLabels` map entries in audit.go. */
function serverLabels(): Map<string, string> {
	const mapBody = auditGo.split('var auditActionLabels = map[string]string{')[1]?.split('\n}')[0];
	expect(mapBody, 'auditActionLabels map not found in audit.go').toBeTruthy();
	return new Map(
		[...mapBody.matchAll(/"([a-z0-9_.]+)":\s+"([^"]+)"/g)].map((match) => [match[1], match[2]])
	);
}

describe('audit action labels agree between dropdown and row', () => {
	it('finds both label sources', () => {
		expect(dropdownOptions().length).toBeGreaterThan(0);
		expect(serverLabels().size).toBeGreaterThan(0);
	});

	it('gives every dropdown option the exact label the server puts on the row', () => {
		const labels = serverLabels();
		const mismatches = dropdownOptions()
			.filter((option) => labels.get(option.value) !== option.label)
			.map(
				(option) =>
					`${option.value}: dropdown "${option.label}" vs row "${labels.get(option.value) ?? '(no server label — row shows the raw action)'}"`
			);
		expect(mismatches).toEqual([]);
	});

	it('has no duplicate dropdown values', () => {
		const values = dropdownOptions().map((option) => option.value);
		expect(new Set(values).size).toBe(values.length);
	});
});
