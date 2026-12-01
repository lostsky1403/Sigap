import { describe, expect, it, vi } from 'vitest';
import {
	BED_EVENTS_URL,
	applyBedUpdated,
	createBedEventStream,
	parseBedUpdated,
	type BedUpdatedEvent
} from './bedEvents';
import type { AdminFacility } from '$lib/api/types/api';

// ---------------------------------------------------------------------------
// P-09: the admin facilities page must really listen to the bed stream.
// A fake EventSource stands in for the browser one: the module never
// touches the network in these tests, and reconnect behaviour (native to
// EventSource) is not something this module re-implements.
// ---------------------------------------------------------------------------

type Listener = (event: { data?: unknown }) => void;

class FakeEventSource {
	static instances: FakeEventSource[] = [];
	readonly url: string;
	readonly listeners = new Map<string, Set<Listener>>();
	closed = false;

	constructor(url: string) {
		this.url = url;
		FakeEventSource.instances.push(this);
	}

	addEventListener(type: string, listener: Listener) {
		let set = this.listeners.get(type);
		if (!set) {
			set = new Set();
			this.listeners.set(type, set);
		}
		set.add(listener);
	}

	removeEventListener(type: string, listener: Listener) {
		this.listeners.get(type)?.delete(listener);
	}

	close() {
		this.closed = true;
	}

	emit(type: string, data?: unknown) {
		for (const listener of this.listeners.get(type) ?? []) listener({ data });
	}
}

function facility(partial: Partial<AdminFacility>): AdminFacility {
	return {
		id: 'fac-1',
		name: 'Faskes Satu',
		type: 'puskesmas',
		address: '',
		kecamatan: '',
		kabupaten_kota: '',
		provinsi: '',
		phone: '',
		total_beds: 10,
		available_beds: 5,
		is_active: true,
		short_code: 'FS1',
		...partial
	};
}

const VALID_FRAME = JSON.stringify({
	facility_id: 'fac-1',
	available_beds: 3,
	total_beds: 10,
	beds_updated_at: '2026-12-01T10:00:00Z'
});

describe('parseBedUpdated', () => {
	it('accepts a well-formed bed_updated frame', () => {
		expect(parseBedUpdated(VALID_FRAME)).toEqual({
			facility_id: 'fac-1',
			available_beds: 3,
			total_beds: 10,
			beds_updated_at: '2026-12-01T10:00:00Z'
		});
	});

	it.each([
		['malformed JSON', '{not json'],
		['a JSON array', '[]'],
		['a JSON string', '"bed_updated"'],
		['a missing facility_id', JSON.stringify({ available_beds: 3, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' })],
		['an empty facility_id', JSON.stringify({ facility_id: ' ', available_beds: 3, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' })],
		['a negative available count', JSON.stringify({ facility_id: 'fac-1', available_beds: -1, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' })],
		['a fractional count', JSON.stringify({ facility_id: 'fac-1', available_beds: 2.5, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' })],
		['available above total', JSON.stringify({ facility_id: 'fac-1', available_beds: 11, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' })],
		['an unparseable timestamp', JSON.stringify({ facility_id: 'fac-1', available_beds: 3, total_beds: 10, beds_updated_at: 'kemarin' })]
	])('rejects %s', (_label, raw) => {
		expect(parseBedUpdated(raw)).toBeNull();
	});
});

describe('applyBedUpdated', () => {
	const event: BedUpdatedEvent = {
		facility_id: 'fac-1',
		available_beds: 3,
		total_beds: 12,
		beds_updated_at: '2026-12-01T10:00:00Z'
	};

	it('updates only the matching row, in place of a re-read', () => {
		const rows = [facility({ id: 'fac-1' }), facility({ id: 'fac-2', name: 'Faskes Dua' })];
		const next = applyBedUpdated(rows, event);
		expect(next).not.toBe(rows);
		expect(next[0]).toEqual(
			expect.objectContaining({ available_beds: 3, total_beds: 12, beds_updated_at: '2026-12-01T10:00:00Z' })
		);
		expect(next[0].name).toBe('Faskes Satu');
		expect(next[1]).toBe(rows[1]);
	});

	it('returns the same array when no row matches', () => {
		const rows = [facility({ id: 'fac-9' })];
		expect(applyBedUpdated(rows, event)).toBe(rows);
	});
});

describe('createBedEventStream', () => {
	it('opens the same-origin proxy and applies bed_updated frames', () => {
		FakeEventSource.instances = [];
		const onBedUpdated = vi.fn();
		const onStatusChange = vi.fn();
		const stream = createBedEventStream({
			onBedUpdated,
			onStatusChange,
			eventSourceFactory: (url) => new FakeEventSource(url) as unknown as EventSource
		});

		expect(FakeEventSource.instances).toHaveLength(1);
		expect(FakeEventSource.instances[0].url).toBe(BED_EVENTS_URL);
		expect(BED_EVENTS_URL).toBe('/api/v1/events/beds');

		const source = FakeEventSource.instances[0];
		source.emit('open');
		expect(onStatusChange).toHaveBeenCalledWith('live');

		source.emit('bed_updated', VALID_FRAME);
		expect(onBedUpdated).toHaveBeenCalledTimes(1);
		expect(onBedUpdated).toHaveBeenCalledWith({
			facility_id: 'fac-1',
			available_beds: 3,
			total_beds: 10,
			beds_updated_at: '2026-12-01T10:00:00Z'
		});

		stream.stop();
		expect(source.closed).toBe(true);
		source.emit('bed_updated', VALID_FRAME);
		expect(onBedUpdated).toHaveBeenCalledTimes(1);
	});

	it('ignores queue_updated frames and malformed bed frames', () => {
		FakeEventSource.instances = [];
		const onBedUpdated = vi.fn();
		createBedEventStream({
			onBedUpdated,
			eventSourceFactory: (url) => new FakeEventSource(url) as unknown as EventSource
		});
		const source = FakeEventSource.instances[0];

		// A queue generation does not change any bed count: no re-read, no
		// callback. (The fake has no queue_updated listener at all, so this
		// emit is a no-op by construction — the assertion is that nothing
		// observes it.)
		source.emit('queue_updated', JSON.stringify({ facility_id: 'fac-1', action: 'queue_created' }));
		source.emit('bed_updated', '{not json');
		source.emit('bed_updated', JSON.stringify({ facility_id: 'fac-1', available_beds: 99, total_beds: 10, beds_updated_at: '2026-12-01T10:00:00Z' }));
		expect(onBedUpdated).not.toHaveBeenCalled();
	});

	it('reports offline on error and recovers on the next open', () => {
		FakeEventSource.instances = [];
		const onStatusChange = vi.fn();
		createBedEventStream({
			onBedUpdated: () => {},
			onStatusChange,
			eventSourceFactory: (url) => new FakeEventSource(url) as unknown as EventSource
		});
		const source = FakeEventSource.instances[0];

		source.emit('error');
		expect(onStatusChange).toHaveBeenCalledWith('offline');
		source.emit('open');
		expect(onStatusChange).toHaveBeenCalledWith('live');
		// Duplicate state changes are not re-reported.
		source.emit('open');
		expect(onStatusChange).toHaveBeenCalledTimes(2);
	});
});
