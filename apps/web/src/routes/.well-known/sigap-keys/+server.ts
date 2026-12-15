import type { RequestHandler } from '@sveltejs/kit';
import { proxyUpstream } from '$lib/server/proxy';

// Fase 2 seal publication (docs/operations/node-seal.md): the node
// public-key discovery document, public by design — no auth, no
// patient or audit content, identical for every caller.
//
// This route (with the two audit-checkpoints proxies) is the tracked
// replacement for the untracked operator overlay that first opened
// these paths in production by putting the Go API itself on the
// shared Traefik edge network behind a path-restricted router. The
// web tier is already the only Sigap service on that network, so
// forwarding the exact GET paths from here keeps the API off the
// edge entirely: no other edge container can reach `sigap-api:8080`
// directly, and a deploy that forgets an overlay file can no longer
// silently close the publication endpoints.
//
// GET only, deliberately: no other method handler is exported, so
// SvelteKit answers writes with 405 and nothing reaches the API.
// No credentials are forwarded — neither the session JWT nor any
// client-supplied Authorization/Cookie header — because the answer
// must not depend on who asks. `passthroughCacheControl` preserves
// the API's `Cache-Control: public, max-age=300` contract with
// third-party verifiers.
export const GET: RequestHandler = async () => {
	return proxyUpstream('/.well-known/sigap-keys', {
		method: 'GET',
		passthroughCacheControl: true
	});
};
