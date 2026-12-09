import { kindForStatus, type ApiError } from './errors';
import type { ApiEnvelope, ApiErrorEnvelope, NullableList } from './types/api';

/**
 * The one place the browser talks to the SIGAP API.
 *
 * Every request goes through the existing same-origin SvelteKit proxies under
 * /api/v1. That is not a convenience, it is the authorization model: the proxies
 * attach the session cookie server-side, so no bearer token is ever handled in
 * browser code, and the client cannot be talked into sending credentials
 * somewhere else. This module therefore has no auth header parameter, and adding
 * one would be a security regression.
 */

/** A successful response, or a normalized failure. Never throws. */
export type ApiResult<T> = { ok: true; data: T } | { ok: false; error: ApiError };

export interface ApiFetchOptions {
	method?: 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE';
	/** Request body. Serialized as JSON unless it is already a FormData. */
	body?: unknown;
	/** Aborts the request; the resulting error is `aborted`, not a failure. */
	signal?: AbortSignal;
	/**
	 * Bounds the wait in milliseconds. Defaults to API_FETCH_TIMEOUT_MS.
	 * A request that exceeds it fails as `timeout`, never as an endless
	 * spinner — DEFECT 2 (8 Dec 2026) showed the audit page stuck on
	 * "Memuat data" for 90+ s because no layer in the chain had a
	 * timeout at all.
	 */
	timeoutMs?: number;
	/** Query parameters. Omitted keys are not sent, so no empty `?flag=`. */
	query?: Record<string, string | number | boolean | undefined | null>;
	/** Extra request headers. Content-Type is set automatically for a body. */
	headers?: Record<string, string>;
}

/**
 * Default client-side budget for one API call: 20 s.
 *
 * Deliberately longer than the proxy's 15 s budget, so a slow upstream
 * is cut by the proxy first and answers 504 — with the server-side
 * reason — instead of the browser aborting first. This 20 s is only
 * the backstop for the proxy itself stalling (SvelteKit server stuck,
 * network to the proxy dead), which the proxy's timer cannot see.
 */
export const API_FETCH_TIMEOUT_MS = 20_000;

/**
 * Combines a caller-provided abort signal with a timeout into one
 * signal for fetch, and reports which one fired.
 *
 * A manual AbortController rather than AbortSignal.any: `any` is
 * Baseline 2024 and missing from older browsers, while this works
 * everywhere fetch does. The timeout also bounds a stalled body
 * read, because aborting the signal rejects the body stream.
 */
function combineSignalWithTimeout(
	signal: AbortSignal | undefined,
	timeoutMs: number
): { signal: AbortSignal; timedOut: () => boolean; cleanup: () => void } {
	const controller = new AbortController();
	let timedOut = false;
	const onCallerAbort = () => controller.abort();
	if (signal) {
		if (signal.aborted) controller.abort();
		else signal.addEventListener('abort', onCallerAbort, { once: true });
	}
	const timer = setTimeout(() => {
		timedOut = true;
		controller.abort();
	}, timeoutMs);
	return {
		signal: controller.signal,
		timedOut: () => timedOut,
		cleanup: () => {
			clearTimeout(timer);
			signal?.removeEventListener('abort', onCallerAbort);
		}
	};
}

/**
 * True for a body that fetch must not serialize itself.
 */
function isRawBody(body: unknown): body is BodyInit {
	return (
		typeof FormData !== 'undefined' && body instanceof FormData ||
		typeof Blob !== 'undefined' && body instanceof Blob ||
		typeof body === 'string'
	);
}

/**
 * Builds the request URL from a path and a query bag.
 *
 * Query values are URL-encoded, and undefined/null entries are dropped entirely
 * rather than serialized as "undefined" — an empty `?status=` is a different
 * request to the backend than an absent one.
 */
export function buildUrl(
	path: string,
	query?: ApiFetchOptions['query']
): string {
	const url = new URL(path, window.location.origin);
	if (query) {
		for (const [key, value] of Object.entries(query)) {
			if (value === undefined || value === null) continue;
			url.searchParams.set(key, String(value));
		}
	}
	// Return the path + query rather than the absolute URL: the request stays
	// same-origin, and the proxy is what attaches credentials.
	return `${url.pathname}${url.search}`;
}

/**
 * Parses a response body without ever throwing.
 *
 * Two backend realities drive this:
 *
 * 1. `json.NewEncoder(...).Encode` appends a trailing newline. `JSON.parse`
 *    tolerates surrounding whitespace, but a body that arrives as a raw string
 *    with a newline must still be handled, so the whole read is defensive.
 * 2. Some paths answer with a bare status and NO body at all — a 405 for an
 *    unlisted method, a 204 preflight. `response.json()` on an empty body
 *    throws, so emptiness is checked before parsing.
 */
async function readBody(response: Response): Promise<{ body: unknown; malformed: boolean }> {
	const contentType = response.headers.get('content-type') ?? '';
	if (!contentType.includes('application/json')) return { body: undefined, malformed: false };

	const text = await response.text();
	// Trailing newline included: the encoder appends one to every response.
	if (text.trim() === '') return { body: undefined, malformed: false };
	try {
		return { body: JSON.parse(text), malformed: false };
	} catch {
		// A malformed body is a server bug. Flagged rather than thrown, so the
		// caller reports a failure instead of rendering undefined fields.
		return { body: undefined, malformed: true };
	}
}

/** Pulls the human-facing message out of the flat {success, error} envelope. */
function messageFrom(body: unknown): string | undefined {
	if (body && typeof body === 'object' && 'error' in body) {
		const error = (body as ApiErrorEnvelope).error;
		if (typeof error === 'string' && error.trim() !== '') return error;
	}
	return undefined;
}

function errorResult(status: number, body: unknown): ApiError {
	return {
		kind: kindForStatus(status),
		status,
		message: messageFrom(body) ?? '',
		body
	};
}

/**
 * The shared transport core behind `apiFetch` and `apiFetchEnvelope`.
 *
 * One fetch, one body read, one set of abort/timeout/network/!ok rules —
 * the two wrappers below differ ONLY in how they shape a 2xx body (see
 * the unwrap rules on each). Splitting the fetch itself into two copies
 * would let the two drift apart on exactly the paths that are hardest
 * to notice: an abort reported as a failure, a 405 with no body, a
 * malformed 200, a timeout reported as an abort.
 *
 * A non-2xx response is already a failure here, with the backend message
 * kept (`errorResult`); a malformed 2xx body is a failure too, and a 204
 * (no payload) is a success with `undefined` data. Only a well-formed
 * 2xx body with a payload reaches `shape`, which is the one place the
 * wrappers differ. The D2 timeout (20 s default) bounds the fetch AND
 * the body read, and a late answer is a `timeout`, not a success.
 *
 * `shape` runs INSIDE this function, in the same microtask as the body
 * read — deliberately. The wrappers return this promise directly rather
 * than awaiting it in their own async function, so `apiFetch` keeps the
 * exact microtask timing it always had: an extra `await` hop here flips
 * a latent race in the booking page, where the service-unit select
 * renders before its options arrive and a test changes the value in the
 * window between the two (Dec 2026: extracting the core with an
 * `await requestJson(...)` broke 16 citizen-flows tests with no
 * behavioural change at all, only one added tick).
 */
async function requestJson<T>(
	path: string,
	options: ApiFetchOptions,
	shape: (parsed: unknown, response: Response) => ApiResult<T>
): Promise<ApiResult<T>> {
	const { method = 'GET', body, signal, timeoutMs = API_FETCH_TIMEOUT_MS, query, headers = {} } = options;
	const url = buildUrl(path, query);

	const requestHeaders: Record<string, string> = { Accept: 'application/json', ...headers };
	let payload: BodyInit | undefined;
	if (body !== undefined) {
		if (isRawBody(body)) {
			payload = body;
		} else {
			payload = JSON.stringify(body);
			// Only claim JSON when we are actually sending JSON. Setting it for a
			// FormData body would break the multipart boundary.
			if (!requestHeaders['Content-Type'] && !requestHeaders['content-type']) {
				requestHeaders['Content-Type'] = 'application/json';
			}
		}
	}

	const timeout = combineSignalWithTimeout(signal, timeoutMs);
	let response: Response;
	let parsed: unknown;
	let malformed: boolean;
	try {
		response = await fetch(url, {
			method,
			headers: requestHeaders,
			body: payload,
			// Same-origin: the session cookie rides along and nothing else does.
			credentials: 'same-origin',
			signal: timeout.signal
		});
		// Inside the same try: the timeout also bounds a body that
		// stalls after the headers arrived.
		({ body: parsed, malformed } = await readBody(response));
		// A fetch that ignores the abort signal can still resolve
		// after the budget ran out. The deadline is the deadline:
		// a late answer is a timeout, not a success.
		if (timeout.timedOut()) {
			return { ok: false, error: { kind: 'timeout', status: 0, message: '' } };
		}
	} catch (cause) {
		// The timeout fired: the request is a `timeout`, not an
		// `aborted` — the caller did not cancel anything, the budget
		// ran out, and the page must show that honestly.
		if (timeout.timedOut()) {
			return { ok: false, error: { kind: 'timeout', status: 0, message: '' } };
		}
		// An abort is a deliberate cancellation, not a failure to report. It gets
		// its own kind so a route can ignore it instead of showing a scary error.
		if (cause instanceof DOMException && cause.name === 'AbortError') {
			return { ok: false, error: { kind: 'aborted', status: 0, message: '' } };
		}
		if (signal?.aborted) {
			return { ok: false, error: { kind: 'aborted', status: 0, message: '' } };
		}
		return {
			ok: false,
			error: { kind: 'network', status: 0, message: '', body: cause }
		};
	} finally {
		timeout.cleanup();
	}

	if (!response.ok) {
		return { ok: false, error: errorResult(response.status, parsed) };
	}

	// A 200 whose JSON body would not parse is a failure, not a success with no
	// data. Reporting it as success would render a page of undefined fields and
	// look like an application bug rather than a broken response.
	if (malformed) {
		return {
			ok: false,
			error: { kind: 'unknown', status: response.status, message: '' }
		};
	}

	// 204 and friends: a success with no payload to shape.
	if (parsed === undefined) {
		return { ok: true, data: undefined as T };
	}

	return shape(parsed, response);
}

/**
 * Performs one API call and normalizes the outcome.
 *
 * Returns a result rather than throwing. A route that renders a list has to
 * handle failure on every path, and a result type makes that path impossible to
 * leave out — while also keeping an abort from surfacing as an unhandled
 * rejection when the user navigates mid-request.
 *
 * Unwrap rule: a 2xx body carrying a `success` key is an envelope, and only
 * `envelope.data` is returned. A body without that key — a proxy or a health
 * endpoint that answers bare — is handed back untouched, and a 204 (no
 * payload at all) returns `undefined`. That unwrap is the whole contract:
 * any caller that ALSO needs a sibling key of the envelope (`total`,
 * `limit`, `offset`) must use `apiFetchEnvelope` instead, because after
 * this unwrap those keys no longer exist anywhere the caller can reach.
 */
export function apiFetch<T>(
	path: string,
	options: ApiFetchOptions = {}
): Promise<ApiResult<T>> {
	// Unwrap {success, data}. When the body is already the payload — a proxy or
	// a health endpoint that answers bare — hand it back untouched rather than
	// returning undefined, which is the failure this shape is meant to avoid.
	return requestJson<T>(path, options, (parsed, response) => {
		if (typeof parsed === 'object' && parsed !== null && 'success' in parsed) {
			const envelope = parsed as ApiEnvelope<T> | ApiErrorEnvelope;
			if (envelope.success === false) {
				return {
					ok: false,
					error: { kind: 'unknown', status: response.status, message: envelope.error, body: parsed }
				};
			}
			return { ok: true, data: envelope.data };
		}
		return { ok: true, data: parsed as T };
	});
}

/**
 * Performs one API call and returns the WHOLE 2xx body, envelope and all.
 *
 * The same transport core and failure rules as `apiFetch` — abort, timeout,
 * network, malformed, and non-2xx behave identically — but the success
 * shaping is the opposite:
 *
 *   - A 2xx body `{success: true, data, total, ...}` is returned ENTIRE as
 *     `T`. Nothing is unwrapped, so sibling keys (`total`, `limit`,
 *     `offset`) survive. This is the wrapper for endpoints whose caller
 *     needs more than the payload — the audit list is the one that does.
 *   - A 2xx body `{success: false, error}` is a failure, with the backend
 *     message, exactly as `apiFetch` reports it.
 *   - A 2xx body WITHOUT a `success` key is returned untouched, same as
 *     `apiFetch`: a bare payload is already the whole answer.
 *   - A 204 (no payload) returns `undefined`, same as `apiFetch`.
 *
 * Why this exists instead of teaching every caller to re-fetch: the plain
 * `apiFetch` unwrap drops `total`, and the audit page reads
 * `result.data.total` — so the unwrapped array gave it `undefined` and
 * `rows.length` threw a TypeError mid-flush, leaving `/admin/audit` on its
 * loading spinner forever (Dec 2026). Keeping the envelope whole here is
 * the fix; the page itself needed no change.
 */
export function apiFetchEnvelope<T>(
	path: string,
	options: ApiFetchOptions = {}
): Promise<ApiResult<T>> {
	return requestJson<T>(path, options, (parsed, response) => {
		if (typeof parsed === 'object' && parsed !== null && 'success' in parsed) {
			const envelope = parsed as ApiEnvelope<unknown> | ApiErrorEnvelope;
			if (envelope.success === false) {
				return {
					ok: false,
					error: { kind: 'unknown', status: response.status, message: envelope.error, body: parsed }
				};
			}
			// success === true: the whole envelope IS the typed response.
			return { ok: true, data: parsed as T };
		}
		return { ok: true, data: parsed as T };
	});
}

/**
 * Fetches a list endpoint and normalizes the Go `data: null` empty result.
 *
 * The backend encodes a nil slice as `null` (see NullableList in types/api.ts),
 * so a perfectly healthy "you have no rows" response arrives as `null`. Passing
 * that straight to a route would put `rows.map(...)` one keystroke away from a
 * null dereference, and the resulting crash would read as an application bug
 * rather than a backend contract quirk.
 *
 * Normalizing here — at the boundary, once — means every list call site gets a
 * real array. The alternative of teaching each route to null-check is exactly
 * the kind of duplication that rots, so it is deliberately not done that way.
 *
 * This is a presentation concern only. It does not invent rows, and it does not
 * mask a failure: a non-2xx or malformed response still comes back as
 * `ok: false` with its error intact.
 */
export async function apiFetchList<T>(
	path: string,
	options: ApiFetchOptions = {}
): Promise<ApiResult<T[]>> {
	const result = await apiFetch<NullableList<T>>(path, options);
	if (!result.ok) return result;
	return { ok: true, data: result.data ?? [] };
}
