import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { authHeaders, proxyHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

// Proxy GET /api/v1/patient/appointments to the Go API.
//
// This is the ACCOUNT-scoped counterpart to the code-keyed /patient/status
// proxy. Both the session bearer token (authHeaders) and the local E2E actor
// selector (proxyHeaders — a no-op outside SIGAP_ENV=local) are forwarded, so
// the Go API can resolve the citizen's internal patient identity either from a
// real session or from the synthetic seeded citizen. Without one, the upstream
// answers 401 and the page renders its sign-in state rather than a list.
//
// The claim POST (P-14) does NOT live here: the client POSTs
// /api/v1/patient/appointments/claim, and SvelteKit routing is filesystem
// routing, so that path is served by appointments/claim/+server.ts. An
// export here would serve POST /api/v1/patient/appointments instead — a
// path the client never calls — and the claim would 404 in the browser.
async function proxy(
	request: Request,
	path: string,
	event: RequestEvent
): Promise<Response> {
	return proxyUpstream(path, {
		method: request.method,
		headers: {
			'Content-Type': request.headers.get('content-type') || 'application/json',
			...proxyHeaders(),
			...authHeaders(event)
		},
		body: request.method !== 'GET' && request.method !== 'HEAD' ? await request.text() : undefined
	});
}

export const GET: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/patient/appointments', event);
};
