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
 * The organization overview read. `GetOrganizationOverview` re-resolves the
 * caller's organization scope and facility read-set on every request and
 * answers 404 for a forged or out-of-scope org id, so the 404 (not the client)
 * is what keeps siblings from seeing each other's organizations.
 */
export const GET: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/organizations/${encodeURIComponent(event.params.id ?? '')}`,
		event
	);
};

/**
 * Organization update (P-11). The body carries only the fields to change
 * (`{name?, region?, is_active?}`); the server answers 404 for an
 * out-of-scope org and 409 on a duplicate name.
 */
export const PATCH: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/organizations/${encodeURIComponent(event.params.id ?? '')}`,
		event
	);
};