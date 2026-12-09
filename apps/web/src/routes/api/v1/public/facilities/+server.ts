import type { RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

// The catalog query string carries the citizen's position (?lat=&lon=)
// when they shared it. Forwarding it keeps the proxy contract aligned
// with the API: dropping it would silently turn a nearest-first catalog
// into an alphabetical one, and the distance the rows show would vanish
// with no error to look for.
export const GET: RequestHandler = async (event) => {
	const query = new URL(event.request.url).search;
	return proxyUpstream(`/api/v1/public/facilities${query}`, {
		method: 'GET',
		headers: {
			'Content-Type': event.request.headers.get('content-type') || 'application/json',
			...authHeaders(event)
		}
	});
};
