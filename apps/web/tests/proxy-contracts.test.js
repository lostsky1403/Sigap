import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const root = path.join(__dirname, '..');
const repoRoot = path.join(root, '..', '..');
const apiRoot = path.join(root, 'src', 'routes', 'api', 'v1');

const walk = (directory) =>
	fs.readdirSync(directory, { withFileTypes: true }).flatMap((entry) => {
		const entryPath = path.join(directory, entry.name);
		return entry.isDirectory() ? walk(entryPath) : [entryPath];
	});

const relativeRoute = (file) => path.relative(apiRoot, file).split(path.sep).join('/');
const discoveredRoutes = walk(apiRoot)
	.filter((file) => path.basename(file) === '+server.ts')
	.map(relativeRoute)
	.sort();

const manifest = [
	{
		route: 'admin/appointments/+server.ts',
		methods: { GET: ["'/api/v1/admin/appointments'"], POST: ["'/api/v1/admin/appointments'"] }
	},
	{
		route: 'admin/appointments/[id]/status/+server.ts',
		methods: { PATCH: ["`/api/v1/admin/appointments/${encodeURIComponent(event.params.id ?? '')}/status`"] }
	},
	{
		// P-19: the appointment MUTATION OPTIONS proxy. GET only — the
		// options endpoint is a read, and the appointment mutation keeps
		// its own POST handler on the sibling route. (This entry was
		// missing from the manifest although the proxy shipped with
		// P-19, so the manifest count was stale; D1 restores it.)
		route: 'admin/appointments/options/+server.ts',
		methods: { GET: ["'/api/v1/admin/appointments/options'"] }
	},
	{
		route: 'admin/facilities/+server.ts',
		methods: { GET: ["'/api/v1/admin/facilities'"], POST: ["'/api/v1/admin/facilities'"] }
	},
	{
		route: 'admin/facilities/[id]/+server.ts',
		methods: {
			GET: ["`/api/v1/admin/facilities/${encodeURIComponent(event.params.id ?? '')}`"],
			PATCH: ["`/api/v1/admin/facilities/${encodeURIComponent(event.params.id ?? '')}`"],
			// P-15: the guarded delete. DELETE forwards to the same member
			// path; the backend refuses with 409 when the facility has any
			// child data, so this method must exist here rather than the
			// client calling the API directly.
			DELETE: ["`/api/v1/admin/facilities/${encodeURIComponent(event.params.id ?? '')}`"]
		}
	},
	{
		route: 'admin/facilities/[id]/deactivate/+server.ts',
		methods: {
			PATCH: ["`/api/v1/admin/facilities/${encodeURIComponent(event.params.id ?? '')}/deactivate`"]
		}
	},
	{
		// P-15: deactivation is reversible. The reactivate proxy mirrors
		// deactivate exactly — same permission, same scope, same
		// string-typed `is_active` response.
		route: 'admin/facilities/[id]/reactivate/+server.ts',
		methods: {
			PATCH: ["`/api/v1/admin/facilities/${encodeURIComponent(event.params.id ?? '')}/reactivate`"]
		}
	},
	{
		route: 'admin/notifications/+server.ts',
		methods: {
			GET: ['`/api/v1/admin/notifications${query}`'],
			POST: ["'/api/v1/admin/notifications'"]
		}
	},
	{
		// P-18: the audit-log read proxy. GET only — the audit log is
		// append-only and there is no write surface to forward. The query
		// string carries every filter (action, actor_type, from, to,
		// limit, offset), so it must be forwarded or the filters are
		// silent no-ops.
		route: 'admin/audit-events/+server.ts',
		methods: { GET: ['`/api/v1/admin/audit-events${query}`'] }
	},
	{
		route: 'admin/notifications/summary/+server.ts',
		methods: { GET: ['`/api/v1/admin/notifications/summary${query}`'] }
	},
	{
		route: 'admin/notifications/[id]/cancel/+server.ts',
		methods: { POST: ["`/api/v1/admin/notifications/${encodeURIComponent(event.params.id ?? '')}/cancel`"] }
	},
	{
		route: 'admin/notifications/[id]/retry/+server.ts',
		methods: { POST: ["`/api/v1/admin/notifications/${encodeURIComponent(event.params.id ?? '')}/retry`"] }
	},
	{
		route: 'admin/organizations/+server.ts',
		methods: {
			GET: ['`/api/v1/admin/organizations${query}`'],
			POST: ["'/api/v1/admin/organizations'"]
		}
	},
	{
		route: 'admin/organizations/[id]/+server.ts',
		methods: {
			GET: ["`/api/v1/admin/organizations/${encodeURIComponent(event.params.id ?? '')}`"],
			PATCH: ["`/api/v1/admin/organizations/${encodeURIComponent(event.params.id ?? '')}`"]
		}
	},
	{
		route: 'admin/roles/+server.ts',
		methods: { GET: ["'/api/v1/admin/roles'"] }
	},
	{
		route: 'admin/users/+server.ts',
		methods: { GET: ['`/api/v1/admin/users${query}`'] }
	},
	{
		route: 'admin/users/[id]/+server.ts',
		methods: { GET: ["`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}`"] }
	},
	{
		route: 'admin/users/[id]/roles/+server.ts',
		methods: {
			PATCH: ["`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}/roles`"]
		}
	},
	{
		// Offboarding: disable/enable proxies mirror the roles proxy —
		// PATCH only, guards owned by the backend (409 verbatim).
		route: 'admin/users/[id]/disable/+server.ts',
		methods: {
			PATCH: ["`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}/disable`"]
		}
	},
	{
		route: 'admin/users/[id]/enable/+server.ts',
		methods: {
			PATCH: ["`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}/enable`"]
		}
	},
	{
		route: 'admin/queues/+server.ts',
		methods: { GET: ['`/api/v1/admin/queues${query}`'] }
	},
	{
		route: 'admin/queues/[id]/+server.ts',
		methods: { GET: ["`/api/v1/admin/queues/${encodeURIComponent(event.params.id ?? '')}`"] }
	},
	{
		route: 'admin/queues/[id]/status/+server.ts',
		methods: { PATCH: ["`/api/v1/admin/queues/${encodeURIComponent(event.params.id ?? '')}/status`"] }
	},
	{
		// P-12: the practitioner catalog proxy. GET forwards the query string
		// (the `?facility_id=` filter), POST is the create.
		route: 'admin/practitioners/+server.ts',
		methods: { GET: ['`/api/v1/admin/practitioners${query}`'], POST: ["'/api/v1/admin/practitioners'"] }
	},
	{
		// P-12: the practitioner MUTATION OPTIONS proxy. GET only — the
		// options endpoint is a read, and the practitioner mutations keep
		// their own POST/PATCH handlers on the sibling routes.
		route: 'admin/practitioners/options/+server.ts',
		methods: { GET: ["'/api/v1/admin/practitioners/options'"] }
	},
	{
		route: 'admin/practitioners/[id]/+server.ts',
		methods: {
			GET: ["`/api/v1/admin/practitioners/${encodeURIComponent(event.params.id ?? '')}`"],
			PATCH: ["`/api/v1/admin/practitioners/${encodeURIComponent(event.params.id ?? '')}`"]
		}
	},
	{
		route: 'admin/schedules/+server.ts',
		methods: { GET: ["'/api/v1/admin/schedules'"], POST: ["'/api/v1/admin/schedules'"] }
	},
	{
		// Phase 3B5.0: the schedule MUTATION OPTIONS proxy. GET only — the
		// options endpoint is a read, and the schedule mutations keep their own
		// POST/PATCH handlers on the sibling routes. Adding a mutation method
		// here would give the affordance read a write path it must never have.
		route: 'admin/schedules/options/+server.ts',
		methods: { GET: ["'/api/v1/admin/schedules/options'"] }
	},
	{
		route: 'admin/schedules/[id]/+server.ts',
		methods: {
			GET: ["`/api/v1/admin/schedules/${encodeURIComponent(event.params.id ?? '')}`"],
			PATCH: ["`/api/v1/admin/schedules/${encodeURIComponent(event.params.id ?? '')}`"]
		}
	},
	{
		route: 'admin/service-units/+server.ts',
		methods: { GET: ["'/api/v1/admin/service-units'"], POST: ["'/api/v1/admin/service-units'"] }
	},
	{
		route: 'admin/service-units/[id]/+server.ts',
		methods: {
			GET: ["`/api/v1/admin/service-units/${encodeURIComponent(event.params.id ?? '')}`"],
			PATCH: ["`/api/v1/admin/service-units/${encodeURIComponent(event.params.id ?? '')}`"]
		}
	},
	{ route: 'appointments/+server.ts', methods: { POST: ["'/api/v1/appointments'"] } },
	{ route: 'appointments/cancel/+server.ts', methods: { POST: ["'/api/v1/appointments/cancel'"] } },
	{ route: 'appointments/check-in/+server.ts', methods: { POST: ["'/api/v1/appointments/check-in'"] } },
	{
		route: 'appointments/[id]/check-in/+server.ts',
		methods: { POST: ["`/api/v1/appointments/${encodeURIComponent(event.params.id ?? '')}/check-in`"] }
	},
	{ route: 'events/beds/+server.ts', methods: { GET: ['`${resolved.base}/api/v1/events/beds`'] } },
	{
		route: 'facilities/nearby/+server.ts',
		methods: { GET: ['`/api/v1/facilities/nearby${query}`'] }
	},
	{ route: 'patient/status/+server.ts', methods: { GET: ['`/api/v1/patient/status${query}`'] } },
	{ route: 'patient/appointments/+server.ts', methods: { GET: ["'/api/v1/patient/appointments'"] } },
	{
		// P-14: the claim POST lives in its OWN route file. It used to be
		// exported from the parent appointments/+server.ts, which serves
		// POST /api/v1/patient/appointments — a path the client never calls —
		// while the client POSTs /api/v1/patient/appointments/claim and got
		// SvelteKit's 404 page. SvelteKit routing is filesystem routing: the
		// file's directory IS the served path, so a POST that forwards to the
		// claim upstream must live under appointments/claim/.
		route: 'patient/appointments/claim/+server.ts',
		methods: { POST: ["'/api/v1/patient/appointments/claim'"] }
	},
	{
		// P-18: consent withdrawal. Same two-fact proof as the claim
		// (check-in code + booking phone), same own-route-file rule: the
		// client POSTs /api/v1/patient/appointments/consent/withdraw, so
		// only a +server.ts under appointments/consent/withdraw/ serves
		// that path.
		route: 'patient/appointments/consent/withdraw/+server.ts',
		methods: { POST: ["'/api/v1/patient/appointments/consent/withdraw'"] }
	},
	{ route: 'public/facilities/+server.ts', methods: { GET: ['`/api/v1/public/facilities${query}`'] } },
	{
		route: 'public/facilities/[id]/+server.ts',
		methods: { GET: ['`/api/v1/public/facilities/${encodeURIComponent(event.params.id ?? \'\')}${query}`'] }
	},
	{ route: 'public/schedules/+server.ts', methods: { GET: ['`/api/v1/public/schedules${query}`'] } },
	{ route: 'public/service-units/+server.ts', methods: { GET: ['`/api/v1/public/service-units${query}`'] } },
	{
		// Fase 2 seal publication: signed checkpoint history, GET only,
		// no credentials forwarded, only ?limit= reaches the upstream.
		// The third seal path (/.well-known/sigap-keys) lives outside
		// api/v1, so it is pinned by seal-proxy.test.ts, not this manifest.
		route: 'public/audit-checkpoints/+server.ts',
		methods: { GET: ['`/api/v1/public/audit-checkpoints${query}`'] }
	},
	{
		route: 'public/audit-checkpoints/latest/+server.ts',
		methods: { GET: ["'/api/v1/public/audit-checkpoints/latest'"] }
	},
	{ route: 'queues/generate/+server.ts', methods: { POST: ["'/api/v1/queues/generate'"] } }
];

assert.deepEqual(
	discoveredRoutes,
	manifest.map(({ route }) => route).sort(),
	'Proxy manifest must cover exactly the 46 API proxy files'
);

const methodBlock = (source, method) => {
	const match = new RegExp(`export const ${method}\\b[\\s\\S]*?(?=\\nexport const |$)`).exec(source);
	assert.ok(match, `Expected ${method} handler to be exported`);
	return match[0];
};

const exportedMethods = (source) => [...source.matchAll(/export const ([A-Z]+): RequestHandler/g)].map((match) => match[1]);
const literalParameter = /\/(?:ID|STATUS)(?:['"`])/u;
const encodedParameter = "encodeURIComponent(event.params.id ?? '')";

for (const entry of manifest) {
	const source = fs.readFileSync(path.join(apiRoot, entry.route), 'utf8');
	assert.deepEqual(exportedMethods(source), Object.keys(entry.methods), `${entry.route} methods must match the manifest`);
	for (const [method, pathFragments] of Object.entries(entry.methods)) {
		const block = methodBlock(source, method);
		for (const pathFragment of pathFragments) {
			assert.ok(block.includes(pathFragment), `${entry.route} ${method} must forward ${pathFragment}`);
		}
	}
}

// ---------------------------------------------------------------------------
// Client path → SvelteKit route file (P-14)
//
// SvelteKit routing is filesystem routing: a client call to
// /api/v1/patient/appointments/claim is served ONLY by
// src/routes/api/v1/patient/appointments/claim/+server.ts. The old P-14 code
// exported the claim POST from the parent appointments/+server.ts, so the
// browser got SvelteKit's 404 page while every handler-level test passed —
// importing the handler and calling it with a fake event never exercises
// routing, and the manifest above even encoded the wrong location, because it
// asserted the POST block contained the claim path rather than that a route
// file existed at the path the client calls.
//
// So: every static /api/v1/... path literal a shared endpoint client calls
// must have a +server.ts at exactly that path under src/routes/api/v1, and
// that file must export the method the client uses (GET unless the call
// spells another method within its options object). Template-literal paths
// (parameterized, e.g. /admin/facilities/${id}) are covered by the manifest
// above, not here — this check is about literal paths, which is exactly the
// shape the claim bug had.
// ---------------------------------------------------------------------------

const endpointClients = ['admin.ts', 'citizen.ts', 'patient.ts', 'public.ts'];
const clientCall = /apiFetch(?:List)?<[\s\S]*?>\(\s*'(\/api\/v1\/[^']+)'/g;
const clientMethod = /method: '([A-Z]+)'/;

for (const clientFile of endpointClients) {
	const clientSource = fs.readFileSync(
		path.join(root, 'src', 'lib', 'api', 'endpoints', clientFile),
		'utf8'
	);
	const seen = new Set();
	let match;
	while ((match = clientCall.exec(clientSource)) !== null) {
		const clientPath = match[1];
		// The options object follows the path literal; the method, when the
		// call spells one, sits inside it. No method literal means apiFetch's
		// default: GET.
		const afterCall = clientSource.slice(match.index + match[0].length, match.index + match[0].length + 260);
		const methodMatch = clientMethod.exec(afterCall);
		const method = methodMatch ? methodMatch[1] : 'GET';
		const key = `${method} ${clientPath}`;
		if (seen.has(key)) continue;
		seen.add(key);

		const routeFile = path.join(apiRoot, clientPath.slice('/api/v1/'.length), '+server.ts');
		assert.ok(
			fs.existsSync(routeFile),
			`${clientFile} calls ${method} ${clientPath} but no SvelteKit route serves it: ` +
				`expected ${path.relative(root, routeFile)}`
		);
		const routeSource = fs.readFileSync(routeFile, 'utf8');
		assert.ok(
			exportedMethods(routeSource).includes(method),
			`${path.relative(root, routeFile)} must export ${method} for ${clientFile}'s ${method} ${clientPath}`
		);
	}
}

for (const entry of manifest.filter(({ route }) => route.includes('/[id]/'))) {
	const source = fs.readFileSync(path.join(apiRoot, entry.route), 'utf8');
	assert.ok(source.includes(encodedParameter), `${entry.route} must encode event.params.id`);
	assert.ok(!literalParameter.test(source), `${entry.route} must not forward literal ID or STATUS`);
}

const read = (...segments) => fs.readFileSync(path.join(repoRoot, ...segments), 'utf8');
const between = (source, start, end) => {
	const startIndex = source.indexOf(start);
	assert.notEqual(startIndex, -1, `Expected ${start}`);
	const endIndex = source.indexOf(end, startIndex + start.length);
	assert.notEqual(endIndex, -1, `Expected ${end} after ${start}`);
	return source.slice(startIndex, endIndex);
};
const assertUiCall = (file, pathFragment, method) => {
	const source = read(...file);
	const pathIndex = source.indexOf(pathFragment);
	assert.notEqual(pathIndex, -1, `${file.join('/')} must call ${pathFragment}`);
	assert.ok(source.slice(pathIndex, pathIndex + 260).includes(`method: '${method}'`), `${file.join('/')} must use ${method}`);
};

/**
 * Asserts a call is made from the page OR from the shared API client the page
 * uses.
 *
 * The citizen check-in page used to call this endpoint with an inline
 * `fetch`. Phase 3B3 moved it into `checkInAppointment()` in
 * `$lib/api/endpoints/public.ts`, which is where it belonged: the page had no
 * business knowing the URL, and the one place that does know it is also the
 * place that documents why a 401 from it means a wrong code rather than a
 * missing session.
 *
 * So the previous assertion would have failed on a refactor that made the code
 * better, and "fixing" it by moving the call back inline would undo that. The
 * contract being protected is that this page reaches this endpoint with this
 * method, not which file spells the URL — so both are accepted, and neither
 * alone is enough: the page must actually invoke the client, and the client
 * must actually issue the call.
 */
const assertUiCallViaClient = (pageFile, clientFile, importName, pathFragment, method) => {
	const pageSource = read(...pageFile);
	const clientSource = read(...clientFile);

	assert.ok(
		pageSource.includes(importName),
		`${pageFile.join('/')} must reach the endpoint through ${importName}`
	);

	const pathIndex = clientSource.indexOf(pathFragment);
	assert.notEqual(pathIndex, -1, `${clientFile.join('/')} must call ${pathFragment}`);
	assert.ok(
		clientSource.slice(pathIndex, pathIndex + 260).includes(`method: '${method}'`),
		`${clientFile.join('/')} must use ${method}`
	);
};

/**
 * Admin MUTATION wiring is a Phase 3B5 contract, and deliberately not asserted
 * here yet.
 *
 * Until Phase 3B4 these four pages each carried a private `apiFetch` helper that
 * spelled its own URL inline and called `fetch` directly. That is the exact
 * anti-pattern Phase 3B1 removed from the citizen pages, and Phase 3B4 removed it
 * here too by routing every read through `$lib/api/endpoints/admin` — which is
 * where the URL, the method, and the error normalisation belong.
 *
 * But Phase 3B4 is scoped READ-ONLY: it must not implement or rework mutation
 * execution, because 3B5 owns queue status, appointment status, facility
 * deactivate, and notification retry/cancel. Re-adding inline `fetch` calls just
 * to satisfy an assertion about *where a URL is spelled* would reintroduce the
 * duplication 3B4 exists to remove, and would put mutation execution back into a
 * read-only phase.
 *
 * So the contract is preserved where it actually lives — the shared client — and
 * re-asserted against the pages in 3B5, once the pages legitimately call it:
 *
 *   admin.ts: deactivateFacility  PATCH /api/v1/admin/facilities/:id/deactivate
 *   admin.ts: reactivateFacility  PATCH /api/v1/admin/facilities/:id/reactivate
 *   admin.ts: deleteFacility      DELETE /api/v1/admin/facilities/:id
 *   admin.ts: updateQueueTicketStatus PATCH /api/v1/admin/queues/:id/status
 *   admin.ts: updateAppointmentStatus PATCH /api/v1/admin/appointments/:id/status
 *   admin.ts: retryNotification / cancelNotification POST /api/v1/admin/notifications/:id/{op}
 *
 * Note the URL is now `/api/v1/admin/...` with an `encodeURIComponent`d id,
 * because the client prefixes the version — so the old page-local fragments
 * (`/admin/facilities/${facility.id}/deactivate`, unencoded) no longer describe
 * any correct call site even once 3B5 wires the pages.
 *
 * What is NOT deferred: the backend handler, route-registry, and RequiredPolicy
 * assertions further down this file still guard the server-side mutation
 * contract, so a backend that lost its PATCH route or its `queue.manage` policy
 * still fails here.
 */
for (const [name, exportName, pathFragment, method] of [
	['facility deactivate', 'deactivateFacility', '/api/v1/admin/facilities/${encodeURIComponent(id)}/deactivate', 'PATCH'],
	// P-15: reactivate mirrors deactivate on a sibling path.
	['facility reactivate', 'reactivateFacility', '/api/v1/admin/facilities/${encodeURIComponent(id)}/reactivate', 'PATCH'],
	// P-15: delete shares its member path with updateFacility, so the
	// fragment spans into the method line — otherwise indexOf would land
	// on the PATCH call and the DELETE assertion could never pass.
	['facility delete', 'deleteFacility', '`/api/v1/admin/facilities/${encodeURIComponent(id)}`, {\n\t\tmethod: \'DELETE\'', 'DELETE'],
	['queue status', 'updateQueueTicketStatus', '/api/v1/admin/queues/${encodeURIComponent(id)}/status', 'PATCH'],
	['appointment status', 'updateAppointmentStatus', '/api/v1/admin/appointments/${encodeURIComponent(id)}/status', 'PATCH'],
	['notification retry/cancel', 'retryNotification', '/api/v1/admin/notifications/${encodeURIComponent(id)}/retry', 'POST'],
	['notification cancel', 'cancelNotification', '/api/v1/admin/notifications/${encodeURIComponent(id)}/cancel', 'POST']
]) {
	const source = read('apps', 'web', 'src', 'lib', 'api', 'endpoints', 'admin.ts');
	assert.ok(source.includes(`export function ${exportName}(`), `admin client must still export ${exportName}`);
	assert.ok(source.includes(pathFragment), `admin client ${exportName} must call ${pathFragment}`);
	assert.ok(
		source.slice(source.indexOf(pathFragment), source.indexOf(pathFragment) + 260).includes(
			`method: '${method}'`
		),
		`admin client ${exportName} must use ${method}`
	);
}

assertUiCallViaClient(
	['apps', 'web', 'src', 'routes', 'appointments', 'check-in', '+page.svelte'],
	['apps', 'web', 'src', 'lib', 'api', 'endpoints', 'public.ts'],
	'checkInAppointment',
	'/api/v1/appointments/check-in',
	'POST'
);

/**
 * The walk-in route is the other half of that pair, and it earns its own
 * assertion because the two are easy to confuse. They produce the same kind of
 * artefact — a queue number — from different endpoints with opposite JSON
 * conventions, so a walk-in page that reached the check-in route would
 * register a duplicate ticket instead of redeeming a code.
 */
{
	const walkIn = read('apps', 'web', 'src', 'routes', 'queues', 'new', '+page.svelte');
	assert.ok(
		walkIn.includes('generateQueueTicket'),
		'the walk-in page must reach the queue engine through generateQueueTicket'
	);
	assert.ok(
		!walkIn.includes('checkInAppointment'),
		'the walk-in page must not redeem an appointment check-in code'
	);
}

const adminHandler = read('apps', 'api', 'internal', 'handler', 'admin.go');
const facilitiesRouter = between(adminHandler, 'func (h *AdminHandler) FacilitiesRouter', '// --- Validation helpers ---');
const queuesRouter = between(adminHandler, 'func (h *AdminHandler) QueuesRouter', '// isValidQueueTransition');
const appointmentsRouter = between(adminHandler, 'func (h *AdminHandler) AppointmentsRouter', '// extractAppointmentID');
const notificationHandler = read('apps', 'api', 'internal', 'handler', 'notifications.go');
const bookingHandler = read('apps', 'api', 'internal', 'handler', 'booking.go');
const routeRegistry = read('apps', 'api', 'internal', 'router', 'router.go');

for (const [name, source, fragments] of [
	['facility deactivate', facilitiesRouter, ['case http.MethodPatch:', 'strings.HasSuffix(r.URL.Path, "/deactivate")']],
	['check-in', bookingHandler, ['case http.MethodPost:', 'parts[4] == "check-in"']],
	['check-in by code', bookingHandler, ['case http.MethodPost:', 'parts[3] == "check-in"']],
	['notification retry/cancel', notificationHandler, ['case http.MethodPost:', 'strings.HasSuffix(rest, "/retry")', 'strings.HasSuffix(rest, "/cancel")']],
	['queue status', queuesRouter, ['case http.MethodPatch:', 'h.UpdateQueueStatus(w, r)']],
	['appointment status', appointmentsRouter, ['case http.MethodPatch:', 'h.UpdateAppointmentStatus(w, r)']]
]) {
	for (const fragment of fragments) {
		assert.ok(source.includes(fragment), `${name} backend contract must contain ${fragment}`);
	}
}

for (const fragment of [
	'{Method: http.MethodPatch, Path: "/api/v1/admin/facilities/", Prefix: true, RequiredPolicy: "facility.manage"}',
	'{Method: http.MethodPatch, Path: "/api/v1/admin/queues/", Prefix: true, RequiredPolicy: "queue.manage"}',
	'{Method: http.MethodPatch, Path: "/api/v1/admin/appointments/", Prefix: true, RequiredPolicy: "appointment.manage"}'
]) {
	assert.ok(routeRegistry.includes(fragment), `Backend route registry must contain ${fragment}`);
}

// ---------------------------------------------------------------------------
// GET query forwarding (Phase 3B1 P1 prerequisite)
//
// A proxy that drops `event.url.search` silently discards filters the Go
// handler already implements and validates. These assertions are derived from
// the backend source, not from assumption: a proxy MUST forward the query
// string exactly when its handler reads a query parameter, and MUST NOT invent
// filtering for a handler that reads none.
// ---------------------------------------------------------------------------

const queryRead = (file, start, end) => between(read(...file), start, end);
// tailOf slices from a marker to end-of-file, for the final function in a file.
const tailOf = (file, start) => {
	const source = read(...file);
	const index = source.indexOf(start);
	assert.notEqual(index, -1, `Expected ${start}`);
	return source.slice(index);
};

const backendQueryContracts = [
	{
		name: 'ListNotifications',
		readsQuery: true,
		// limit, facility_id, status, channel, and template_key are read
		// inline; created_from and created_to go through parseOptionalTime.
		params: ['limit', 'facility_id', 'status', 'channel', 'template_key'],
		helperParams: ['created_from', 'created_to'],
		source: queryRead(['apps', 'api', 'internal', 'handler', 'notifications.go'], 'func (h *NotificationsHandler) ListNotifications', 'func (h *NotificationsHandler) GetNotificationSummary')
	},
	{
		name: 'GetNotificationSummary',
		readsQuery: true,
		params: ['facility_id'],
		source: queryRead(['apps', 'api', 'internal', 'handler', 'notifications.go'], 'func (h *NotificationsHandler) GetNotificationSummary', 'func isAllowedStatus')
	},
	{
		name: 'ListPublicServiceUnits',
		readsQuery: true,
		params: ['facility_id'],
		// ListPublicServiceUnits is the final function in catalog.go, so the
		// source slice runs to end-of-file.
		source: tailOf(['apps', 'api', 'internal', 'handler', 'catalog.go'], 'func (h *CatalogHandler) ListPublicServiceUnits')
	},
	{
		name: 'PatientStatusLookup',
		readsQuery: true,
		params: ['code'],
		source: queryRead(
			['apps', 'api', 'internal', 'handler', 'patient.go'],
			'func (h *PatientHandler) PatientStatusLookup',
			'func extractIP'
		)
	},
	// Facility filtering for these collections is enforced server-side from the
	// actor's authorized read set, so forwarding a query string would be
	// inventing a filter the API does not implement.
	{ name: 'ListFacilities', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'admin.go') },
	{ name: 'ListQueueTickets', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'admin.go') },
	{ name: 'ListAppointments', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'admin.go') },
	{ name: 'ListSchedules', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'admin.go') },
	{ name: 'ListServiceUnits', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'admin.go') },
	{ name: 'GetNotification', readsQuery: false, source: read('apps', 'api', 'internal', 'handler', 'notifications.go') }
];

for (const contract of backendQueryContracts) {
	if (!contract.readsQuery) continue;
	for (const param of contract.params) {
		assert.ok(
			contract.source.includes(`Query().Get("${param}")`),
			`${contract.name} must read the ${param} query parameter in the Go source`
		);
	}
	for (const param of contract.helperParams ?? []) {
		assert.ok(
			contract.source.includes(`parseOptionalTime(r, "${param}")`),
			`${contract.name} must read the ${param} query parameter via parseOptionalTime in the Go source`
		);
	}
}

// A proxy forwards the query string when it reads `.search` off a URL built
// from event.request.url. Two spellings are accepted: the inline
// `new URL(event.request.url).search` form and the two-step
// `const url = new URL(event.request.url); url.search` form.
const forwardsQuery = (route) => {
	const source = fs.readFileSync(path.join(apiRoot, route), 'utf8');
	return (
		source.includes('new URL(event.request.url).search') ||
		(new RegExp('new URL\\(event\\.request\\.url\\)').test(source) && /\.search\b/.test(source))
	);
};

for (const route of [
	'admin/notifications/+server.ts',
	'admin/notifications/summary/+server.ts',
	'admin/organizations/+server.ts',
	'admin/practitioners/+server.ts',
	'admin/queues/+server.ts',
	'patient/status/+server.ts',
	'public/facilities/+server.ts',
	'public/facilities/[id]/+server.ts',
	'public/schedules/+server.ts',
	'public/service-units/+server.ts'
]) {
	assert.ok(forwardsQuery(route), `${route} must forward event.url.search to the API`);
}

for (const route of [
	'admin/facilities/+server.ts',
	'admin/appointments/+server.ts',
	'admin/schedules/+server.ts',
	'admin/service-units/+server.ts'
]) {
	assert.ok(
		!forwardsQuery(route),
		`${route} must not forward a query string; its handler reads no query parameters`
	);
}

console.log('✅ Proxy manifest, path, method, and GET query-forwarding contracts passed.');
