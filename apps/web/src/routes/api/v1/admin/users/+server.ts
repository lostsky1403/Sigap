import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { proxyHeaders, authHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

async function proxy(
	request: Request,
	path: string,
	event: RequestEvent,
	method?: string
): Promise<Response> {
	return proxyUpstream(path, {
		method: method ?? request.method,
		headers: {
			'Content-Type': request.headers.get('content-type') || 'application/json',
			...proxyHeaders(),
			...authHeaders(event)
		},
		body: request.method !== 'GET' && request.method !== 'HEAD' ? await request.text() : undefined
	});
}

/**
 * The admin user directory read. The scope is resolved server-side by
 * `ListUsers`, so this proxy forwards the request and every bit of the
 * authorization decision stays upstream. The query string is forwarded,
 * symmetric with the organizations proxy, so the `?limit=` / `?offset=`
 * pagination parameters are never silently dropped.
 */
export const GET: RequestHandler = async (event) => {
	const query = new URL(event.request.url).search;
	return proxy(event.request, `/api/v1/admin/users${query}`, event);
};
