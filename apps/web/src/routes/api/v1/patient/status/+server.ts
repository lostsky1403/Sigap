import type { RequestEvent, RequestHandler } from '@sveltejs/kit';
import { authHeaders } from '$lib/server/auth';
import { proxyUpstream } from '$lib/server/proxy';

async function proxy(
	request: Request,
	path: string,
	event: RequestEvent
): Promise<Response> {
	return proxyUpstream(path, {
		method: request.method,
		headers: {
			'Content-Type': 'application/json',
			...authHeaders(event)
		},
	});
}

export const GET: RequestHandler = async (event) => {
	const url = new URL(event.request.url);
	const query = url.search;
	return proxy(event.request, `/api/v1/patient/status${query}`, event);
};
