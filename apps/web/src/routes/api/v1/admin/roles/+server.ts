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
 * The assignable role list. `ListRoles` reads the roles table as it
 * stands; the user editor needs this from the API rather than from a
 * hard-coded client list, and there is no create-role endpoint in v1.
 */
export const GET: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/admin/roles', event);
};
