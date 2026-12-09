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
 * P-12: one admin practitioner read and update. `GetPractitioner`
 * answers 404 for a missing practitioner and a caller without
 * `practitioner.read` at that facility alike, so the 404 (not the
 * client) is what keeps practitioner existence from leaking.
 */
export const GET: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/practitioners/${encodeURIComponent(event.params.id ?? '')}`,
		event
	);
};

export const PATCH: RequestHandler = async (event) => {
	return proxy(
		event.request,
		`/api/v1/admin/practitioners/${encodeURIComponent(event.params.id ?? '')}`,
		event
	);
};
