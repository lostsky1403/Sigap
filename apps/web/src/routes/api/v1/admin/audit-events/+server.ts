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

// P-18: the read side of the append-only audit log. The Go ListAuditEvents
// handler accepts action, actor_type, actor_user_id, facility_id,
// resource_type, request_id, from, to, limit and offset, so the query
// string must be forwarded or every filter is a silent no-op.
export const GET: RequestHandler = async (event) => {
	const query = new URL(event.request.url).search;
	return proxy(event.request, `/api/v1/admin/audit-events${query}`, event);
};
