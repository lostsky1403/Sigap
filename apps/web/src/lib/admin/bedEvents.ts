import type { AdminFacility } from '$lib/api/types/api';

/**
 * Live bed updates for the admin facilities page (P-09).
 *
 * Before this module, the bed numbers on /admin/facilities were a snapshot
 * taken at load: the SSE endpoint existed and the web proxy forwarded it,
 * but nothing in the client ever opened an EventSource, so an operator who
 * changed a bed count in one tab — or a colleague on another machine —
 * never saw the change without pressing Perbarui. The README claimed an
 * "SSE Client" anyway.
 *
 * This module is the subscriber. It opens one EventSource on the same-origin
 * proxy (`/api/v1/events/beds`) and listens for `bed_updated` events only.
 * The stream also carries `queue_updated` events, but a queue generation
 * does not change any bed count, so those are ignored rather than treated
 * as a reason to re-read.
 *
 * Two deliberate limits:
 *
 * 1. No polling fallback. If the stream is down, the page says so ("Tidak
 *    live") and the operator refreshes manually. Silently swapping in a
 *    poller would make the "Live" badge a lie about the mechanism.
 * 2. Events apply their payload directly to the row. The payload carries
 *    the counts AND the beds_updated_at the server stored, so the screen
 *    shows exactly what the database holds — no re-read, no client clock.
 */

/** The JSON body of a `bed_updated` SSE event (see events.Hub). */
export interface BedUpdatedEvent {
	facility_id: string;
	available_beds: number;
	total_beds: number;
	beds_updated_at: string;
}

/** What the header badge may truthfully say about the stream. */
export type BedStreamStatus = 'connecting' | 'live' | 'offline';

export interface BedEventStream {
	/** Closes the EventSource. Call on component destroy. */
	stop: () => void;
}

export interface BedEventStreamOptions {
	/** Called with each well-formed `bed_updated` event. */
	onBedUpdated: (event: BedUpdatedEvent) => void;
	/** Called whenever the connection state changes. */
	onStatusChange?: (status: BedStreamStatus) => void;
	/**
	 * Creates the EventSource. Injected for tests — the default is the
	 * browser's EventSource, which reconnects on its own after a drop.
	 */
	eventSourceFactory?: (url: string) => EventSource;
}

/** The same-origin SSE proxy. The client never guesses an API host. */
export const BED_EVENTS_URL = '/api/v1/events/beds';

/**
 * Parses one `bed_updated` data frame. Returns null for anything that is
 * not a well-formed bed update — malformed JSON, a wrong shape, a negative
 * count, or available beds above the total (the server refuses that on
 * write, so a frame claiming it is not a frame to trust). Callers ignore
 * null; a bad frame must never crash the page or blank the table.
 */
export function parseBedUpdated(raw: string): BedUpdatedEvent | null {
	let parsed: unknown;
	try {
		parsed = JSON.parse(raw);
	} catch {
		return null;
	}
	if (typeof parsed !== 'object' || parsed === null) return null;
	const candidate = parsed as Record<string, unknown>;
	const facilityId = candidate.facility_id;
	const available = candidate.available_beds;
	const total = candidate.total_beds;
	const updatedAt = candidate.beds_updated_at;
	if (typeof facilityId !== 'string' || facilityId.trim() === '') return null;
	if (
		typeof available !== 'number' ||
		!Number.isInteger(available) ||
		available < 0 ||
		typeof total !== 'number' ||
		!Number.isInteger(total) ||
		total < 0 ||
		available > total
	) {
		return null;
	}
	if (typeof updatedAt !== 'string' || Number.isNaN(Date.parse(updatedAt))) return null;
	return {
		facility_id: facilityId,
		available_beds: available,
		total_beds: total,
		beds_updated_at: updatedAt
	};
}

/**
 * Returns the facility list with one row updated from a `bed_updated`
 * event. Pure and allocation-light: when no row matches (for example an
 * event for a facility outside this operator's scope) the input array is
 * returned unchanged, so the page does not re-render for nothing.
 */
export function applyBedUpdated(
	facilities: AdminFacility[],
	event: BedUpdatedEvent
): AdminFacility[] {
	const index = facilities.findIndex((facility) => facility.id === event.facility_id);
	if (index === -1) return facilities;
	const next = [...facilities];
	next[index] = {
		...next[index],
		available_beds: event.available_beds,
		total_beds: event.total_beds,
		beds_updated_at: event.beds_updated_at
	};
	return next;
}

/**
 * Opens the bed-update stream. The caller owns the lifecycle: `stop()`
 * must be called on destroy, because an EventSource left open after
 * navigation keeps its connection — and its callbacks — alive.
 *
 * Reconnects are the platform's job: a browser EventSource re-opens the
 * connection on its own after a drop, and `onopen` reports the recovery
 * through onStatusChange. This module never recreates the source itself,
 * so a flapping network cannot stack up duplicate connections.
 */
export function createBedEventStream(options: BedEventStreamOptions): BedEventStream {
	const { onBedUpdated, onStatusChange, eventSourceFactory } = options;
	const create = eventSourceFactory ?? ((url: string) => new EventSource(url));

	let status: BedStreamStatus = 'connecting';
	function setStatus(next: BedStreamStatus) {
		if (next === status) return;
		status = next;
		onStatusChange?.(next);
	}

	const source = create(BED_EVENTS_URL);

	function handleMessage(message: MessageEvent) {
		if (typeof message.data !== 'string') return;
		const event = parseBedUpdated(message.data);
		if (event !== null) onBedUpdated(event);
	}

	source.addEventListener('bed_updated', handleMessage as EventListener);
	source.addEventListener('open', () => setStatus('live'));
	source.addEventListener('error', () => setStatus('offline'));

	return {
		stop() {
			source.removeEventListener('bed_updated', handleMessage as EventListener);
			source.close();
		}
	};
}
