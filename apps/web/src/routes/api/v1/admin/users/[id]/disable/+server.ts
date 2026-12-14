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
 * Disable a user account (`PATCH /api/v1/admin/users/{id}/disable`).
 * The server owns the guards (own account, last active super_admin)
 * and answers 409 itself, so this proxy forwards the request and the
 * upstream status untouched.
 */
export const PATCH: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/users/${encodeURIComponent(event.params.id ?? '')}/disable`,
		event
	);
};
