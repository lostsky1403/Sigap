import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { authHeaders, proxyHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

// Proxy GET /api/v1/patient/appointments to the Go API.
//
// This is the ACCOUNT-scoped counterpart to the code-keyed /patient/status
// proxy. Both the session bearer token (authHeaders) and the local E2E actor
// selector (proxyHeaders — a no-op outside SIGAP_ENV=local) are forwarded, so
// the Go API can resolve the citizen's internal patient identity either from a
// real session or from the synthetic seeded citizen. Without one, the upstream
// answers 401 and the page renders its sign-in state rather than a list.
async function proxy(request: Request, path: string, event: RequestEvent): Promise<Response> {
	const resolved = resolveApiBase();
	if ('unavailable' in resolved) return resolved.unavailable;

	const upstream = await fetch(`${resolved.base}${path}`, {
		method: request.method,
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

export const GET: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/patient/appointments', event);
};

// Proxy POST /api/v1/patient/appointments/claim to the Go API.
//
// P-14: the claim is a POST with a JSON body ({checkin_code,
// patient_phone}), so the body is forwarded unchanged — the GET proxy
// above never carries one. The session bearer <redacted> (authHeaders) and the
// local E2E actor selector (proxyHeaders) are forwarded the same way, so
// the Go API resolves the citizen identity from a real session or from
// the synthetic seeded citizen. The upstream status is preserved so the
// client's error model can distinguish 401 (not signed in), 403 (phone
// mismatch), 404 (unknown code) and 409 (already owned).
export const POST: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/patient/appointments/claim', event);
};