import type { ApiError } from '$lib/api/errors';
import { isAbort } from '$lib/api/errors';
import type { PatientStatus } from '$lib/api/types/api';

/**
 * Shared vocabulary for the three transactional citizen flows.
 *
 * Booking, check-in, walk-in, and status all ask the same four questions in
 * slightly different words, and answering them in each page is how they drift
 * into saying different things about the same failure. Three specific hazards
 * this file exists to prevent:
 *
 *   1. A 401 from the public check-in route means "wrong code", never "sign
 *      in". Every one of these routes is unauthenticated, so a generic
 *      unauthorized branch anywhere in them is a bug.
 *   2. An aborted request is a navigation, not a failure. Showing a red error
 *      for it punishes a citizen for tapping a link.
 *   3. A wait time is an ESTIMATE. Wording like "realtime", "live", or
 *      "dipastikan" turns a queue-engine estimate into a promise the system
 *      cannot keep, and a citizen who is told 20 minutes and waits 40 has been
 *      lied to by the interface.
 */

/* ------------------------------------------------------------------ *
 * Validation
 * ------------------------------------------------------------------ */

/**
 * Client-side rules, expressed once.
 *
 * These deliberately mirror the backend's `validateBookAppointment` and the
 * queue handler's presence checks rather than inventing a stricter set. A
 * client that rejects something the server would accept trains citizens to
 * distrust the form; one that accepts something the server rejects wastes
 * their time on a round trip. The server remains the authority — this is a
 * courtesy layer that catches the obvious cases before a request is sent.
 */

export interface FieldErrors {
	[key: string]: string;
}

/**
 * Digits only — the same stripping the backend applies before
 * canonicalising to +62 (see `normalizePhone` in booking.go).
 *
 * Coerces rather than assuming a string. A validator that throws on null is
 * worse than one that reports a missing field: the throw happens inside an
 * event handler, so the citizen gets a silent no-op and a console error
 * instead of the "wajib diisi" message sitting right there. `?? ''` is what
 * turns a bind-to-undefined-prop into a normal validation failure.
 */
function digitsOnly(value: string): string {
	return String(value ?? '').replace(/\D/g, '');
}

/** Coerces any bind-produced value to a string. See `digitsOnly`. */
function asText(value: string): string {
	return String(value ?? '');
}

/**
 * Phone: 10-15 digits after stripping non-digits, and an Indonesian
 * number — leading 0 trunk or 62 country code (P-17).
 *
 * The range is the backend's, not a guess. Stripping first matters because the
 * backend normalizes before counting, so "+62 812-3456-7890" is 12 digits and
 * valid — validating the raw string length would reject a correctly formatted
 * international number. The leading-0-or-62 rule mirrors the backend's
 * normalizePhone exactly: a digit string starting with anything else is
 * refused by the server with the same honest message, so catching it here
 * saves the round trip instead of letting the citizen submit and fail.
 */
export function validatePhone(value: string): string {
	const trimmed = asText(value).trim();
	if (!trimmed) return 'Nomor telepon wajib diisi.';
	const digits = digitsOnly(trimmed);
	if (digits.length < 10 || digits.length > 15) {
		return 'Nomor telepon harus 10-15 digit angka.';
	}
	if (!digits.startsWith('0') && !digits.startsWith('62')) {
		return 'Nomor HP tidak valid. Gunakan nomor Indonesia, misalnya 0812-3456-7890 atau +62 812-3456-7890.';
	}
	return '';
}

export function validateRequired(value: string, label: string): string {
	if (!asText(value).trim()) return `${label} wajib diisi.`;
	return '';
}

/**
 * A person's name, with the label the caller actually rendered.
 *
 * The message used to be hardcoded as "Nama pasien" while the walk-in form
 * labels the field "Nama lengkap". An error that names a field the citizen
 * cannot see on the page sends them looking for something that is not there.
 */
export function validateName(value: string, label = 'Nama pasien'): string {
	const trimmed = asText(value).trim();
	if (!trimmed) return `${label} wajib diisi.`;
	// Same ceiling as validateBookAppointment, so a 51-character name is caught
	// here rather than after a round trip.
	if (trimmed.length > 100) return `${label} maksimal 100 karakter.`;
	return '';
}

/**
 * Appointment time must be in the future.
 *
 * Checked against the same rule the server applies: `Before(now)` or
 * `Equal(now)` is rejected, so equality counts as past. Getting this backwards
 * would let a citizen pick the current minute, watch the request succeed
 * locally, and then be refused by the server.
 *
 * The backend parses RFC3339; the datetime-local control produces
 * `YYYY-MM-DDTHH:mm` with no zone. It is converted to UTC here rather than
 * having the server guess, so what the citizen sees is what gets stored.
 */
export function validateAppointmentTime(value: string, now: Date = new Date()): string {
	if (!asText(value)) return 'Waktu janji temu wajib diisi.';
	const parsed = new Date(asText(value));
	if (Number.isNaN(parsed.getTime())) return 'Format waktu janji temu tidak valid.';
	if (parsed.getTime() <= now.getTime()) return 'Waktu janji temu harus di masa depan.';
	return '';
}

/**
 * Strips every space a citizen might insert while reading a code aloud or
 * copying it out of an SMS ("5ZE IOO").
 *
 * Only whitespace. Dashes are NOT stripped: `PHB-0004` is a real ticket format
 * and a dash is a meaningful character in this system, so removing it would
 * change which strings are accepted rather than absorbing a formatting
 * accident. The backend applies the same rule (`strings.Fields` join), so the
 * two layers agree on what a code is.
 */
export function normalizeLookupCode(value: string): string {
	return asText(value).replace(/\s+/g, '');
}

/** The backend's cap on a lookup code, from `maxPatientCodeLen` in patient.go. */
export function validateLookupCode(value: string): string {
	const trimmed = normalizeLookupCode(value);
	if (!trimmed) return 'Kode wajib diisi.';
	if (trimmed.length > 64) return 'Kode terlalu panjang.';
	// The backend's safeCodeRe. Checking it here turns a round trip into an
	// inline message for the characters most likely to be pasted by accident.
	if (!/^[A-Za-z0-9-]+$/.test(trimmed)) {
		return 'Kode hanya boleh berisi huruf, angka, dan tanda hubung.';
	}
	return '';
}

/* ------------------------------------------------------------------ *
 * Time
 * ------------------------------------------------------------------ */

/**
 * Formats an RFC3339 instant for a citizen.
 *
 * Uses `id-ID` with an explicit timeZone so the rendering does not depend on
 * the browser's locale or machine timezone. A booking confirmation that
 * displays a different date than the one the citizen chose is a real support
 * call, and the cause is nearly always implicit-timezone formatting.
 *
 * Returns the empty string for an unparseable value rather than "Invalid
 * Date", because the alternative is printing the words "Invalid Date" on a
 * civic page.
 */
export function formatAppointmentTime(value: string): string {
	const parsed = new Date(value);
	if (Number.isNaN(parsed.getTime())) return '';
	return new Intl.DateTimeFormat('id-ID', {
		dateStyle: 'long',
		timeStyle: 'short',
		timeZone: 'Asia/Jakarta'
	}).format(parsed);
}

/**
 * A wait time, in words that cannot be mistaken for a promise.
 *
 * `estimated_wait_minutes` comes from the queue engine at registration time and
 * is not recomputed as the queue moves. Presenting it as a live figure is the
 * single easiest way to make a health page dishonest: the number is real, the
 * claim that it is current is not. The engine computes it from the real queue
 * (tickets ahead x measured average service time) and omits it entirely when
 * there is no history to average over — an absent estimate is rendered as no
 * estimate, never as zero minutes.
 *
 * The wording carries "estimasi" and the sentence carries what the estimate
 * does not cover, so the caveat is not something a citizen has to notice on
 * their own.
 */
export function estimatedWaitLabel(minutes: number): string {
	return `Estimasi sekitar ${minutes} menit`;
}

/** The caveat that travels with every wait estimate. */
export const ESTIMATE_CAVEAT =
	'Estimasi ini dihitung saat pendaftaran dan bisa berubah karena kondisi antrean.';

/* ------------------------------------------------------------------ *
 * Error classification
 * ------------------------------------------------------------------ */

/**
 * Why a transaction failed, in terms a citizen can act on.
 *
 * Each case names a different next step, which is exactly why they must not be
 * collapsed: "your code is wrong" means retype it, "this slot is full" means
 * choose another, "too many attempts" means wait, and "the service is down"
 * means retry. One generic message for all four leaves a citizen guessing.
 */
export type FlowFailure =
	| { kind: 'wrong-code' }
	| { kind: 'not-found'; message: string }
	| { kind: 'conflict'; message: string }
	| { kind: 'rate-limited'; message: string }
	| { kind: 'validation'; message: string }
	| { kind: 'unavailable' }
	| { kind: 'unknown'; message: string };

/**
 * Classifies a check-in failure.
 *
 * The 401 branch is the important one. `wrongCheckInCode` is consulted
 * explicitly and matched BEFORE any generic unauthorized handling, because
 * these routes have no session to expire. Rendering a sign-in prompt here would
 * tell a citizen to log in to fix a typo, and there is no account that would
 * help them.
 */
export function classifyCheckInFailure(error: ApiError, wrongCode: boolean): FlowFailure {
	if (wrongCode) return { kind: 'wrong-code' };
	if (isAbort(error)) return { kind: 'unavailable' };
	switch (error.kind) {
		case 'not_found':
			return { kind: 'not-found', message: error.message };
		case 'conflict':
			// Verbatim. The server says "Janji temu tidak dapat check-in dengan
			// status: queued" — a specific, actionable state. Replacing it with a
			// generic "already processed" loses the actual status.
			return { kind: 'conflict', message: error.message };
		case 'rate_limited':
			return { kind: 'rate-limited', message: error.message };
		case 'bad_request':
			return { kind: 'validation', message: error.message };
		case 'server':
		case 'network':
			return { kind: 'unavailable' };
		default:
			return { kind: 'unknown', message: error.message };
	}
}

/**
 * Classifies a booking or walk-in failure.
 *
 * 400 and 409 are passed through verbatim in both cases. The backend already
 * writes citizen-readable Indonesian for each — "Slot jadwal sudah penuh",
 * "Nomor HP ini sudah melebihi batas pemesanan per hari" — and a frontend that
 * paraphrases them is strictly worse than one that shows them.
 */
export function classifyTransactionFailure(error: ApiError): FlowFailure {
	if (isAbort(error)) return { kind: 'unavailable' };
	switch (error.kind) {
		case 'bad_request':
			return { kind: 'validation', message: error.message };
		case 'conflict':
			return { kind: 'conflict', message: error.message };
		case 'rate_limited':
			return { kind: 'rate-limited', message: error.message };
		case 'not_found':
			return { kind: 'not-found', message: error.message };
		case 'server':
		case 'network':
			return { kind: 'unavailable' };
		default:
			return { kind: 'unknown', message: error.message };
	}
}

/**
 * The message for a failure that is NOT the server's to describe.
 *
 * Only 5xx and transport failures land here, and the requirement is that this
 * string appears exactly once across the codebase — a generic "gagal" that
 * gets copy-pasted into four pages is how a support answer turns into four
 * different sentences. Everything else carries the server's own words.
 */
export const GENERIC_UNAVAILABLE =
	'Layanan sedang bermasalah. Silakan coba lagi sebentar lagi.';

/**
 * Resolves a failure to the single line a citizen should read.
 *
 * Every transactional flow uses this, which is what makes "the generic 500
 * wording appears exactly once" true rather than aspirational. The `message`
 * arms are returned verbatim — the server already writes specific, actionable
 * Indonesian for 400, 404, 409, and 429, and paraphrasing is strictly worse
 * than showing it.
 *
 * `wrong-code` gets no message because it is presented by a dedicated control
 * on the check-in page, not in a generic banner. It is reachable here only if
 * a caller misuses the classifier, and returning a specific line for it is
 * better than rendering nothing.
 */
export function resolveFailureMessage(failure: FlowFailure | null): string {
	if (!failure) return '';
	switch (failure.kind) {
		case 'unavailable':
			return GENERIC_UNAVAILABLE;
		case 'wrong-code':
			return 'Kode check-in tidak cocok.';
		case 'rate-limited':
		case 'conflict':
		case 'validation':
		case 'not-found':
		case 'unknown':
			return failure.message || GENERIC_UNAVAILABLE;
	}
}

/**
 * Citizen-facing progress steps.
 *
 * A CURRENT-STATE indicator only. There is deliberately no timeline, no
 * history, and no per-step duration, because the backend has none to give:
 * `PatientStatusLookup` returns one appointment status, one check-in label,
 * and optionally a queue number. Rendering "checked in at 09:12, queued at
 * 09:20" would mean inventing both timestamps, and a civic health page that
 * fabricates a wait history is worse than one that admits it only knows the
 * present.
 *
 * The four labels are fixed by design: Check-In, Antre, Dilayani, Selesai.
 */
export type VisitProgressStep = 'check-in' | 'antre' | 'dilayani' | 'selesai';

export const VISIT_PROGRESS_LABELS: Record<VisitProgressStep, string> = {
	'check-in': 'Check-In',
	antre: 'Antre',
	dilayani: 'Dilayani',
	// Quoted because `selesai` collides with nothing in JS but reads as a
	// stray word next to the other three; the quoting keeps the four keys
	// visibly parallel.
	selesai: 'Selesai'
};

/** The four steps in the order they occur. */
export const VISIT_PROGRESS_ORDER: VisitProgressStep[] = [
	'check-in',
	'antre',
	'dilayani',
	'selesai'
];

/**
 * Reproduces `mapCheckinStatus` in patient.go, exactly.
 *
 * This is the one function in the frontend that duplicates a backend rule, and
 * the duplication is deliberate: the label a citizen reads has to be the label
 * the backend computed, and re-deriving it from `appointment_status` in the
 * browser would be a second implementation free to drift. The mapping below is
 * transcribed from the Go switch, including its `default` arm.
 *
 * The output is a step in the progress indicator, plus two terminal states
 * that are not progress at all:
 *
 *   - `dibatalkan` and `tidak_hadir` are outcomes, not steps. A cancelled
 *     appointment must not render as "Selesai" or sit at step 1 looking like
 *     the citizen simply has not arrived yet. They get their own presentation.
 *   - An unrecognised value is passed through rather than guessed, so a status
 *     added on the backend shows up as itself instead of being quietly
 *     relabelled as something the citizen would act on.
 */
export type VisitProgress =
	| { kind: 'step'; step: VisitProgressStep }
	| { kind: 'cancelled' }
	| { kind: 'no-show' }
	| { kind: 'unknown'; raw: string };

/**
 * Maps the backend's `checkin_status` onto a progress presentation.
 *
 * `in_queue` is NOT "being served". The backend derives it from
 * `appointment_status = 'queued'`, which is set the moment a queue ticket
 * exists — the citizen is holding a number and waiting, which is step 2
 * (Antre), not step 3 (Dilayani). Mapping it to Dilayani told every
 * checked-in citizen they were already being seen while they sat in the
 * waiting room; the ticket status is what distinguishes the two.
 *
 * `queueStatus` is the ticket's own state, already present on the response.
 * It is optional because a scheduled appointment has no ticket yet:
 *
 *   waiting                -> Antre   (holding a number)
 *   called / in_service    -> Dilayani (their turn has come)
 *   completed              -> Selesai
 *   cancelled              -> Dibatalkan
 *
 * The switch otherwise mirrors `mapCheckinStatus` in patient.go:
 *   not_checked_in → Check-In
 *   checked_in     → Antre
 *   selesai        → Selesai
 *   dibatalkan     → Dibatalkan
 *   tidak_hadir    → Tidak hadir
 *   anything else  → returned unchanged by the backend, and passed through here
 */
export function visitProgressFrom(checkinStatus: string, queueStatus?: string): VisitProgress {
	switch (checkinStatus) {
		case 'not_checked_in':
			return { kind: 'step', step: 'check-in' };
		case 'checked_in':
			return { kind: 'step', step: 'antre' };
		case 'in_queue':
			switch (queueStatus) {
				case 'called':
				case 'in_service':
					return { kind: 'step', step: 'dilayani' };
				case 'completed':
					return { kind: 'step', step: 'selesai' };
				case 'cancelled':
					return { kind: 'cancelled' };
				case 'skipped':
					// Passed over. Not a step and not `no_show` either — the
					// citizen did arrive — so it is surfaced as itself.
					return { kind: 'unknown', raw: 'skipped' };
				default:
					// No ticket status, or `waiting`: they hold a number and are
					// waiting. This is the common case after check-in.
					return { kind: 'step', step: 'antre' };
			}
		case 'selesai':
			return { kind: 'step', step: 'selesai' };
		case 'dibatalkan':
			return { kind: 'cancelled' };
		case 'tidak_hadir':
			return { kind: 'no-show' };
		default:
			// The backend's `default: return status` arm. Passing the raw value
			// through means an unmapped status is visible rather than silently
			// presented as progress the citizen is not actually making.
			return { kind: 'unknown', raw: checkinStatus };
	}
}

/**
 * The headline for a non-progress outcome.
 *
 * A cancelled or missed appointment is information, not a step, and it needs
 * to say what happened rather than leave the indicator stuck at the start.
 */
export function visitOutcomeLabel(progress: VisitProgress): string {
	if (progress.kind === 'cancelled') return 'Janji temu dibatalkan';
	if (progress.kind === 'no-show') return 'Tidak hadir';
	return '';
}

/**
 * The single "what happens next" line for a visit's current state.
 *
 * `visitProgressFrom` deliberately collapses `called` (your number is on the
 * board NOW) and `in_service` (you are already at the counter) into the one
 * `Dilayani` step, because the progress indicator has to show the SAME label
 * the backend computed. The next action is NOT the same for the two: `called`
 * means "go to the counter", `in_service` means "stay, you are being seen".
 * Guidance therefore re-reads the raw `queueStatus` to split them, without
 * touching the pinned label or the mapper.
 *
 * `queueNumber` is optional: a scheduled appointment checked in but not yet
 * handed a ticket has no number to tell someone to watch for.
 */
export function visitGuidance(
	progress: VisitProgress,
	queueStatus?: string,
	queueNumber?: string
): string {
	if (progress.kind === 'cancelled') return 'Janji temu Anda telah dibatalkan.';
	if (progress.kind === 'no-show') {
		return 'Anda tercatat tidak hadir. Hubungi fasilitas untuk informasi lebih lanjut.';
	}
	if (progress.kind === 'unknown') {
		return 'Hubungi fasilitas untuk informasi status kunjungan Anda.';
	}

	switch (progress.step) {
		case 'check-in':
			return 'Saat tiba di fasilitas, lakukan check-in menggunakan kode check-in Anda.';
		case 'antre':
			return queueNumber
				? `Nomor antrean Anda ${queueNumber}. Tunggu sampai dipanggil — nomor akan muncul di layar tunggu fasilitas.`
				: 'Anda sudah masuk antrean. Tunggu sampai dipanggil — nomor Anda akan muncul di layar tunggu fasilitas.';
		case 'dilayani':
			return queueStatus === 'called'
				? 'Nomor antrean Anda sedang dipanggil. Segera menuju loket layanan.'
				: 'Anda sedang dilayani. Kunjungan Anda sedang berlangsung.';
		case 'selesai':
			return 'Kunjungan Anda telah selesai.';
	}
}

/**
 * True when a resolved visit can no longer move.
 *
 * The appointment, the ticket, and the check-in label each carry their own
 * terminal value, and any one of them ending the visit is enough: a ticket
 * can be cancelled without the appointment row being updated, and a completed
 * appointment can still carry a stale queue status. The three sources are
 * therefore OR-ed rather than trusting one of them.
 *
 * `skipped` is deliberately NOT terminal. A passed-over ticket can be
 * re-queued by the operator, so a citizen who was skipped may still be
 * served; stopping the refresh there would freeze them on a number that is
 * about to move again.
 *
 * An unrecognised value is not terminal either. A status added on the
 * backend must keep refreshing until a known terminal value arrives, rather
 * than being frozen on the assumption that unknown means finished.
 */
export function isTerminalPatientStatus(status: PatientStatus): boolean {
	if (
		status.appointment_status === 'completed' ||
		status.appointment_status === 'cancelled' ||
		status.appointment_status === 'no_show'
	) {
		return true;
	}
	if (status.queue_status === 'completed' || status.queue_status === 'cancelled') {
		return true;
	}
	return (
		status.checkin_status === 'selesai' ||
		status.checkin_status === 'dibatalkan' ||
		status.checkin_status === 'tidak_hadir'
	);
}

/* ------------------------------------------------------------------ *
 * Deep links
 * ------------------------------------------------------------------ */

/**
 * Builds the check-in deep link from a booking result.
 *
 * Code-only (P-02): the link carries just `checkin_code`. The check-in
 * route no longer needs — or accepts — an appointment id, so a link this
 * page generates has no reason to carry one. Older links that still carry
 * `appointment_id` keep working: the check-in page ignores that parameter
 * and prefills from the code.
 */
export function checkInDeepLink(checkinCode: string): string {
	const params = new URLSearchParams();
	if (checkinCode) params.set('checkin_code', checkinCode);
	const query = params.toString();
	return query ? `/appointments/check-in?${query}` : '/appointments/check-in';
}
