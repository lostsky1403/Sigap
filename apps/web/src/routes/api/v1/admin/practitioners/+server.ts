import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { proxyHeaders, authHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

async function proxy(
	request: Request,
	path: string,
	event: RequestEvent,
	method?: string
): Promise<Response> {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const upstream = await fetch(`${resolved.base}${path}`, {
		method: method ?? request.method,
		headers: {
			'Content-Type': request.headers.get('content-type') || 'application/json',
			...proxyHeaders(),
			...authHeaders(event)
		},
		body: request.method !== 'GET' && request.method !== 'HEAD' ? await request.text() : undefined
	});
	const text = await upstream.text();
	return new Response(text, {
		status: upstream.status,
		headers: {
			'Content-Type': upstream.headers.get('content-type') || 'application/json'
		}
	});
}

/**
 * P-12: the admin practitioner catalog read and create. The scope is
 * resolved server-side by `ListPractitioners` / `CreatePractitioner`,
 * so this proxy forwards the request and every bit of the authorization
 * decision stays upstream. The query string is forwarded, symmetric
 * with the users proxy, so the `?facility_id=` filter is never silently
 * dropped.
 */
export const GET: RequestHandler = async (event) => {
	const query = new URL(event.request.url).search;
	return proxy(event.request, `/api/v1/admin/practitioners${query}`, event);
};

export const POST: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/admin/practitioners', event);
};
