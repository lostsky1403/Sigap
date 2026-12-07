import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { authHeaders, proxyHeaders } from '$lib/server/auth';
import { resolveApiBase } from '$lib/server/upstream';

// Proxy POST /api/v1/patient/appointments/consent/withdraw to the Go API.
//
// P-18: the withdrawal is a POST with a JSON body ({checkin_code,
// patient_phone}), so the body is forwarded unchanged. The session bearer
// token (authHeaders) and the local E2E actor selector (proxyHeaders — a
// no-op outside SIGAP_ENV=local) are forwarded the same way as the claim
// proxy, so the Go API resolves the citizen identity from a real session
// or from the synthetic seeded citizen. The upstream status is preserved
// so the client's error model can distinguish 401 (not signed in), 403
// (phone mismatch), 404 (unknown code, or appointment with no consent
// row — booked before P-18) and 409 (already withdrawn is NOT an error:
// the handler is idempotent and answers 200).
//
// This handler lives in its OWN route file because SvelteKit routing is
// filesystem routing: the client POSTs
// /api/v1/patient/appointments/consent/withdraw, and only a +server.ts
// under appointments/consent/withdraw/ serves that path.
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

export const POST: RequestHandler = async (event) => {
	return proxy(event.request, '/api/v1/patient/appointments/consent/withdraw', event);
};
