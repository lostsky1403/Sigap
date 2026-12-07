<script lang="ts">
	import { onMount, tick } from 'svelte';
	import BookingStepper from '$lib/citizen/BookingStepper.svelte';
	import BookingSummary from '$lib/citizen/BookingSummary.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Select, { type Option } from '$lib/ui/Select.svelte';
	import Textarea from '$lib/ui/Textarea.svelte';
	import Button from '$lib/ui/Button.svelte';
	import ErrorState from '$lib/ui/ErrorState.svelte';
	import EmptyState from '$lib/ui/EmptyState.svelte';
	import PageHeader from '$lib/ui/PageHeader.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { AlertTriangle, CalendarCheck, Copy, Check, FolderSearch } from 'lucide-svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import {
		bookAppointment,
		listPublicFacilities,
		listPublicSchedules,
		listPublicServiceUnits
	} from '$lib/api/endpoints/public';
	import { isAbort, type ApiError } from '$lib/api/errors';
	import { hasSession as readHasSession } from '$lib/stores/session';
	import type {
		BookAppointmentResult,
		PublicFacility,
		PublicScheduleSlot,
		PublicServiceUnit
	} from '$lib/api/types/api';
	import {
		checkInDeepLink,
		classifyTransactionFailure,
		resolveFailureMessage,
		validateAppointmentTime,
		validateName,
		validatePhone,
		validateRequired,
		type FlowFailure
	} from '$lib/citizen/citizenFlow';

	/**
	 * /appointments/new — public booking.
	 *
	 * Three steps (Fasilitas, Layanan, Waktu + data) that map to three
	 * ideas rather than three pages. A step is not a route and not a separate
	 * submit: the whole thing is one form, one request, validated as a unit.
	 * Stepping shows progress and lets the form sections come into focus one at
	 * a time on a small screen.
	 *
	 * The step is derived from the selections rather than stored as a counter,
	 * so it is impossible to be on step 3 with no facility chosen, and
	 * backtracking is automatic — clearing the facility returns the citizen to
	 * step 1, because that is genuinely where they are.
	 */

	type LoadState = 'loading' | 'ready' | 'error';
	type Step = 1 | 2 | 3;

	/* ---------------- catalogs ---------------- */

	let facilities: PublicFacility[] = [];
	let serviceUnits: PublicServiceUnit[] = [];
	let catalogState: LoadState = 'loading';
	let catalogError: ApiError | null = null;
	/** Discards a slow earlier service-unit response when a newer one exists. */
	let serviceRequestId = 0;

	/* ---------------- selections ---------------- */

	let facilityId = '';
	let serviceUnitId = '';
	let patientName = '';
	let patientPhone = '';
	let notes = '';
	/**
	 * P-18: explicit booking consent (text version "v1", see
	 * design/patient-identity-consent.md §6). The server requires it —
	 * a booking without consent_given: true is answered 400 — and the
	 * checkbox is deliberately NOT restored from the session draft: a
	 * saved draft must not come back pre-ticked, because consent is a
	 * per-submit affirmation, not a saved preference.
	 */
	let consentGiven = false;

	/* ---------------- slots (P-03) ---------------- */

	/*
		Booking is slot-first: the citizen picks a date, then a slot from the
		schedule rows for that facility + unit + day. There is no free time
		input anymore — a typed time could land off-grid, outside the hours,
		or on a day the service is closed, and the citizen would only learn
		that after submitting. The slot list is the schedule, shown honestly:
		each slot carries its remaining capacity, a full slot is disabled
		rather than offered, and a day with no rows at all is a closed day,
		not an empty list the citizen has to interpret.
	*/
	let slotDate = '';
	let slots: PublicScheduleSlot[] = [];
	let slotsState: 'idle' | LoadState = 'idle';
	let slotsError: ApiError | null = null;
	/** Discards a slow earlier availability response when a newer one exists. */
	let slotRequestId = 0;

	/** The slot the citizen picked, as its schedule id + start time. */
	let selectedScheduleId = '';
	let selectedSlotStart = '';

	/** A draft-restored slot waiting for its date's list to arrive. */
	let pendingSlotStart = '';
	let pendingScheduleId = '';
	let pendingSlotUnit = '';

	$: selectedSlot =
		slots.find(
			(s) => s.schedule_id === selectedScheduleId && s.start_time === selectedSlotStart
		) ?? null;

	/*
		The instant that gets submitted, derived from the picked slot rather
		than typed. Local "YYYY-MM-DDTHH:mm": the slot times are WIB wall
		clock and the citizen's device is read in its local zone, the same
		convention the old datetime-local input used. `submit()` converts it
		to RFC3339 UTC; the server converts it back to WIB before comparing
		it against the schedule's date and hours.
	*/
	$: appointmentTime =
		slotDate && selectedSlot ? `${slotDate}T${selectedSlot.start_time}` : '';

	/** Today in the device's local zone, the earliest bookable date. */
	const minSlotDate = (() => {
		const now = new Date();
		const pad = (n: number) => String(n).padStart(2, '0');
		return `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
	})();

	/* ---------------- form state ---------------- */

	let fieldErrors: Record<string, string> = {};
	let submitFailure: FlowFailure | null = null;
	let submitting = false;
	let result: BookAppointmentResult | null = null;
	let copyHint = '';
	let copied = false;

	/* ---------------- draft persistence ---------------- */

	/*
		The selections are kept in sessionStorage so a refresh or a trip back
		through history does not strand a half-finished booking. Session-scoped
		on purpose: it is cleared when the tab closes and it never outlives the
		browser session that produced it.

		Persistence is best-effort. Storage can be unavailable (private mode,
		quota, a disabled API), and the form must still work when it is — every
		access is guarded, and a failure means "start fresh", never an error.
	*/
	const DRAFT_KEY = 'sigap:booking:draft';

	function readDraft(): {
		facilityId: string;
		serviceUnitId: string;
		slotDate: string;
		slotStart: string;
		scheduleId: string;
		patientName: string;
		patientPhone: string;
		notes: string;
	} | null {
		if (typeof window === 'undefined') return null;
		try {
			const raw = window.sessionStorage.getItem(DRAFT_KEY);
			if (!raw) return null;
			const parsed: unknown = JSON.parse(raw);
			if (!parsed || typeof parsed !== 'object') return null;
			const draft = parsed as Record<string, unknown>;
			const asString = (v: unknown) => (typeof v === 'string' ? v : '');
			/*
				Old drafts stored a single `appointmentTime` ("YYYY-MM-DDTHH:mm").
				The date and the slot start it carries are still the same choice,
				so they restore through the same path — the schedule id cannot be
				recovered from it, and the slot is re-matched by start time once
				the list arrives.
			*/
			const legacyTime = asString(draft.appointmentTime);
			return {
				facilityId: asString(draft.facilityId),
				serviceUnitId: asString(draft.serviceUnitId),
				slotDate: asString(draft.slotDate) || legacyTime.slice(0, 10),
				slotStart: asString(draft.slotStart) || legacyTime.slice(11, 16),
				scheduleId: asString(draft.scheduleId),
				patientName: asString(draft.patientName),
				patientPhone: asString(draft.patientPhone),
				notes: asString(draft.notes)
			};
		} catch {
			return null;
		}
	}

	function writeDraft() {
		if (typeof window === 'undefined') return;
		try {
			window.sessionStorage.setItem(
				DRAFT_KEY,
				JSON.stringify({
					facilityId,
					serviceUnitId,
					slotDate,
					slotStart: selectedSlotStart,
					scheduleId: selectedScheduleId,
					patientName,
					patientPhone,
					notes
				})
			);
		} catch {
			/* storage unavailable — persistence is best-effort */
		}
	}

	function clearDraft() {
		if (typeof window === 'undefined') return;
		try {
			window.sessionStorage.removeItem(DRAFT_KEY);
		} catch {
			/* ignore */
		}
	}

	/*
		The first reactive flush runs before `onMount` restores the saved draft,
		so an unguarded write there would clobber sessionStorage with an empty
		form before it can be read back. The write is gated until the restore
		decision has been made (`draftHydrated` is set at the end of `onMount`).
	*/
	let draftHydrated = false;

	$: if (draftHydrated) writeDraft();

	/* ---------------- derived ---------------- */

	$: selectedFacility = facilities.find((f) => f.id === facilityId) ?? null;
	$: selectedServiceUnit = serviceUnits.find((u) => u.id === validServiceUnitId) ?? null;

	/*
		Service units are requested per facility rather than fetched once for the
		whole catalog and filtered in the browser. The endpoint takes a real
		`facility_id` parameter, so using it is the honest route — and it means
		the list can never show a unit belonging to another clinic beside a
		chosen facility, which is the mistake a client-side filter invites once
		the catalog is large enough to be stale.
	*/
	$: unitsForFacility = serviceUnits.filter((u) => u.facility_id === facilityId);

	/*
		Select options, built from the loaded rows.

		Using the Select primitive rather than a hand-rolled <select> is what
		keeps the label association intact: Field hands the control an id and a
		describedby list, and Select applies them. A raw element with the ids
		typed alongside it renders correctly in a screenshot and is completely
		unlabelled for a screen reader — the failure Field exists to prevent.
	*/
	$: facilityOptions = facilities.map<Option>((facility) => ({
		value: facility.id,
		label: facility.name
	}));

	$: serviceOptions = unitsForFacility.map<Option>((unit) => ({
		value: unit.id,
		label: unit.name
	}));

	/**
	 * The service selection that is actually valid right now.
	 *
	 * Derived rather than stored-and-mutated, and that is the whole point.
	 * The first version cleared `serviceUnitId` from a handler when the
	 * facility changed. Two things went wrong:
	 *
	 *   1. At change time the new clinic's list has not arrived, so a valid
	 *      unit looked invalid purely because the array was still empty — and
	 *      the guard against that (`if empty, skip`) also skipped the real
	 *      case, leaving a unit from the previous clinic selected.
	 *   2. Mutating a variable inside a reactive block does not recompute the
	 *      other reactive values that depend on it. Svelte orders the graph
	 *      from declarations, and `reconcileServiceUnit` writing `serviceUnitId`
	 *      is invisible to it, so `step` silently kept saying 3.
	 *
	 * A single derived value removes both problems. There is no window in
	 * which the stored selection and the valid selection disagree, because
	 * there is only one of them.
	 *
	 * Re-picking the SAME facility is safe without a loading flag: `serviceUnits`
	 * is not cleared while a request is in flight, so the previous list is
	 * still being filtered — and it still contains the chosen unit.
	 */
	$: validServiceUnitId =
		serviceUnitId && unitsForFacility.some((u) => u.id === serviceUnitId) ? serviceUnitId : '';

	$: step = (!facilityId ? 1 : !validServiceUnitId ? 2 : 3) as Step;

	/*
		The primary control reflects the step rather than a constant. Until a
		facility and a service are chosen there is nothing to confirm, so the
		button reads "Lanjutkan"; pressing it still validates and reports which
		selection is missing (the step advances by selection, but the button is
		never disabled — a disabled control would be a dead button and would
		silence the early validation that names the missing field). On the last
		step it becomes the real action: "Konfirmasi janji temu".
	*/
	$: bookingReady = step === 3;
	$: submitLabel = bookingReady ? 'Konfirmasi janji temu' : 'Lanjutkan';

	// The store exposes a getter function, not a value. Calling it keeps the
	// prop a plain boolean, which is all ErrorState is allowed to know about.
	$: hasSession = readHasSession();

	/**
	 * A service unit that does not belong to the chosen facility is invalid.
	 *
	 * When the facility changes, a previously selected unit may not exist for
	 * the new one. Carrying it forward would submit a mismatched pair, and the
	 * server would reject it with "Unit layanan tidak ditemukan" — a correct
	 * error about a selection the citizen never made.
	 *
	 * Two guards matter here. The clear is skipped while the new list is still
	 * in flight, because `unitsForFacility` is legitimately empty during load
	 * and an unconditional check would wipe the selection on every change. And
	 * it is skipped when the unit is still valid, so re-picking the same clinic
	 * does not throw away a good choice.
	 */
	/**
	 * On facility change.
	 *
	 * Nothing to do beyond letting the derived `validServiceUnitId` recompute.
	 * An earlier version cleared the selection here, which was both unreliable
	 * (the new list had not arrived) and invisible to the rest of the reactive
	 * graph (mutating a variable here does not recompute `step`). Dropping an
	 * invalid selection is now a property of the state instead of an event.
	 */
	function onFacilityChanged() {
		/* intentionally empty: validity is derived, not enforced by mutation */
	}
	/* ---------------- catalog loading ---------------- */

	async function loadFacilities() {
		const outcome = await listPublicFacilities();
		if (outcome.ok) {
			facilities = outcome.data;
			catalogState = 'ready';
			catalogError = null;
		} else if (!isAbort(outcome.error)) {
			/*
				Abort is checked after the `ok` narrowing because `ApiResult` is a
				discriminated union: reading `.error` on the success arm is a
				type error, and the compiler is right to refuse. The order also
				matches the meaning — there is nothing to abort on a success.
			*/
			catalogState = 'error';
			catalogError = outcome.error;
		}
	}

	/**
	 * Loads service units for a facility, discarding stale responses.
	 *
	 * The request id is compared after the await: switching facility quickly
	 * fires several requests, and without this the last to *arrive* would win
	 * rather than the last *issued*, leaving a list of units for the clinic the
	 * citizen just navigated away from.
	 */
	async function loadServiceUnits(forFacilityId: string) {
		const id = ++serviceRequestId;
		if (!forFacilityId) {
			serviceUnits = [];
			return;
		}
		const outcome = await listPublicServiceUnits(forFacilityId);
		if (id !== serviceRequestId) return;
		serviceUnits = outcome.ok ? outcome.data : [];
	}

	$: if (facilityId) void loadServiceUnits(facilityId);
	/*
		Clearing when the facility is cleared is not redundant with the line
		above. A reactive block only re-runs when its dependency changes, and
		this one's dependency is a *truthy* facilityId, so the empty branch
		would never execute on its own.
	*/
	$: if (!facilityId) {
		serviceRequestId += 1;
		serviceUnits = [];
	}

	/* ---------------- slot loading ---------------- */

	/**
	 * Loads the bookable slots for a facility + unit + WIB date, discarding
	 * stale responses the same way the service-unit loader does.
	 *
	 * An empty `slots` array is a loaded answer (the service is closed that
	 * day), not a failure — it must land in `ready` with zero rows, or the
	 * page would show a loading spinner where it should show the closed-day
	 * message.
	 */
	async function loadSchedules(forFacilityId: string, forServiceUnitId: string, forDate: string) {
		const id = ++slotRequestId;
		if (!forFacilityId || !forServiceUnitId || !forDate) {
			slots = [];
			slotsState = 'idle';
			return;
		}
		slotsState = 'loading';
		slotsError = null;
		const outcome = await listPublicSchedules(forFacilityId, forServiceUnitId, forDate);
		if (id !== slotRequestId) return;
		if (outcome.ok) {
			slots = outcome.data.slots;
			slotsState = 'ready';
			slotsError = null;
			restorePendingSlot(forServiceUnitId);
		} else if (!isAbort(outcome.error)) {
			slots = [];
			slotsState = 'error';
			slotsError = outcome.error;
		}
	}

	$: if (validServiceUnitId && slotDate) {
		void loadSchedules(facilityId, validServiceUnitId, slotDate);
	}
	/*
		When the unit or the date goes away, the slot list goes with it — and
		so does the picked slot, which belonged to that unit on that date.
		Keeping it would submit a schedule for a unit the citizen no longer
		has selected.
	*/
	$: if (!validServiceUnitId || !slotDate) {
		slotRequestId += 1;
		slots = [];
		slotsState = 'idle';
		selectedScheduleId = '';
		selectedSlotStart = '';
	}

	/**
	 * Re-selects a draft-restored slot once its date's list has arrived.
	 *
	 * The schedule id is preferred (it is the exact row), the start time is
	 * the fallback for old drafts that never stored one. The unit must match
	 * the draft's unit: without that, a re-picked unit could auto-select a
	 * same-clock-time slot the citizen never chose. A slot that has filled
	 * up since the draft was saved is not resurrected — the citizen picks
	 * again from what is actually available.
	 *
	 * The pending values are consumed on the first list that arrives for any
	 * unit, matched or not — a stale pending must not survive to ambush a
	 * later unit change.
	 */
	function restorePendingSlot(forServiceUnitId: string) {
		if (!pendingSlotStart) return;
		if (forServiceUnitId === pendingSlotUnit) {
			const match =
				slots.find(
					(s) =>
						s.start_time === pendingSlotStart &&
						(!pendingScheduleId || s.schedule_id === pendingScheduleId) &&
						s.available
				) ?? slots.find((s) => s.start_time === pendingSlotStart && s.available);
			if (match) {
				selectedScheduleId = match.schedule_id;
				selectedSlotStart = match.start_time;
			}
		}
		pendingSlotStart = '';
		pendingScheduleId = '';
		pendingSlotUnit = '';
	}

	/** A new date means a new list, and the old pick does not carry over. */
	function onSlotDateChanged() {
		selectedScheduleId = '';
		selectedSlotStart = '';
		const nextErrors = { ...fieldErrors };
		delete nextErrors.slot;
		fieldErrors = nextErrors;
		submitFailure = null;
	}

	function selectSlot(slot: PublicScheduleSlot) {
		selectedScheduleId = slot.schedule_id;
		selectedSlotStart = slot.start_time;
		const nextErrors = { ...fieldErrors };
		delete nextErrors.slot;
		fieldErrors = nextErrors;
	}

	/** "09:00" renders as "09.00": Indonesian clock, not a colon. */
	function formatClock(hhmm: string): string {
		return hhmm.replace(':', '.');
	}

	/* ---------------- submit ---------------- */

	function validate(): Record<string, string> {
		const errors: Record<string, string> = {};

		/*
			Validate only the step the citizen can actually see.

			Steps 2 and 3 are `disabled` and hidden until their predecessor is
			satisfied, so reporting their errors tells someone to fill in fields
			that are `display: none` — five messages at once on a pristine form,
			four of them pointing at controls that cannot be reached. The first
			incomplete step is the only one whose errors are actionable, so the
			form reports that step and stops.
		*/
		const facilityError = validateRequired(facilityId, 'Fasilitas');
		if (facilityError) {
			errors.facility_id = facilityError;
			return errors;
		}
		// Validated against the DERIVED selection, not the raw one. Submitting
		// `serviceUnitId` directly would send a stale unit belonging to another
		// clinic whenever the citizen changed facility mid-form, and the server
		// would answer "Unit layanan tidak ditemukan" — a correct error about a
		// choice they never made.
		const unitError = validateRequired(validServiceUnitId, 'Layanan');
		if (unitError) {
			errors.service_unit_id = unitError;
			return errors;
		}

		// Step 3 is now on screen, so its fields are fair to report together.
		// The date comes before the slot: without a date there is no list to
		// pick from, and without a slot there is no booking — the server
		// refuses a schedule-less booking (P-03, Q1), so the client must not
		// let one reach it.
		const dateError = validateRequired(slotDate, 'Tanggal kunjungan');
		if (dateError) {
			errors.slot_date = dateError;
			return errors;
		}
		const slotError = validateRequired(selectedScheduleId, 'Jam kunjungan');
		if (slotError) {
			errors.slot = slotError;
			return errors;
		}
		/*
			The composed time is derived from the picked slot, so it can only
			fail here on a boundary race (the slot's start passed between
			picking and submitting). The message attaches to the slot group —
			the time has no field of its own anymore — and the citizen
			re-picks from the reloaded list.
		*/
		const timeError = validateAppointmentTime(appointmentTime);
		if (timeError) errors.slot = timeError;
		const nameError = validateName(patientName);
		if (nameError) errors.patient_display_name = nameError;
		const phoneError = validatePhone(patientPhone);
		if (phoneError) errors.patient_phone = phoneError;
		// P-18: booking consent is required by the server (400 without
		// it), so the client must not let an unticked submit reach it.
		if (!consentGiven) {
			errors.consent =
				'Centang persetujuan pemrosesan data untuk membuat janji temu.';
		}
		return errors;
	}

	/**
	 * The id list a control should point `aria-describedby` at.
	 *
	 * Field renders its helper and error at `<id>-helper` and `<id>-error`, and
	 * those are the ids that must be referenced here. Deriving them by string
	 * concatenation rather than taking Field's slot props is deliberate: the
	 * `let:` slot-prop syntax is Svelte 4 and is not available here, so the
	 * convention has to be restated. It is duplicated knowledge, and the test
	 * below asserts every referenced id actually exists in the DOM — which is
	 * what stops the duplication from silently rotting.
	 */
	function describedByFor(key: string, error: string | undefined): string {
		const id = `sigap-booking-${key}`;
		return error ? `${id}-error` : '';
	}

	/**
	 * Reopens a step the citizen has already completed.
	 *
	 * The selections live on this page, so clearing them is this page's job;
	 * the stepper only reports which step was chosen. Clearing the facility
	 * also clears the service, because a unit belongs to one clinic — keeping
	 * it would either submit a mismatched pair or, once the new clinic's list
	 * arrived, silently bounce the citizen back to step 3 with a unit they
	 * never chose.
	 *
	 * The guard is not distrust of the stepper, which only renders buttons for
	 * completed steps. It keeps "no jumping ahead" true at the one place that
	 * could break it.
	 */
	async function revisitStep(target: number) {
		if (target >= step) return;

		if (target === 1) {
			facilityId = '';
			serviceUnitId = '';
			// The reactive block on `facilityId` drops the loaded units, so the
			// next clinic is never offered the previous clinic's services.
		} else {
			serviceUnitId = '';
		}

		const nextErrors = { ...fieldErrors };
		delete nextErrors.facility_id;
		delete nextErrors.service_unit_id;
		delete nextErrors.slot_date;
		delete nextErrors.slot;
		fieldErrors = nextErrors;
		// A failure message about the previous attempt is stale as soon as the
		// selection behind it changes.
		submitFailure = null;

		/*
			The button that was clicked stops being a button the moment the step
			is no longer completed, so focus would fall back to <body> and the
			next Tab would restart at the top of the page. Moving it to the
			control that now needs a choice keeps the keyboard journey
			continuous. After `tick()`, because the reopened fieldset is still
			`display:none` for this frame and a hidden control cannot take focus.
		*/
		await tick();
		document
			.getElementById(
				target === 1 ? 'sigap-booking-facility_id' : 'sigap-booking-service_unit_id'
			)
			?.focus();
	}

	async function submit() {
		if (submitting) return;

		const errors = validate();
		fieldErrors = errors;

		if (Object.keys(errors).length > 0) {
			/*
				Focus the first invalid control. A validation summary alone is not
				enough: the citizen is told what is wrong but not where, and on a
				three-step form the offending field may be a screen away.
			*/
			await tick();
			const firstKey = Object.keys(errors)[0];
			document.getElementById(`sigap-booking-${firstKey}`)?.focus();
			return;
		}

		submitting = true;
		submitFailure = null;

		const outcome = await bookAppointment({
			facilityId,
			serviceUnitId: validServiceUnitId,
			practitionerScheduleId: selectedScheduleId,
			patientName: patientName.trim(),
			patientPhone: patientPhone.trim(),
			/*
				RFC3339 UTC, not the raw control value. The picked slot is a
				WIB wall-clock time ("YYYY-MM-DDTHH:mm" in the device's local
				zone) and the backend parses RFC3339, so sending it verbatim
				fails with "Format waktu janji temu tidak valid". Converting
				here also means the time shown in the summary is the instant
				that gets stored, rather than two differently zoned readings
				of one booking.
			*/
			appointmentTime: new Date(appointmentTime).toISOString(),
			// P-18: the consent the citizen ticked, with the version of
			// the text they saw. The server is the authority — an unknown
			// version is answered 400.
			consentGiven,
			consentTextVersion: 'v1'
		});

		if (outcome.ok) {
			result = outcome.data;
			submitting = false;
			// The booking is complete; a stale draft must not resurrect it on a
			// later visit to this page.
			clearDraft();
			/*
				Move focus to the confirmation. Otherwise a screen reader or
				keyboard user is left focused on a submit button that no longer
				exists, and the next Tab goes somewhere arbitrary.

				`preventScroll` because focusing normally scrolls the section into
				view, and the section sits below the page header — so the browser
				scrolled 88px and left the h1 "Janji temu berhasil" clipped under
				the sticky masthead. The citizen's first sight of the success
				message was a sliced-off word. The page is already at the top when
				the form is replaced, so there is nothing to scroll to.
			*/
			await tick();
			document.getElementById('sigap-booking-confirmation')?.focus({ preventScroll: true });
			return;
		}

		submitting = false;
		/*
			An abort is a navigation or a superseded submit, not a failure.
			Showing an error here would flash a red panel at someone who simply
			moved on to another page. Checked after the `ok` narrowing because
			`ApiResult` is a discriminated union and `.error` only exists on the
			failure arm.
		*/
		if (isAbort(outcome.error)) return;

		submitFailure = classifyTransactionFailure(outcome.error);

		/*
			The banner is the first child of the form, above the step-3
			fieldset. On a phone the submit button is a long scroll below it, so
			before this the alert rendered entirely off-screen at a negative
			offset: the citizen saw an unchanged form and tapped again, and
			`document.activeElement` stayed on <body> so nothing was announced
			either. Scrolling it to the middle and focusing it fixes both halves
			— the sighted citizen is shown where the failure is, and a screen
			reader user lands on the message instead of on a button that has
			just become a no-op.

			`tick()` first: the node does not exist until the update that renders
			it has been applied, and measuring before that finds nothing.
		*/
		await tick();
		const failureNode = document.getElementById('sigap-booking-failure');
		// scrollIntoView is not implemented under jsdom, and a failed submit
		// must not throw there; the optional call leaves the focus below
		// unconditional.
		failureNode?.scrollIntoView?.({ block: 'center' });
		failureNode?.focus();
	}

	/**
	 * Copies the check-in code and says whether it worked.
	 *
	 * The clipboard API rejects without a user gesture and in insecure
	 * contexts, so this failure is real rather than theoretical. The fallback
	 * is a truthful message, not a silent no-op that would leave the citizen
	 * believing the code is on their clipboard.
	 */
	async function copyCheckinCode() {
		if (!result?.checkin_code) return;
		try {
			await navigator.clipboard.writeText(result.checkin_code);
			copyHint = 'Kode check-in tersalin.';
			copied = true;
		} catch {
			copyHint = 'Tidak dapat menyalin otomatis. Salin manual dari kotak kode.';
			copied = false;
		}
		setTimeout(() => {
			copyHint = '';
			copied = false;
		}, 4000);
	}

	function reset() {
		result = null;
		submitFailure = null;
		fieldErrors = {};
		copyHint = '';
		copied = false;
		/*
			The slot just booked may be full now, so the pick is dropped and
			the list reloaded — a second booking from a stale list would only
			learn the slot is gone after submitting.
		*/
		selectedScheduleId = '';
		selectedSlotStart = '';
		if (validServiceUnitId && slotDate) void loadSchedules(facilityId, validServiceUnitId, slotDate);
	}

	$: deepLink = result ? checkInDeepLink(result.checkin_code) : '/appointments/check-in';

	/**
	 * The one line to show for a failed submit.
	 *
	 * Resolved here rather than in the template because `FlowFailure` is a
	 * discriminated union: only the arms that carry a `message` have one, so
	 * a template branch that reads `.message` on `wrong-code` is a type error.
	 * Concentrating the decision also means there is exactly one place where a
	 * server message can be replaced, and exactly one generic fallback.
	 */
	$: failureMessage = resolveFailureMessage(submitFailure);

	onMount(() => {
		/*
			`/faskes` links here with `?facility_id=...`, and honouring it is the
			entire point of that link: the citizen already chose a clinic on the
			previous page and should not choose it again.

			Read from `window.location` rather than SvelteKit's `page` store so
			the component stays testable in jsdom with no router, which is how
			every other page test in this repo works.
		*/
		const params = new URLSearchParams(window.location.search);
		const preselected = params.get('facility_id') ?? '';
		const draft = readDraft();
		void loadFacilities().then(() => {
			/*
				Applied after the catalog arrives, and only if the id is real. A
				preselected id that is not in the catalog would otherwise leave
				the select showing "Pilih fasilitas..." with a hidden value
				behind it, so the summary and the request body would disagree
				with what the citizen sees.
			*/
			if (preselected && facilities.some((f) => f.id === preselected)) {
				// A fresh catalog choice is a new intent; it wins over a stale
				// draft from an earlier half-finished booking.
				facilityId = preselected;
				clearDraft();
			} else if (draft) {
				/*
					A draft facility is restored only if it is still in the
					catalog. Restoring a stale id behind an empty select is the
					same phantom-selection bug the preselected branch above
					guards against — and with an empty catalog it is worse: the
					form would open on step 2 with a facility that does not
					exist. The typed fields are the citizen's own words and
					are kept regardless; only the catalog-bound selections are
					dropped when the catalog no longer contains them.
				*/
				if (draft.facilityId && facilities.some((f) => f.id === draft.facilityId)) {
					facilityId = draft.facilityId;
					serviceUnitId = draft.serviceUnitId;
				}
				/*
					The date restores directly; the slot itself is restored by
					`restorePendingSlot` once that date's list arrives, so a
					slot that filled up while the citizen was away is not
					resurrected. The pending unit is stored alongside so the
					restore only fires for the draft's own unit.
				*/
				slotDate = draft.slotDate;
				pendingSlotStart = draft.slotStart;
				pendingScheduleId = draft.scheduleId;
				pendingSlotUnit = draft.serviceUnitId;
				patientName = draft.patientName;
				patientPhone = draft.patientPhone;
				notes = draft.notes;
			}
			// From here on, changes are the citizen's own and may be persisted.
			draftHydrated = true;
		});
	});
</script>

<svelte:head>
	<title>Buat Janji Temu — Sigap</title>
</svelte:head>

<div class="sigap-page sigap-booking">
	<!--
		The shared page opener, in its no-rule variant.

		The Pen draws every booking frame with an eyebrow and a title but no 2px
		rule, so this journey opens with the label rather than the mark. The
		lede tracks the step: it names what this step asks for, which is why it
		is a value here and not a constant.

		On success the same opener changes its claim rather than staying behind
		as an instruction the citizen has already followed. A header still
		asking them to choose a facility sits above a panel saying the booking
		is done, and the contradiction is the first thing read.
	-->
	<PageHeader
		rule="none"
		eyebrow="Buat janji temu"
		title={result ? 'Janji temu berhasil' : 'Buat janji temu'}
		description={result
			? 'Tunjukkan kode ini di loket fasilitas.'
			: 'Pilih fasilitas kesehatan terlebih dahulu.'}
	/>

	<!--
		A catalog failure means there is nothing to book against, so the whole
		form is replaced rather than shown disabled. A form with nothing in it
		looks broken; an explanation does not.
	-->
	{#if catalogState === 'error' && catalogError}
		<section class="sigap-booking__section">
			<ErrorState
				error={catalogError}
				{hasSession}
				onRetry={loadFacilities}
				retryLabel="Muat ulang"
			/>
		</section>
	{:else if catalogState === 'loading'}
		<section class="sigap-booking__section">
			<div class="sigap-booking__loading" role="status" aria-busy="true" aria-live="polite">
				<p class="sigap-booking__loading-text">Memuat data fasilitas...</p>
			</div>
		</section>
	{:else if facilities.length === 0}
		<!--
			An empty catalog is an operational state, not a citizen error — the
			same distinction /faskes and Beranda draw with this exact copy. The
			whole form is replaced rather than shown with an empty select: a
			select with nothing in it invites a submit that can only fail, and
			the validation would then blame the citizen ("Fasilitas wajib
			diisi") for a catalog the operator has not filled. Retry is the
			only honest way out here; a walk-in needs the same catalog, so
			offering it as an alternative would send the citizen to the same
			empty state on another page.
		-->
		<section class="sigap-booking__section">
			<EmptyState
				title="Belum ada data faskes"
				description="Daftar fasilitas kesehatan masih kosong, jadi janji temu belum bisa dibuat. Faskes akan tersedia di sini setelah diaktifkan oleh pengelola."
				icon={FolderSearch}
				actionLabel="Muat ulang"
				onAction={loadFacilities}
			/>
		</section>
	{:else if result}
		<!-- ============================ SUCCESS ============================ -->
		<section
			class="sigap-booking__confirmation"
			style:border-radius={RADIUS.panel}
			aria-labelledby="sigap-booking-confirmed-title"
			tabindex="-1"
			id="sigap-booking-confirmation"
		>
			<!--
				role="status" so the confirmation is announced when it replaces
				the form. Without it, a screen reader user who submitted gets
				silence and no way to know the booking succeeded.
			-->
			<div class="sigap-booking__confirm-head" role="status">
				<span class="sigap-booking__confirm-icon" aria-hidden="true">
					<Icon icon={CalendarCheck} size={20} />
				</span>
				<div>
					<h2 class="sigap-section-title" id="sigap-booking-confirmed-title">
						Janji temu berhasil
					</h2>
					<p class="sigap-booking__confirm-sub">
						Simpan kode check-in Anda. Kode ini dipakai untuk check-in di fasilitas.
					</p>
				</div>
			</div>

			<div class="sigap-booking__code-block">
				<p class="sigap-booking__code-label" id="sigap-booking-code-label">Kode check-in</p>
				<!--
					user-select: all. This is a six-character code a citizen has to
					write down or paste into another device, so making it awkward to
					select would be actively hostile. The whole point is that they
					can take it away from this screen.
				-->
				<p
					class="sigap-booking__code sigap-identifier"
					aria-labelledby="sigap-booking-code-label"
					data-testid="booking-checkin-code"
				>
					{result.checkin_code}
				</p>
				<Button
					variant="secondary"
					icon={copied ? Check : Copy}
					onClick={copyCheckinCode}
				>
					{copied ? 'Tersalin' : 'Salin kode'}
				</Button>
			</div>

			<!--
				The receipt. The citizen was reading these four rows a moment
				before submitting, and the confirmation is the copy they keep —
				screenshotted, or shown at the counter. Repeating the values here
				is the only thing on the page that answers "what did I book?",
				and dropping them at exactly the moment they stop being editable
				would leave a code with no subject.

				Reused rather than re-drawn so the confirmation and the form can
				never disagree about which rows a booking has. The values are the
				ones submitted; the time is the server's stored instant, because
				that is what the facility will work from.
			-->
			<div class="sigap-booking__receipt">
				<BookingSummary
					facility={selectedFacility}
					serviceUnit={selectedServiceUnit}
					appointmentTime={result.appointment_time}
					patientName={patientName}
					{patientPhone}
				/>
			</div>

			<div class="sigap-booking__actions">
				<a class="sigap-booking__cta" style:border-radius={RADIUS.control} href={deepLink}>
					Lanjut ke Check-In
				</a>
				<Button variant="ghost" onClick={reset}>Buat janji lain</Button>
			</div>

			<!--
				P-18: the consent receipt. The booking was only accepted
				because the citizen ticked the v1 consent, so the confirmation
				says what was agreed to and where it can be withdrawn — the
				status page, with the check-in code and the booking phone.
				Withdrawal stops future reminder sends; it does not delete
				this appointment.
			-->
			<p class="sigap-booking__consent-note">
				Persetujuan pemrosesan data (v1) sudah dicatat untuk janji ini. Anda bisa
				menariknya kapan saja dari halaman status janji dengan kode check-in dan nomor
				telepon yang dipakai saat booking.
			</p>

			<!--
				The appointment id used to be surfaced here behind a
				collapsible technical-details disclosure, because the check-in
				form demanded it. Check-in is code-only now (P-02): the
				6-character code in the block above is the only thing a citizen
				needs, on this device or any other, so the UUID is no longer
				shown — or asked for — anywhere on this page.
			-->

			<!--
				Its own live region: the copy confirmation appears out of band and
				must be announced, since it is the only feedback that action gives.
			-->
			<p class="sigap-booking__copy-hint" role="status" aria-live="polite">{copyHint}</p>
		</section>
	{:else}
		<!-- ============================= FORM ============================= -->
		<BookingStepper current={step} onRevisit={revisitStep} />

		<div class="sigap-booking__layout">
			<form class="sigap-booking__form" novalidate on:submit|preventDefault={submit}>
				<!--
					Form-level failure. role="alert" so it is announced, and it
					repeats the server's own message rather than replacing it — the
					backend writes specific, actionable text per status, and
					paraphrasing it is strictly worse than showing it.

					tabindex="-1" exists so `submit()` can move focus here. The
					banner stays at the top of the form rather than being moved
					next to the button: in document order a screen reader reaches
					it before the fields it is about, which is the order the
					message makes sense in.
				-->
				{#if submitFailure}
					<div
						class="sigap-booking__failure"
						id="sigap-booking-failure"
						role="alert"
						tabindex="-1"
					>
						<span class="sigap-booking__failure-icon" aria-hidden="true">
							<Icon icon={AlertTriangle} size={18} />
						</span>
						<p class="sigap-booking__failure-text">{failureMessage}</p>
					</div>
				{/if}

				<!-- STEP 1: Fasilitas -->
				<fieldset class="sigap-booking__step" class:sigap-booking__step--active={step === 1}>
					<legend class="sigap-booking__step-title">1. Fasilitas</legend>

					<Field
						id="sigap-booking-facility_id"
						label="Fasilitas"
						required
						error={fieldErrors.facility_id ?? ''}
					>
						<Select
							id="sigap-booking-facility_id"
							bind:value={facilityId}
							options={facilityOptions}
							placeholder="Pilih fasilitas..."
							describedBy={describedByFor('facility_id', fieldErrors.facility_id)}
							invalid={Boolean(fieldErrors.facility_id)}
							required
							on:change={onFacilityChanged}
						/>
					</Field>
				</fieldset>

				<!-- STEP 2: Layanan -->
				<fieldset
					class="sigap-booking__step"
					class:sigap-booking__step--active={step === 2}
					disabled={!facilityId}
				>
					<legend class="sigap-booking__step-title">2. Layanan</legend>

					<Field
						id="sigap-booking-service_unit_id"
						label="Layanan"
						required
						error={fieldErrors.service_unit_id ?? ''}
						helper={!facilityId ? 'Pilih fasilitas terlebih dahulu.' : ''}
					>
						<Select
						id="sigap-booking-service_unit_id"
						bind:value={serviceUnitId}
						options={serviceOptions}
						placeholder="Pilih layanan..."
						describedBy={describedByFor('service_unit_id', fieldErrors.service_unit_id)}
						invalid={Boolean(fieldErrors.service_unit_id)}
						required
						disabled={!facilityId}
					/>
				</Field>
			</fieldset>

			<!-- STEP 3: Waktu + data -->
			<fieldset
				class="sigap-booking__step"
				class:sigap-booking__step--active={step === 3}
				disabled={!validServiceUnitId}
			>
				<legend class="sigap-booking__step-title">3. Waktu + data</legend>

				<!--
					The date first: there is no slot list without one. `min` is
					today in the device's local zone — the server refuses past
					dates with 400 as well, so a hand-edited value cannot
					sneak a past day through.
				-->
				<Field
					id="sigap-booking-slot_date"
					label="Tanggal kunjungan"
					required
					error={fieldErrors.slot_date ?? ''}
					helper="Pilih tanggal, lalu pilih jam yang tersedia."
				>
					<input
						id="sigap-booking-slot_date"
						class="sigap-booking__control"
						type="date"
						min={minSlotDate}
						required
						aria-invalid={fieldErrors.slot_date ? 'true' : 'false'}
						aria-describedby={describedByFor('slot_date', fieldErrors.slot_date) ||
							undefined}
						bind:value={slotDate}
						on:change={onSlotDateChanged}
					/>
				</Field>

				<!--
					The slot list. A radio group, not buttons: the choice is a
					single value in a form, it must be keyboard-operable and
					announced as a group, and a full slot is a disabled radio
					rather than a missing one — a citizen who sees "Penuh"
					knows the slot exists and is taken, instead of wondering
					whether the list failed to load.
				-->
				{#if validServiceUnitId && slotDate}
					{#if slotsState === 'loading'}
						<div class="sigap-booking__loading" role="status" aria-busy="true" aria-live="polite">
							<p class="sigap-booking__loading-text">Memuat jadwal...</p>
						</div>
					{:else if slotsState === 'error' && slotsError}
						<div class="sigap-booking__slots-error">
							<ErrorState
								error={slotsError}
								{hasSession}
								onRetry={() => loadSchedules(facilityId, validServiceUnitId, slotDate)}
								retryLabel="Muat ulang"
							/>
						</div>
					{:else if slotsState === 'ready' && slots.length === 0}
						<!--
							A closed day (P-03, Q2): no schedule rows exist for
							this unit on this date, so the service is closed —
							stated plainly, with the way out (another date)
							rather than a form that can only fail.
						-->
						<div class="sigap-booking__closed" role="status">
							<p class="sigap-booking__closed-title">Tidak ada jadwal pada tanggal ini</p>
							<p class="sigap-booking__closed-text">
								Layanan tutup pada tanggal tersebut. Pilih tanggal lain untuk melihat
								jam yang tersedia.
							</p>
						</div>
						<!--
							The slot fieldset does not exist on a closed day, so
							a submit here has nowhere else to report the missing
							slot — the message renders under the closed-day note
							instead.
						-->
						{#if fieldErrors.slot}
							<p class="sigap-booking__slot-error" id="sigap-booking-slot-error" role="alert">
								{fieldErrors.slot}
							</p>
						{/if}
					{:else if slotsState === 'ready'}
						<fieldset
							id="sigap-booking-slot"
							class="sigap-booking__slots"
							tabindex="-1"
						>
							<legend class="sigap-booking__slots-title">Jam kunjungan</legend>
							{#each slots as slot (slot.schedule_id + slot.start_time)}
								<label
									class="sigap-booking__slot"
									class:sigap-booking__slot--selected={selectedScheduleId ===
										slot.schedule_id && selectedSlotStart === slot.start_time}
									class:sigap-booking__slot--full={!slot.available}
								>
									<input
										type="radio"
										name="sigap-booking-slot"
										value={slot.schedule_id}
										checked={selectedScheduleId === slot.schedule_id &&
											selectedSlotStart === slot.start_time}
										disabled={!slot.available}
										on:change={() => selectSlot(slot)}
									/>
									<span class="sigap-booking__slot-time"
										>{formatClock(slot.start_time)}–{formatClock(slot.end_time)}</span
									>
									<span class="sigap-booking__slot-left">
										{slot.available ? `tersisa ${slot.remaining}` : 'Penuh'}
									</span>
								</label>
							{/each}
							{#if fieldErrors.slot}
								<p class="sigap-booking__slot-error" id="sigap-booking-slot-error" role="alert">
									{fieldErrors.slot}
								</p>
							{/if}
						</fieldset>
					{/if}
				{/if}

				<Field
					id="sigap-booking-patient_display_name"
					label="Nama pasien"
					required
					error={fieldErrors.patient_display_name ?? ''}
				>
					<Input
						id="sigap-booking-patient_display_name"
						autocomplete="name"
						bind:value={patientName}
						describedBy={describedByFor(
							'patient_display_name',
							fieldErrors.patient_display_name
						)}
						invalid={Boolean(fieldErrors.patient_display_name)}
						required
					/>
				</Field>

				<Field
					id="sigap-booking-patient_phone"
					label="Nomor telepon"
					required
					error={fieldErrors.patient_phone ?? ''}
					helper="10-15 digit angka."
				>
					<Input
						id="sigap-booking-patient_phone"
						type="tel"
						autocomplete="tel"
						inputmode="tel"
						bind:value={patientPhone}
						describedBy={describedByFor('patient_phone', fieldErrors.patient_phone)}
						invalid={Boolean(fieldErrors.patient_phone)}
						required
					/>
				</Field>

				<Field id="sigap-booking-notes" label="Catatan" optional>
					<Textarea id="sigap-booking-notes" rows={2} bind:value={notes} />
				</Field>

				<!--
					P-18: explicit booking consent (text version "v1",
					design/patient-identity-consent.md §6). The checkbox is
					the consent: without it the server answers 400 and
					creates nothing, and no consent row is written. The text
					is the exact v1 wording — the ledger stores only the
					version, so the wording the citizen saw must not drift
					from the document.
				-->
				<div class="sigap-booking__consent">
					<label class="sigap-booking__consent-label" for="sigap-booking-consent">
						<input
							id="sigap-booking-consent"
							type="checkbox"
							bind:checked={consentGiven}
							aria-invalid={fieldErrors.consent ? 'true' : 'false'}
							aria-describedby={fieldErrors.consent
								? 'sigap-booking-consent-error'
								: 'sigap-booking-consent-helper'}
						/>
						<span>
							Dengan mencentang ini, saya setuju data nama dan nomor telepon saya dipakai
							untuk membuat janji temu ini, mengatur antrean, dan mengirim pengingat
							kunjungan. Saya bisa menarik persetujuan ini kapan saja dari halaman status
							janji — penarikan hanya menghentikan pengiriman selanjutnya, bukan menghapus
							janji yang sudah dibuat.
						</span>
					</label>
					<p id="sigap-booking-consent-helper" class="sigap-booking__consent-helper">
						Persetujuan ini dicatat (versi v1) dan bisa ditarik kapan saja.
					</p>
					{#if fieldErrors.consent}
						<p
							id="sigap-booking-consent-error"
							class="sigap-booking__consent-error"
							role="alert"
						>
							{fieldErrors.consent}
						</p>
					{/if}
				</div>
			</fieldset>

				<div class="sigap-booking__submit">
					<Button type="submit" disabled={submitting}>
						{submitting ? 'Menyimpan...' : submitLabel}
					</Button>
				</div>
			</form>

			<div class="sigap-booking__aside">
				{#if bookingReady}
					<BookingSummary
						facility={selectedFacility}
						serviceUnit={selectedServiceUnit}
						{appointmentTime}
						{patientName}
						{patientPhone}
					/>
				{:else}
					<!--
						During the first two steps there is nothing to summarise, so
						a full receipt of four "not chosen" rows would be a large
						empty card. A single progress note says the same thing with
						none of the noise, and the real summary takes its place as
						soon as a facility and a service exist. The confirmation
						keeps its own summary as the receipt; this applies to the
						form only.
					-->
					<div class="sigap-booking__aside-note" role="status">
						<p class="sigap-booking__aside-note-text">
							Ringkasan janji temu akan tampil di sini setelah Anda memilih fasilitas
							dan layanan.
						</p>
					</div>
				{/if}
			</div>
		</div>
	{/if}
</div>

<style>
	/*
		Layout comes from `.sigap-page`. The booking frame is the one citizen
		page the Pen draws as a two-column split across the full 1344px content
		column, so the page is not capped — the `__layout` rule below is what
		decides when the aside moves beside the form.
	*/

	/*
		Note there is no `.sigap-booking__section` rule. The sections are direct
		children of `.sigap-page`, which already puts `--sigap-page-gap` between
		them; a margin here would stack on that gap and give this page a rhythm
		no other page has.

		A loading region is not a control, so its outline is the decorative
		hairline and the sunken ground does the work of separating it. Wiring
		`--sigap-border` here would draw a 4.16:1 box around a non-interactive
		message.
	*/
	.sigap-booking__loading {
		padding: var(--sigap-space-4);
		background-color: var(--sigap-surface-sunken);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-booking__loading-text {
		margin: 0;
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
	}

	/*
		Two columns on desktop, one on mobile. The breakpoint is 1024px because
		that is where the summary stops being something below the fold and
		starts being usable beside the form; below it, stacking is what lets a
		citizen see the summary change immediately after editing a field.
	*/
	.sigap-booking__layout {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	@media (min-width: 1024px) {
		.sigap-booking__layout {
			flex-direction: row;
			align-items: flex-start;
		}

		.sigap-booking__form {
			flex: 1 1 auto;
			min-width: 0;
		}

		/*
			320px keeps the summary readable beside a form that still has room
			for a two-field row at 1024px.

			The sticky offset clears the masthead, which is itself sticky at
			`top: 0` and 56px tall. Without the offset the summary slides under
			the masthead and its heading disappears behind the brand as the page
			scrolls.
		*/
		.sigap-booking__aside {
			position: sticky;
			top: calc(56px + var(--sigap-space-4));
			width: 320px;
			flex: none;
		}
	}

	.sigap-booking__form {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
		min-width: 0;
	}

	/*
		Only the active step is displayed. Hiding the others makes the form feel
		like three pages, and it keeps the citizen from seeing fields they cannot
		use yet — a service list that is empty because no facility is chosen
		reads as an error rather than as "not yet".

		The step is a section, not a control: its outline is the decorative
		hairline, and the controls inside it (the primitives) keep their own
		`--sigap-border` boundaries.
	*/
	.sigap-booking__step {
		display: none;
		margin: 0;
		padding: var(--sigap-space-4);
		border: 1px solid var(--sigap-border-subtle);
		background-color: var(--sigap-surface);
	}

	.sigap-booking__step--active {
		display: block;
	}

	.sigap-booking__step-title {
		padding: 0;
		margin-bottom: var(--sigap-space-3);
		font-size: var(--sigap-type-subtitle);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-booking__step :global(.sigap-field + .sigap-field) {
		margin-top: var(--sigap-space-4);
	}

	/*
		Only the datetime-local control is styled here. Everything else goes
		through the Input, Select, and Textarea primitives, which already carry
		the citizen 44px height, the focus ring, and the invalid border. One
		bespoke rule for the one control the primitives do not cover, rather
		than a parallel stylesheet that could drift from them.

		The border stays `--sigap-border`: this IS a control boundary, and the
		decorative hairline at 1.28:1 would leave the field with no visible
		edge on white.
	*/
	.sigap-booking__control {
		width: 100%;
		/* Citizen touch floor, matching the primitives. */
		height: var(--sigap-control-citizen);
		padding: 0 var(--sigap-space-3);
		font-family: inherit;
		/*
			16px, not a scale step: below 16px a focused input makes iOS Safari
			zoom the whole page. This matches `.sigap-input--citizen` in the
			shared primitives, which carries the same value for the same reason.
		*/
		font-size: 16px;
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
	}

	.sigap-booking__control:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 1px;
		border-color: var(--sigap-primary);
	}

	.sigap-booking__control[aria-invalid='true'] {
		border-color: var(--sigap-danger);
	}

	/*
		A tone-carrying alert: tone border, tone icon, tone text, tinted ground.
		The tone is the whole point — a server failure stated in body text reads
		as an aside rather than as the reason the submit did nothing.
	*/
	.sigap-booking__failure {
		display: flex;
		align-items: flex-start;
		gap: var(--sigap-space-3);
		padding: var(--sigap-space-3);
		font-size: var(--sigap-type-label);
		color: var(--sigap-danger);
		background-color: var(--sigap-danger-tint);
		border: 1px solid var(--sigap-danger);
	}

	.sigap-booking__failure-icon {
		display: flex;
		flex: none;
	}

	.sigap-booking__failure-text {
		margin: 0;
	}

	/*
		The early-step stand-in for the summary. It is a note, not a receipt, so
		it keeps the measure and outline of a caption block rather than
		repeating the summary's full hairline card. Sunken ground reads as
		"nothing chosen yet" without implying anything is wrong.
	*/
	.sigap-booking__aside-note {
		padding: var(--sigap-space-3) var(--sigap-space-4);
		background-color: var(--sigap-surface-sunken);
		border: 1px solid var(--sigap-border-subtle);
		border-radius: var(--sigap-radius-panel);
	}

	.sigap-booking__aside-note-text {
		margin: 0;
		font-size: var(--sigap-type-caption);
		line-height: 1.5;
		color: var(--sigap-muted);
	}

	.sigap-booking__submit {
		display: flex;
		justify-content: flex-end;
	}

	.sigap-booking__confirmation {
		margin-top: var(--sigap-space-4);
		padding: var(--sigap-space-4);
		background-color: var(--sigap-surface);
		/*
			The section receives focus when the booking succeeds, and the browser
			scrolls a focused element into view. The masthead is sticky and 56px
			tall, so without this the page scrolls the h1 up underneath it and
			the confirmation's own heading is clipped — the citizen's first
			glimpse of "Janji temu berhasil" is a sliced-off word.
		*/
		scroll-margin-top: 72px;
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-booking__confirm-head {
		display: flex;
		align-items: flex-start;
		gap: var(--sigap-space-3);
	}

	/*
		The confirmation mark, drawn as a badge: 1px tone border, tone glyph,
		tinted ground. Never filled, and never colour alone — the heading beside
		it carries the same meaning in words.
	*/
	.sigap-booking__confirm-icon {
		display: flex;
		align-items: center;
		justify-content: center;
		width: 40px;
		height: 40px;
		flex: none;
		color: var(--sigap-primary);
		background-color: var(--sigap-primary-tint);
		border: 1px solid var(--sigap-primary);
		border-radius: var(--sigap-radius-control);
	}

	.sigap-booking__confirm-sub {
		margin: var(--sigap-space-1) 0 0;
		font-size: var(--sigap-type-label);
		color: var(--sigap-muted);
	}

	/*
		The code box frames a value; it is not itself operable, so its outline is
		the decorative hairline and the tinted ground carries the emphasis. The
		monospace code inside is what the citizen has to read, not the box.
	*/
	.sigap-booking__code-block {
		margin-top: var(--sigap-space-4);
		padding: var(--sigap-space-4);
		text-align: center;
		background-color: var(--sigap-primary-tint);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-booking__code-label {
		margin: 0 0 var(--sigap-space-1);
		font-size: var(--sigap-type-caption);
		font-weight: 500;
		color: var(--sigap-muted);
	}

	/*
		The code is the one thing the citizen must write down, so it is the
		largest text on the page. `.sigap-identifier` supplies the monospace
		stack and tabular figures — the code is compared character by character,
		so it must not be re-typeset with a second font stack here.
	*/
	.sigap-booking__code {
		margin: 0 0 var(--sigap-space-3);
		font-size: 36px;
		font-weight: 700;
		color: var(--sigap-primary-strong);
		/* Selectable by design; see the note in the markup. */
		user-select: all;
		overflow-wrap: anywhere;
	}

	/*
		Spacing only. The summary brings its own hairline and surface, and that
		is deliberate: the receipt is a distinct block inside the confirmation,
		not a continuation of the code box above it.
	*/
	.sigap-booking__receipt {
		margin-top: var(--sigap-space-4);
	}

	.sigap-booking__actions {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--sigap-space-3);
		margin-top: var(--sigap-space-4);
	}

	.sigap-booking__cta {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: var(--sigap-control-citizen);
		padding: 0 var(--sigap-space-4);
		font-size: var(--sigap-type-body);
		font-weight: 500;
		color: var(--sigap-on-primary);
		background-color: var(--sigap-primary);
		text-decoration: none;
	}

	.sigap-booking__cta:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-booking__copy-hint {
		margin: var(--sigap-space-2) 0 0;
		font-size: var(--sigap-type-caption);
		color: var(--sigap-muted);
		min-height: 16px;
	}

	/*
		Slots are radio chips in a grid: one value, keyboard-operable, and a
		full slot stays visible as a disabled chip rather than vanishing. The
		selected chip carries the tone border + tint, the same way the
		confirmation icon does — never colour alone, the "tersisa N" text
		beside the time states the same fact in words.
	*/
	.sigap-booking__slots {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(148px, 1fr));
		gap: var(--sigap-space-2);
		margin: var(--sigap-space-4) 0 0;
		padding: 0;
		border: 0;
	}

	.sigap-booking__slots-title {
		padding: 0;
		margin-bottom: var(--sigap-space-2);
		font-size: var(--sigap-type-label);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-booking__slot {
		display: flex;
		align-items: center;
		gap: var(--sigap-space-2);
		padding: var(--sigap-space-2) var(--sigap-space-3);
		/* Citizen touch floor, matching the primitives. */
		min-height: var(--sigap-control-citizen);
		font-size: var(--sigap-type-label);
		color: var(--sigap-foreground);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border);
		border-radius: var(--sigap-radius-control);
		cursor: pointer;
	}

	.sigap-booking__slot:focus-within {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 1px;
	}

	.sigap-booking__slot--selected {
		color: var(--sigap-primary-strong);
		background-color: var(--sigap-primary-tint);
		border-color: var(--sigap-primary);
	}

	.sigap-booking__slot--full {
		color: var(--sigap-muted);
		background-color: var(--sigap-surface-sunken);
		cursor: not-allowed;
	}

	.sigap-booking__slot-time {
		font-weight: 600;
		white-space: nowrap;
	}

	.sigap-booking__slot-left {
		margin-left: auto;
		font-size: var(--sigap-type-caption);
		white-space: nowrap;
	}

	.sigap-booking__slot-error {
		grid-column: 1 / -1;
		margin: 0;
		font-size: var(--sigap-type-label);
		color: var(--sigap-danger);
	}

	.sigap-booking__slots-error {
		margin-top: var(--sigap-space-4);
	}

	/*
		A closed day is an operational state, not a citizen error — the same
		distinction the empty catalog draws. Sunken ground and a plain
		statement, with the way out (another date) in the text.
	*/
	.sigap-booking__closed {
		margin-top: var(--sigap-space-4);
		padding: var(--sigap-space-3) var(--sigap-space-4);
		background-color: var(--sigap-surface-sunken);
		border: 1px solid var(--sigap-border-subtle);
		border-radius: var(--sigap-radius-panel);
	}

	.sigap-booking__closed-title {
		margin: 0 0 var(--sigap-space-1);
		font-size: var(--sigap-type-label);
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-booking__closed-text {
		margin: 0;
		font-size: var(--sigap-type-caption);
		line-height: 1.5;
		color: var(--sigap-muted);
	}
</style>
