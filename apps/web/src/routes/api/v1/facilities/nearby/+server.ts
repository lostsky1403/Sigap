import type { RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

// Proxy GET /api/v1/facilities/nearby to the Go API. The upstream handler
// reads the facilities table (never a hardcoded list) and returns only rows
// an operator onboarded as real facilities, sorted by haversine distance
// with operator-maintained bed counts (each row carries beds_updated_at).
// The query string carries the contract: lat/lon are required (missing or
// invalid → 400 fail-closed), exclude drops one facility id, and
// include_demo=true reveals demo rows (labelled is_demo in the response).
// Forwarding the query string verbatim keeps the proxy aligned with the API
// so a filter is never silently dropped. Upstream status/body pass through
// unchanged, including the 400/503 fail-closed envelopes — the proxy must
// not invent data or leak internal network detail.
export const GET: RequestHandler = async (event) => {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const query = new URL(event.request.url).search;
	const upstream = await fetch(`${resolved.base}/api/v1/facilities/nearby${query}`, {
		method: 'GET',
		headers: {
			'Content-Type': 'application/json',
			...authHeaders(event)
		}
	});
	const text = await upstream.text();
	return new Response(text, {
		status: upstream.status,
		headers: {
			'Content-Type': upstream.headers.get('content-type') || 'application/json'
		}
	});
};
