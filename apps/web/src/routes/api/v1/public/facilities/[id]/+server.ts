import type { RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

// GetPublicFacility reads the id from the route parameter, not from a
// query string: /api/v1/public/facilities/{id} is the address of one
// facility, and an id in the query would be a second address for the same
// thing. The query string is still forwarded, because it carries the
// citizen's position (?lat=&lon=) for the distance on the detail page.
export const GET: RequestHandler = async (event) => {
	const query = new URL(event.request.url).search;
	return proxyUpstream(
		`/api/v1/public/facilities/${encodeURIComponent(event.params.id ?? '')}${query}`,
		{
			method: 'GET',
			headers: {
				'Content-Type': 'application/json',
				...authHeaders(event)
			}
		}
	);
};
