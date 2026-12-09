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
 * The global role replace (`PATCH /api/v1/admin/users/{id}/roles`).
 * The body is the whole new role set; the server replaces only the
 * target's GLOBAL assignments and refuses the guarded revocations (409)
 * itself, so this proxy forwards the request and the upstream status
 * untouched.
 */
export const PATCH: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}/roles`,
		event
	);
};
