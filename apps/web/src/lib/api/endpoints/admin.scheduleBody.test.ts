import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest';
import { createSchedule, updateSchedule, type ScheduleInput } from './admin';
import {
	toScheduleRequest,
	validateScheduleForm,
	type ScheduleFormValues
} from '$lib/admin/scheduleForm';

/**
 * P-12: the `practitioner_id` wire rules for schedule mutation bodies.
 *
 * This file REPLACES the T-3B5 §6 suite, which asserted that
 * `practitioner_id` never appears in a schedule body at all. That
 * assertion was correct when there was no practitioner catalog: any
 * value would have been unfalsifiable, a fact in the database that no
 * human could confirm or correct. P-12 is the phase that comment
 * awaited — the catalog, the editor select, and the E2E now exist — so
 * the rule is no longer "never send it" but "send it exactly when the
 * operator chose a practitioner, and never as a lie":
 *
 *  CREATE with a practitioner chosen  -> `practitioner_id` present, the chosen id.
 *  CREATE with none (empty catalog, or "Tanpa praktisi")
 *                                     -> the key ABSENT. Not null, not "".
 *                                       Omitting it is what keeps the schedule
 *                                       practitioner-less without the server
 *                                       having to guess what null means.
 *  UPDATE with a practitioner chosen  -> key present, the chosen id.
 *  UPDATE with none (cleared)         -> key present as "". Go treats "" as
 *                                       NULL on update, and omitting the key
 *                                       would silently KEEP the old
 *                                       practitioner — the one outcome the
 *                                       operator did not ask for.
 *  UPDATE of an unrelated field       -> key absent; the link is untouched.
 *
 * Asserted in two independent ways: the serialized request body (what
 * actually goes on the wire), and the build function `toScheduleRequest`
 * (the single place a body is assembled, so the two cannot drift).
 */

const fetchMock = vi.fn();

beforeEach(() => {
	fetchMock.mockReset();
	fetchMock.mockResolvedValue(
		new Response(JSON.stringify({ success: true, data: { id: 'sched-1' } }), {
			status: 201,
			headers: { 'Content-Type': 'application/json' }
		})
	);
	vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
	vi.unstubAllGlobals();
});

const PRACTITIONER_ID = '00000000-0000-0000-0000-0000000000ff';

function validInput(): ScheduleInput {
	return {
		facility_id: '00000000-0000-0000-0000-00000000d000',
		service_unit_id: '00000000-0000-0000-0000-0000000000a1',
		schedule_date: '2026-09-30',
		start_time: '09:00',
		end_time: '12:00',
		slot_minutes: 30,
		capacity_per_slot: 2
	};
}

function validForm(): ScheduleFormValues {
	return {
		facility_id: 'f-1',
		service_unit_id: 's-1',
		practitioner_id: '',
		schedule_date: '2026-09-30',
		start_time: '09:00',
		end_time: '12:00',
		slot_minutes: '30',
		capacity_per_slot: '2'
	};
}

/** The literal JSON text of the last request, which is what the server sees. */
function lastBody(): Record<string, unknown> {
	const [, init] = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
	return JSON.parse(String((init as RequestInit).body));
}

function lastRawBody(): string {
	return String((fetchMock.mock.calls[fetchMock.mock.calls.length - 1][1] as RequestInit).body);
}

describe('schedule CREATE body carries practitioner_id exactly when chosen', () => {
	it('sends the chosen practitioner id', async () => {
		await createSchedule({ ...validInput(), practitioner_id: PRACTITIONER_ID });
		const body = lastBody();
		expect(body.practitioner_id).toBe(PRACTITIONER_ID);
		expect(lastRawBody()).toContain(`"practitioner_id":"${PRACTITIONER_ID}"`);
	});

	it('omits the key entirely when no practitioner is chosen', async () => {
		await createSchedule(validInput());
		const body = lastBody();
		expect(body).not.toHaveProperty('practitioner_id');
		// Sorted so the expectation is a set comparison, not an ordering one:
		// JSON key order carries no meaning, and asserting it would make this
		// fail on a harmless property reorder.
		expect(Object.keys(body).sort()).toEqual([
			'capacity_per_slot',
			'end_time',
			'facility_id',
			'schedule_date',
			'service_unit_id',
			'slot_minutes',
			'start_time'
		]);
	});

	it('does not send it as null or empty string on create either', async () => {
		await createSchedule(validInput());
		// JSON.stringify drops undefined, so a careless spread could leave the key
		// absent (fine) or present with a null/empty value (NOT fine — that would
		// be a practitioner claim with no practitioner in it).
		expect(lastRawBody()).not.toContain('practitioner');
	});
});

describe('schedule UPDATE body carries practitioner_id exactly when the link changes', () => {
	it('sends the chosen practitioner id on a full update', async () => {
		await updateSchedule('sched-1', { ...validInput(), practitioner_id: PRACTITIONER_ID });
		const body = lastBody();
		expect(body.practitioner_id).toBe(PRACTITIONER_ID);
		expect(body.facility_id).toBe(validInput().facility_id);
	});

	it('sends an empty string to unlink, never an omitted key', async () => {
		// Omitting the key would silently keep the old practitioner; ""
		// is the explicit unlink the server understands.
		await updateSchedule('sched-1', { practitioner_id: '' });
		expect(lastBody()).toEqual({ practitioner_id: '' });
	});

	it('omits the key on an unrelated partial update, leaving the link untouched', async () => {
		await updateSchedule('sched-1', { slot_minutes: 45, capacity_per_slot: 3 });
		const body = lastBody();
		expect(body).not.toHaveProperty('practitioner_id');
		expect(body).toEqual({ slot_minutes: 45, capacity_per_slot: 3 });
	});
});

describe('toScheduleRequest builds the practitioner key per the wire rules', () => {
	it('includes the chosen id on create', () => {
		const body = toScheduleRequest({ ...validForm(), practitioner_id: PRACTITIONER_ID });
		expect(body.practitioner_id).toBe(PRACTITIONER_ID);
		expect(Object.keys(body).sort()).toEqual([
			'capacity_per_slot',
			'end_time',
			'facility_id',
			'practitioner_id',
			'schedule_date',
			'service_unit_id',
			'slot_minutes',
			'start_time'
		]);
	});

	it('omits the key on create when no practitioner is chosen', () => {
		const body = toScheduleRequest(validForm());
		expect(body).not.toHaveProperty('practitioner_id');
		expect(JSON.stringify(body)).not.toContain('practitioner');
		expect(Object.keys(body).sort()).toEqual([
			'capacity_per_slot',
			'end_time',
			'facility_id',
			'schedule_date',
			'service_unit_id',
			'slot_minutes',
			'start_time'
		]);
	});

	it('sends "" on update when the practitioner was cleared', () => {
		const body = toScheduleRequest(validForm(), { includeEmptyPractitioner: true });
		expect(body.practitioner_id).toBe('');
	});

	it('sends the chosen id on update too', () => {
		const body = toScheduleRequest(
			{ ...validForm(), practitioner_id: PRACTITIONER_ID },
			{ includeEmptyPractitioner: true }
		);
		expect(body.practitioner_id).toBe(PRACTITIONER_ID);
	});

	/**
	 * Numbers, not strings.
	 *
	 * Go decodes `slot_minutes` into an `int`. Sending "30" is a JSON type
	 * error, and the operator would be told their JSON was malformed rather than
	 * that a field was wrong — so the conversion is asserted here.
	 */
	it('converts the numeric fields to numbers', () => {
		const body = toScheduleRequest(validForm());
		expect(typeof body.slot_minutes).toBe('number');
		expect(typeof body.capacity_per_slot).toBe('number');
		expect(body.slot_minutes).toBe(30);
		expect(body.capacity_per_slot).toBe(2);
	});

	/**
	 * A form seeded from an existing row keeps its practitioner.
	 *
	 * An update seeded from a row is exactly where a practitioner id could
	 * be lost "just to be safe" — and the schedule would come back
	 * practitioner-less, or worse, silently keep a practitioner the
	 * operator meant to clear. The builder reads the form value, so the
	 * value travels.
	 */
	it('keeps the practitioner of the row being edited', () => {
		const body = toScheduleRequest(
			{ ...validForm(), practitioner_id: PRACTITIONER_ID },
			{ includeEmptyPractitioner: true }
		);
		expect(body.practitioner_id).toBe(PRACTITIONER_ID);
	});
});

describe('validateScheduleForm rejects a practitioner outside the offered set', () => {
	it('rejects a chosen id that is not offered at the facility', () => {
		const errors = validateScheduleForm(
			{ ...validForm(), practitioner_id: PRACTITIONER_ID },
			['00000000-0000-0000-0000-0000000000aa']
		);
		expect(errors.practitioner_id).toBe('Praktisi tidak tersedia di fasilitas ini.');
	});

	it('accepts a chosen id that is offered, and accepts no choice at all', () => {
		expect(
			validateScheduleForm(
				{ ...validForm(), practitioner_id: PRACTITIONER_ID },
				[PRACTITIONER_ID]
			)
		).toEqual({});
		expect(validateScheduleForm(validForm(), [])).not.toHaveProperty('practitioner_id');
	});
});
