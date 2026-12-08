import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

// Proxy POST /api/v1/appointments/check-in to the Go API.
//
// Same pattern as the cancel proxy: forward the body unchanged
// through proxyUpstream (which resolves the base without guessing a
// host, and bounds the wait at 15 s), and preserve the upstream
// status/content-type so the client's error model
// can distinguish 404 (unknown code), 409 (past check-in window) and 429.
async function proxy(
	request: Request,
	path: string,
	event: RequestEvent
): Promise<Response> {
	return proxyUpstream(path, {
		method: request.method,
		headers: {
			'Content-Type': request.headers.get('content-type') || 'application/json',
			...authHeaders(event)
		},
		body: request.method !== 'GET' && request.method !== 'HEAD' ? await request.text() : undefined
	});
}

export const POST: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/appointments/check-in', event);
};
