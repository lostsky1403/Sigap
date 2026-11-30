import type { RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

// The catalog query string carries the citizen's position (?lat=&lon=)
// when they shared it. Forwarding it keeps the proxy contract aligned
// with the API: dropping it would silently turn a nearest-first catalog
// into an alphabetical one, and the distance the rows show would vanish
// with no error to look for.
export const GET: RequestHandler = async (event) => {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const query = new URL(event.request.url).search;
	const upstream = await fetch(`${resolved.base}/api/v1/public/facilities${query}`, {
		method: 'GET',
		headers: {
			'Content-Type': event.request.headers.get('content-type') || 'application/json',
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
