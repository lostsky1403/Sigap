/**
 * SIGAP wire types.
 *
 * These mirror the actual Go JSON responses, including the places where the
 * backend is inconsistent. The irregularities are documented rather than
 * papered over, because a type that "fixes" them would compile cleanly and then
 * misread live data.
 *
 * Sources: apps/api/internal/handler/{admin,booking,catalog,patient,queue}.go,
 * apps/api/internal/notification/types.go, and the map literals in
 * apps/api/cmd/server/main.go.
 */

/**
 * Success envelope. Every handled endpoint answers with this shape via
 * `writeJSON`, which is `json.NewEncoder(...).Encode` — hence the trailing
 * newline the client has to tolerate.
 */
export interface ApiEnvelope<T> {
	success: true;
	data: T;
}

/**
 * Error envelope. Flat: no `data` key at all, only `success` and `error`.
 *
 * Written four separate ways in the backend (writeError, writeAuthzError,
 * DenyByDefault, plus bare status codes), but all handled errors use this pair.
 */
export interface ApiErrorEnvelope {
	success: false;
	error: string;
}

/**
 * The wire type of a list `data` field: it can genuinely be `null`.
 *
 * Most list handlers in the Go API declare `var results []T` and only `append`
 * inside the scan loop, so an authorized request that matches zero rows encodes
 * a nil slice as `null` — see writeJSON, which is
 * `json.NewEncoder(...).Encode` with no nil-to-empty normalization. The
 * fail-closed early return in the same handlers passes a composite literal and
 * therefore does emit `[]`, so both shapes are reachable on the same route.
 *
 * `admin/notifications` is the one exception that always sends `[]`, because
 * its service allocates with `[]T{}` on every path.
 *
 * This type exists so the reality is visible in the signature. Endpoints do not
 * return `NullableList` to callers: they normalize with `asList`, so route code
 * receives a real array and never has to null-check a collection.
 */
export type NullableList<T> = T[] | null;

/** Queue ticket status, per validQueueTransitions. */
export type QueueStatus =
	| 'waiting'
	| 'called'
	| 'in_service'
	| 'completed'
	| 'cancelled'
	| 'skipped';

/** Appointment status, per validAppointmentTransitions. */
export type AppointmentStatus =
	| 'scheduled'
	| 'checked_in'
	| 'queued'
	| 'completed'
	| 'cancelled'
	| 'no_show';

/* ------------------------------------------------------------------ *
 * Public (unauthenticated) catalog
 * ------------------------------------------------------------------ */

/**
 * Facility classification, exactly as it exists on the wire.
 *
 * These are the two values of the database `facility_type` enum, projected
 * verbatim by catalog.go. The type is a union rather than `string` on purpose:
 * a third value cannot be added to the frontend without the compiler
 * complaining, which is the pressure that keeps this list honest against the
 * schema instead of letting it drift.
 *
 * There is deliberately no derivation from `name` or `short_code`. "RS Foo"
 * is not a verified classification, and a citizen filtering on a guess could
 * rule out their own clinic over a naming convention.
 */
export type PublicFacilityType = 'puskesmas' | 'rumah_sakit';

/**
 * The public facility catalog row (P-08).
 *
 * Address, region, and phone are the facility's public contact info — a
 * citizen choosing where to go needs them. Bed counts stay out (see
 * catalog.go): they are operational data, and a stale public bed count
 * reads as a live claim. `latitude`/`longitude` are null when the operator
 * has not set coordinates; `distance_km` is present only when the caller
 * supplied ?lat=&lon=; `today_open`/`today_close` are the WIB "HH:MM"
 * opening window for today, absent when the facility has no schedule today
 * (which the booking flow treats as closed, P-03 Q2).
 *
 * `type` is the one classification field that is public, because a citizen
 * choosing where to go needs to tell a district clinic from a hospital. It is
 * the existing column, added read-only, with no new endpoint and no new query
 * parameter behind it.
 */
export interface PublicFacility {
	id: string;
	name: string;
	short_code: string;
	type: PublicFacilityType;
	is_active: boolean;
	address: string;
	kecamatan: string;
	kabupaten_kota: string;
	provinsi: string;
	phone: string;
	latitude: number | null;
	longitude: number | null;
	distance_km?: number;
	today_open?: string;
	today_close?: string;
}

/**
 * One active service unit on the facility detail page, with today's
 * opening window for that unit. No practitioner name: the practitioner
 * catalog (P-12) does not exist yet, and hours are per unit (P-03 Q3).
 */
export interface PublicFacilityServiceUnit {
	id: string;
	name: string;
	code: string;
	description: string;
	today_open?: string;
	today_close?: string;
}

/** The /faskes/[id] payload: the public facility fields plus its units. */
export interface PublicFacilityDetail extends PublicFacility {
	service_units: PublicFacilityServiceUnit[];
}

export interface PublicServiceUnit {
	id: string;
	facility_id: string;
	name: string;
	code: string;
	is_active: boolean;
}

/**
 * One bookable slot on a WIB service day (P-03).
 *
 * The wire shape is the Go `publicSlot`: wall-clock "HH:MM" in WIB, the
 * summed capacity of the schedule rows merged into this window, how many
 * are already booked, and the one `schedule_id` the client submits — the
 * first row (ordered by start_time, id) that still has room. `schedule_id`
 * is "" when no row has room, which is exactly when `available` is false.
 * A slot carries no practitioner name: the practitioner catalog (P-12) does
 * not exist yet, and when it lands the name is an additive label on this
 * same slot identity (unit + start + length).
 */
export interface PublicScheduleSlot {
	start_time: string;
	end_time: string;
	capacity: number;
	booked: number;
	remaining: number;
	available: boolean;
	schedule_id: string;
}

/**
 * Slot availability for one facility + service unit on one WIB service day.
 *
 * `slots` is an empty array when the service is closed that day (Q2,
 * fail-closed) — an empty array is the answer, not an error, and the page
 * shows the closed-day message from it.
 */
export interface PublicAvailability {
	facility_id: string;
	service_unit_id: string;
	date: string;
	slots: PublicScheduleSlot[];
}

/* ------------------------------------------------------------------ *
 * Patient portal (unauthenticated, code-keyed)
 * ------------------------------------------------------------------ */

/**
 * The three queue fields are `omitempty` pointers in Go, so they are OMITTED
 * entirely when the LEFT JOIN found no ticket. They are optional here, not
 * nullable, because `undefined` and `null` are different states on the wire.
 */
export interface PatientStatus {
	/**
	 * Always `checkin_code`. The endpoint resolves check-in codes only — the
	 * formatted-number strategy was removed to close the enumeration vector — so
	 * the union this once carried had a second arm the server could not reach.
	 */
	found_by: 'checkin_code';
	facility_name: string;
	/**
	 * What the citizen is here for — public service-catalog data (e.g.
	 * "Poli Umum"), never patient data. Omitted by the backend when absent.
	 */
	service_unit_name?: string;
	appointment_status: AppointmentStatus;
	/**
	 * The backend deliberately does NOT return the visit time on this code-only
	 * public endpoint: exposing it enables correlation attacks (attendance /
	 * facility-visit patterns) and is PHI-adjacent. Do not re-add it here.
	 */
	/** Derived label, not the raw status: e.g. "not_checked_in", "in_queue". */
	checkin_status: string;
	queue_number?: number;
	queue_status?: QueueStatus;
	queue_formatted_number?: string;
}

/* ------------------------------------------------------------------ *
 * Patient portal (authenticated, account-scoped)
 * ------------------------------------------------------------------ */

/**
 * One appointment in the signed-in citizen's own list.
 *
 * Scoped server-side to the authenticated account: the client sends no
 * identifier and no check-in code, and the rows returned are exactly the ones
 * the account owns. `appointment_time` is the one timing field this surface
 * does expose — it is the citizen's own visit, not a correlation target — so
 * it stays RFC3339 text on the wire, as Go marshals it.
 */
export interface MyAppointment {
	id: string;
	checkin_code: string;
	facility_name: string;
	/** Omitted by the backend when the LEFT JOIN found no service unit. */
	service_unit_name?: string;
	appointment_status: AppointmentStatus;
	appointment_time: string;
}

/**
 * The appointment a citizen just claimed (P-14). The backend answers the
 * flat shape — no {success, data} envelope — the same as the citizen
 * cancel endpoint, and apiFetch passes a bare payload through untouched.
 */
export interface ClaimedAppointment {
	appointment_id: string;
	facility_name: string;
	appointment_time: string;
	appointment_status: AppointmentStatus;
}

/* ------------------------------------------------------------------ *
 * Booking and check-in (unauthenticated)
 * ------------------------------------------------------------------ */

export interface BookAppointmentResult {
	id: string;
	checkin_code: string;
	status: 'scheduled';
	appointment_time: string;
}

/**
 * Check-in response.
 *
 * NOTE the key casing. This handler emits an untyped map, and its keys stay
 * snake_case — but see QueueGenerateResult for the one place it does not.
 */
export interface CheckInResult {
	appointment_id: string;
	queue_ticket_id: string;
	formatted_number: string;
	/** Always the literal "queued" on success. */
	status: 'queued';
	/** Omitted when the engine could not compute an estimate from real queue data. */
	estimated_wait_minutes?: number;
	processing_time: string;
}

/**
 * POST /api/v1/queues/generate result.
 *
 * WARNING: `TicketID` and `status` here are PascalCase in the JSON. The Go
 * struct has no tag on TicketID, and Go marshals the untagged `Status` field
 * under its own name. Every sibling field is snake_case. This is the single
 * most likely source of frontend bugs against this endpoint, so the casing is
 * reproduced exactly here rather than normalized away.
 */
export interface QueueGenerateResult {
	TicketID: string;
	formatted_number: string;
	Status: QueueStatus;
	registered_at: string;
	/** Omitted when the engine could not compute an estimate from real queue data. */
	estimated_wait_minutes?: number;
	processing_time: string;
	signature: string;
}

/* ------------------------------------------------------------------ *
 * Admin: facilities, queues, service units, schedules, appointments
 * ------------------------------------------------------------------ */

/**
 * `created_at`/`updated_at` are omitempty and the list query does not select
 * them, so they are present on detail and ABSENT on list. `address` likewise
 * comes back as "" from the list query.
 */
export interface AdminFacility {
	id: string;
	name: string;
	type: 'rumah_sakit' | 'puskesmas';
	address: string;
	kecamatan: string;
	kabupaten_kota: string;
	provinsi: string;
	phone: string;
	total_beds: number;
	available_beds: number;
	is_active: boolean;
	short_code: string;
	/** `omitempty` on the wire; absent when the facility has no coordinates. */
	latitude?: number | null;
	longitude?: number | null;
	/** False for a real facility; true marks a demo/synthetic row. */
	is_demo?: boolean;
	created_at?: string;
	updated_at?: string;
	/**
	 * When the bed counts were last changed (facilities.last_updated).
	 * The list endpoint returns it since P-09; absent on rows read before
	 * that change or on any payload that predates it.
	 */
	beds_updated_at?: string;
}

export interface AdminQueueTicket {
	id: string;
	facility_id: string;
	queue_number: number;
	formatted_number: string;
	status: QueueStatus;
	registered_at: string;
	called_at?: string;
	completed_at?: string;
}

/** `code` and `description` are omitempty pointers, so they can vanish. */
export interface AdminServiceUnit {
	id: string;
	facility_id: string;
	name: string;
	code?: string;
	description?: string;
	is_active: boolean;
	created_at?: string;
	updated_at?: string;
}

/**
 * `practitioner_id` is a plain string with omitempty, so a NULL practitioner
 * drops the key. Dates and times arrive as Postgres text casts, hence
 * "YYYY-MM-DD" and "HH:MM:SS" rather than RFC3339.
 *
 * P-12: the schedule now also carries its practitioner through the
 * practitioner catalog (`AdminPractitioner` below), resolved client-side
 * by `practitionerName` — the same join pattern as facility and service
 * unit, so an unresolvable id renders as "-" rather than a raw UUID.
 */
export interface AdminSchedule {
	id: string;
	facility_id: string;
	practitioner_id?: string;
	service_unit_id: string;
	schedule_date: string;
	start_time: string;
	end_time: string;
	slot_minutes: number;
	capacity_per_slot: number;
	is_active: boolean;
	created_at?: string;
	updated_at?: string;
}

/**
 * One row of the practitioner catalog (P-12), from
 * `GET /api/v1/admin/practitioners`.
 *
 * The catalog carries NO sensitive PII by design: `display_name` is the
 * name as it appears on a schedule, `role` is a gelar/spesialisasi
 * ("dokter_umum", "dokter_gigi", ...). There is no NIK, STR number,
 * address, or personal phone field, and none may be added without a new
 * decision. `role` is absent when NULL.
 *
 * The list carries BOTH active and inactive practitioners: a deactivated
 * practitioner still names the schedules they practiced, so filtering
 * them out here would render those rows as "-". The schedule editor
 * filters to active practitioners instead.
 */
export interface AdminPractitioner {
	id: string;
	facility_id: string;
	display_name: string;
	role?: string;
	is_active: boolean;
	created_at?: string;
	updated_at?: string;
}

/* ------------------- schedule mutation affordance (3B5.0) ------------------ */

/**
 * One selectable service unit within a manageable facility.
 *
 * `facility_id` is the parent facility. It is returned only so the editor can
 * bind the nesting without a second request, and it always points at a facility
 * already present in the enclosing list, so it discloses nothing new.
 */
export interface ScheduleOptionServiceUnit {
	id: string;
	facility_id: string;
	name: string;
}

/**
 * One facility the current actor may build a schedule for.
 *
 * This is a DOMAIN CHOICE, not a capability statement. The server includes a
 * facility only when `schedule.manage` is held AT that facility, so its
 * presence carries the answer — but there is no accompanying field explaining
 * why, and no field that would let a client reason about the authorization
 * model. The client learns which option to render and nothing more.
 *
 * An empty `service_units` array is meaningful: the facility is manageable but
 * has no active service unit yet. The editor should say so rather than
 * presenting a facility that silently offers nothing.
 */
export interface ScheduleOptionFacility {
	id: string;
	name: string;
	service_units: ScheduleOptionServiceUnit[];
}

/**
 * The schedule mutation-options payload.
 *
 * An EMPTY `facilities` array is a normal, successful answer meaning "you hold
 * schedule.manage at no facility". It is not an error and carries no
 * information about the wider system — the client renders a capability refusal
 * from it, and cannot tell whether the actor is a reader everywhere, a manager
 * nowhere, or simply unscoped. That indistinguishability is the point.
 */
export interface ScheduleMutationOptions {
	facilities: ScheduleOptionFacility[];
}

/**
 * The practitioner mutation-options payload (P-12).
 *
 * The same shape and the same contract as `ScheduleMutationOptions`:
 * an EMPTY `facilities` array is a normal, successful answer meaning
 * "you hold practitioner.manage at no facility", rendered as a
 * capability refusal, not an error.
 */
export interface PractitionerMutationOptions {
	facilities: { id: string; name: string }[];
}

/**
 * The appointment mutation-options payload (P-19).
 *
 * The same shape and the same contract as `ScheduleMutationOptions`:
 * an EMPTY `facilities` array is a normal, successful answer meaning
 * "you hold appointment.manage at no facility", rendered as a
 * capability refusal, not an error. Each facility carries only its ACTIVE
 * service units — the form must not offer a unit the server would refuse.
 */
export interface AppointmentMutationOptions {
	facilities: AppointmentOptionFacility[];
}

export interface AppointmentOptionFacility {
	id: string;
	name: string;
	service_units: AppointmentOptionServiceUnit[];
}

export interface AppointmentOptionServiceUnit {
	id: string;
	facility_id: string;
	name: string;
}

/**
 * The request body for POST /api/v1/admin/appointments (P-19).
 *
 * The same fields the citizen booking endpoint takes, plus nothing: the
 * operator books on the patient's behalf, so the patient is identified by
 * name + canonical phone, not by an account. `consent_given` is required
 * by the server (400 without it) — the operator takes consent in person
 * or on the phone and the form carries an explicit checkbox for it.
 */
export interface AdminAppointmentInput {
	facility_id: string;
	service_unit_id: string;
	practitioner_schedule_id: string;
	patient_display_name: string;
	patient_phone: string;
	appointment_time: string;
	notes?: string;
	consent_given: boolean;
	consent_text_version?: string;
}

/**
 * The response of a successful admin appointment creation (P-19).
 *
 * `checkin_code` is the point of the whole flow: the operator hands it to
 * the patient (in person or by phone), and the patient checks in with it.
 * No booking confirmation is sent by the server for operator-created
 * appointments, so the UI must show this code prominently and must not let
 * it be dismissed unseen.
 */
export interface AdminAppointmentCreateResult {
	id: string;
	checkin_code: string;
	status: AppointmentStatus;
	appointment_time: string;
}

/**
 * The one PHI-bearing type. Gated behind appointment.read on the server.
 *
 * `notes` is declared on the Go struct but never selected by the list query,
 * so it is effectively always absent today.
 */
export interface AdminAppointment {
	id: string;
	facility_id: string;
	service_unit_id: string;
	practitioner_id?: string;
	practitioner_schedule_id?: string;
	appointment_time?: string;
	status: AppointmentStatus;
	patient_display_name: string;
	checkin_code?: string;
	queue_ticket_id?: string;
	notes?: string;
	created_at?: string;
	updated_at?: string;
}

/** Response of a status PATCH, which is an untyped map on the server. */
export interface StatusUpdateResult {
	id: string;
	status: QueueStatus | AppointmentStatus;
	updated_at: string;
}

/**
 * Facility deactivate response. `is_active` is a STRING here, not a boolean,
 * because the handler builds a map[string]string. Reproduced as-is; the client
 * coerces at the call site rather than lying about the wire type.
 */
export interface FacilityDeactivateResult {
	id: string;
	is_active: 'false' | 'true';
}

/* ------------------------------------------------------------------ *
 * Admin: notifications
 * ------------------------------------------------------------------ */

export type NotificationChannel = 'dev' | 'sms' | 'whatsapp' | 'email';
export type NotificationStatus =
	| 'pending'
	| 'processing'
	| 'delivered'
	| 'failed'
	| 'cancelled';
export type NotificationRecipientType = 'patient' | 'staff' | 'facility_admin';

/**
 * Privacy-critical. The internal `RecipientContactHash` dedup key is
 * deliberately absent; only the masked contact is exposed.
 */
export interface NotificationOutboxRow {
	id: string;
	facility_id?: string;
	channel: NotificationChannel;
	template_key: string;
	subject: string;
	body_template: string;
	recipient_type: NotificationRecipientType;
	recipient_contact_masked: string;
	status: NotificationStatus;
	attempt_count: number;
	next_attempt_at: string;
	last_error_code?: string;
	related_resource_type?: string;
	related_resource_id?: string;
	created_at: string;
	updated_at: string;
	/**
	 * Phase 3B5.0 — per-row action affordances, computed server-side.
	 *
	 * Two booleans and nothing else. They exist so the table can decide whether
	 * to draw a retry or cancel control, which is the only question a browser
	 * should be answering. They deliberately do NOT reveal WHY: there is no
	 * reason code, no permission name, and no facility-scope echo, so a client
	 * cannot use them to infer the authorization model.
	 *
	 * `false` is ambiguous by design — the row may be ineligible by status, by
	 * permission at this row's facility, or both — and that ambiguity is
	 * intentional. Disambiguating it would mean shipping the reason, which is
	 * the thing this contract exists to avoid.
	 *
	 * ADVISORY ONLY. `retryNotification` and `cancelNotification` re-derive
	 * their own authorization and state on every call, so `true` grants
	 * nothing and a stale `true` is answered with 403/404/409 rather than
	 * being honoured.
	 */
	can_retry?: boolean;
	can_cancel?: boolean;
}

/**
 * One row of the append-only audit log, as the P-18 read endpoint returns
 * it. The Go handler never serialises the raw IP / user-agent hashes, and
 * the write path sanitises metadata (audit.Service.sanitizeEvent) so no
 * patient name, phone, NIK or address ever reaches this row — the page
 * renders metadata as-is because there is nothing raw left to mask.
 *
 * `action_label` is server-side Indonesian; the raw `action` rides along
 * so an unknown action still shows something instead of a blank cell.
 */
export interface AuditEventRow {
	id: string;
	/** v2 chain position (1 = genesis); absent on pre-0022 legacy rows. */
	seq?: number;
	/** 1 = legacy unverified segment, 2 = full-row hash chain. */
	hash_version?: number;
	previous_hash?: string;
	occurred_at: string;
	actor_type: string;
	actor_user_id?: string;
	actor_email?: string;
	action: string;
	action_label: string;
	resource_type?: string;
	resource_id?: string;
	facility_id?: string;
	facility_name?: string;
	metadata?: Record<string, unknown>;
	event_hash: string;
}

/** Paged audit list envelope, as returned by GET /api/v1/admin/audit-events. */
export interface AuditListResponse {
	data: AuditEventRow[];
	limit: number;
	offset: number;
	total: number;
}

/**
 * Summary counts. A flat map keyed by status, not a struct.
 *
 * All five keys are always present and zero-filled by ZeroSummary, so the card
 * set can render in one pass.
 */
export interface NotificationSummary {
	pending: number;
	processing: number;
	delivered: number;
	failed: number;
	cancelled: number;
}

/* ------------------------------------------------------------------ *
 * Health
 * ------------------------------------------------------------------ */

export interface HealthStatus {
	status: string;
	service: string;
}

export interface ReadyStatus extends HealthStatus {
	audit?: string;
	detail?: string;
}

/* ------------------------------------------------------------------ *
 * Legacy: the medical-record wallet
 * ------------------------------------------------------------------ */

/**
 * One row of the immutable visit history, as the Rust engine writes it.
 *
 * RETAINED, NOT LIVE. The `medical_records` table and the SHA-256 signature
 * are real (the queue engine inserts a row on every ticket), but there is no
 * `/api/v1/medical-records` route — neither a Go handler nor a SvelteKit
 * proxy — so nothing in the product can currently read this shape. It is here
 * because `routes/wallet/+page.svelte` still declares it and that page is
 * deliberately kept until the wallet is removed as a whole.
 *
 * It moved here from the retired `lib/types.ts`, which mixed these wire shapes
 * with demo-only domain types. Keeping a wire shape in the wire-types module
 * is the point: when the wallet is deleted, this interface goes with it, and
 * there is no second types file left to clean up.
 */
export interface MedicalRecord {
	facility_name: string;
	formatted_number: string;
	visit_time: string;
	signature: string;
	[key: string]: unknown;
}
