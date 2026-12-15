import type { RequestHandler } from '@sveltejs/kit';
import { proxyUpstream } from '$lib/server/proxy';

// Fase 2 seal publication (docs/operations/node-seal.md): signed
// audit-checkpoint history, public by design — chain hashes and
// signatures only, no auth, no patient or audit content. See
// `routes/.well-known/sigap-keys/+server.ts` for why these three
// paths are proxied by the web tier instead of routing the Go API
// on the shared edge network.
//
// GET only (no other method handler is exported, so writes get a
// SvelteKit 405), and no credentials are forwarded: the answer is
// identical for anonymous and signed-in callers. Only `?limit=` is
// forwarded — the one parameter in the published contract
// (default 30, max 365, validated by the Go handler, whose 400 for
// a bad limit passes through unchanged). Every other query
// parameter is dropped here rather than smuggled upstream.
export const GET: RequestHandler = async (event) => {
	const limit = new URL(event.request.url).searchParams.get('limit');
	const query = limit === null ? '' : `?limit=${encodeURIComponent(limit)}`;
	return proxyUpstream(`/api/v1/public/audit-checkpoints${query}`, {
		method: 'GET',
		passthroughCacheControl: true
	});
};
