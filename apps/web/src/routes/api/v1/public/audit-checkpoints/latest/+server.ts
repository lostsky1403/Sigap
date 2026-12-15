import type { RequestHandler } from '@sveltejs/kit';
import { proxyUpstream } from '$lib/server/proxy';

// Fase 2 seal publication (docs/operations/node-seal.md): the newest
// signed audit checkpoint (or `data: null` before the first), public
// by design — chain hash and signature only, no auth, no patient or
// audit content. See `routes/.well-known/sigap-keys/+server.ts` for
// why these three paths are proxied by the web tier instead of
// routing the Go API on the shared edge network.
//
// GET only (no other method handler is exported, so writes get a
// SvelteKit 405), no credentials forwarded, and no query string
// forwarded: this path takes no parameters in the published
// contract.
export const GET: RequestHandler = async () => {
	return proxyUpstream('/api/v1/public/audit-checkpoints/latest', {
		method: 'GET',
		passthroughCacheControl: true
	});
};
