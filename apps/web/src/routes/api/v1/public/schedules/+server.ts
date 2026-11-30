import type { RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

// ListPublicSchedules accepts facility_id, service_unit_id, and date to
// narrow the slot list. Forwarding the query string keeps the proxy contract
// aligned with the API so a future filter is not silently dropped. The date
// is a WIB service day ("YYYY-MM-DD"); dropping it would silently render a
// different day's slots as if they were the requested day's — a wrong-result
// regression with no error to look for.
export const GET: RequestHandler = async (event) => {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const query = new URL(event.request.url).search;
	const upstream = await fetch(`${resolved.base}/api/v1/public/schedules${query}`, {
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
