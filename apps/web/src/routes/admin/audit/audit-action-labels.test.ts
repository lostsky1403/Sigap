import { readFileSync, readdirSync } from 'node:fs';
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
 *
 * It also pins coverage in the other direction. The dropdown once
 * listed only mutations plus `audit.list`, so the actions filling
 * production — `authz.denied` first, then the read/list actions —
 * could not be filtered at all. Every action the Go code emits into
 * `audit_events` must now be a dropdown option, or sit in
 * EXCLUDED_ACTIONS below with the reason it stays out. Nothing may be
 * left out silently, and no option may name an action the server
 * never emits (the original phantom-option defect).
 */

const here = dirname(fileURLToPath(import.meta.url));

const pageSource = readFileSync(join(here, '+page.svelte'), 'utf-8');
const apiRoot = join(here, '..', '..', '..', '..', '..', 'api');
const auditGo = readFileSync(join(apiRoot, 'internal', 'handler', 'audit.go'), 'utf-8');

/**
 * Emitted-looking action strings that are deliberately NOT dropdown
 * options, each with its reason. An action belongs here only when it
 * never lands in `audit_events`; a real audit action the operator
 * cannot filter is a defect, however noisy it is.
 */
const EXCLUDED_ACTIONS: ReadonlyMap<string, string> = new Map([
	[
		'queue_created',
		'SSE frame action published to subscribers in queue.go, never written to audit_events (the audit row is queue.generate)'
	]
]);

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

/**
 * Every action string the Go code writes to `audit_events`, derived
 * from the emission sites rather than a hand-kept list: the `log*`
 * helpers take the action as a literal argument, and the two direct
 * `audit.Event{...}` writes name it in the `Action:` field. Test files
 * are skipped — fixtures are not production emissions.
 */
function emittedActions(): Set<string> {
	const helpersWithActor = [
		'logAccess',
		'logQueueAccess',
		'logServiceUnitAccess',
		'logScheduleAccess',
		'logAppointmentAccess',
		'logPractitionerAccess',
		'logUserAccess',
		'logOrgAccess',
		'logAdminConsentEvent'
	];
	const helpersWithoutActor = ['logBookingEvent', 'logConsentEvent', 'logPatientEvent'];
	const patterns = [
		new RegExp(`\\.(?:${helpersWithActor.join('|')})\\(\\s*r,\\s*actor,\\s*"([a-z0-9_.]+)"`, 'g'),
		new RegExp(`\\.(?:${helpersWithoutActor.join('|')})\\(\\s*r,\\s*"([a-z0-9_.]+)"`, 'g'),
		/\.log\(\s*actor,\s*"([a-z0-9_.]+)"/g,
		/Action:\s*"([a-z0-9_.]+)"/g
	];
	const actions = new Set<string>();
	const walk = (dir: string) => {
		for (const entry of readdirSync(dir, { withFileTypes: true })) {
			const path = join(dir, entry.name);
			if (entry.isDirectory()) walk(path);
			else if (entry.name.endsWith('.go') && !entry.name.endsWith('_test.go')) {
				const source = readFileSync(path, 'utf-8');
				for (const pattern of patterns) {
					for (const match of source.matchAll(pattern)) actions.add(match[1]);
				}
			}
		}
	};
	walk(apiRoot);
	// Migration 0022 writes the chain genesis row from SQL, not Go. It is
	// a real audit_events action the operator must be able to filter, so
	// it joins the emitted set from its actual source instead of being
	// excluded or hand-waved.
	const genesisMigration = readFileSync(
		join(apiRoot, '..', '..', 'packages', 'db', 'migrations', '0022_audit_chain_v2.sql'),
		'utf-8'
	);
	if (genesisMigration.includes("'audit.chain.genesis'")) actions.add('audit.chain.genesis');
	return actions;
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

	it('offers every action the server emits, or excludes it explicitly', () => {
		const offered = new Set(dropdownOptions().map((option) => option.value));
		const missing = [...emittedActions()]
			.filter((action) => !offered.has(action) && !EXCLUDED_ACTIONS.has(action))
			.sort();
		expect(
			missing,
			'actions written to audit_events that the operator cannot filter — add a dropdown option, or an EXCLUDED_ACTIONS entry with the reason'
		).toEqual([]);
	});

	it('offers no phantom option the server never emits', () => {
		const emitted = emittedActions();
		const phantom = dropdownOptions()
			.map((option) => option.value)
			.filter((value) => !emitted.has(value) || EXCLUDED_ACTIONS.has(value));
		expect(phantom).toEqual([]);
	});

	it('labels the facility column with the product term, not "Faskes"', () => {
		expect(pageSource).toContain("{ label: 'Fasilitas', secondary: true }");
		expect(pageSource).not.toContain("label: 'Faskes'");
	});
});
