import { apiFetch, apiFetchEnvelope, apiFetchList, type ApiResult } from '../client';
import type {
	AdminAppointment,
	AdminAppointmentCreateResult,
	AdminAppointmentInput,
	AdminFacility,
	AdminPractitioner,
	AdminQueueTicket,
	AdminSchedule,
	AdminServiceUnit,
	AppointmentMutationOptions,
	AppointmentStatus,
	AuditListResponse,
	FacilityDeactivateResult,
	NotificationOutboxRow,
	NotificationSummary,
	PractitionerMutationOptions,
	QueueStatus,
	ScheduleMutationOptions,
	StatusUpdateResult
} from '../types/api';

/**
 * Admin endpoints.
 *
 * Nothing here filters by facility, role, or permission. That is deliberate and
 * it is the security boundary: the Phase 3B0 facility-aware authorization lives
 * in Go, where scope and permission provenance are resolved from the database
 * on every request. A client-side filter would be a UI convenience at best and
 * an authorization claim at worst, and a client that "knows" its facilities is a
 * client an attacker can edit.
 *
 * Consequently a 403 from any of these is ambiguous on its own — missing
 * session and insufficient permission share a status. Presentation belongs to
 * ErrorState, which takes `hasSession` as an explicit input.
 */

/* ------------------------------ facilities ------------------------------ */

export function listFacilities(signal?: AbortSignal): Promise<ApiResult<AdminFacility[]>> {
	return apiFetchList<AdminFacility>('/api/v1/admin/facilities', { signal });
}

export function getFacility(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminFacility>> {
	return apiFetch<AdminFacility>(`/api/v1/admin/facilities/${encodeURIComponent(id)}`, {
		signal
	});
}

/**
 * The facility create/update body, matching `CreateFacilityRequest` /
 * `UpdateFacilityRequest` in admin.go field for field.
 *
 * `available_beds` was missing from the pre-3B5 type. That is not a cosmetic
 * gap: the API declares the field, so omitting it from the body meant Go
 * decoded the zero value and every facility created through this client got
 * `available_beds = 0` — a real facility reporting no free beds to a patient
 * looking for one. Adding it is the difference between the form and the API
 * agreeing about what a facility is.
 */
export interface FacilityInput {
	name: string;
	type: 'rumah_sakit' | 'puskesmas';
	address: string;
	kecamatan: string;
	kabupaten_kota: string;
	provinsi: string;
	phone: string;
	total_beds: number;
	available_beds: number;
	short_code: string;
	/**
	 * WGS84 coordinates (migration 0016). Null on create means "no
	 * coordinates yet" — the row stays out of /facilities/nearby until both
	 * are set. Omitted on update means "untouched": the PATCH handler has
	 * no way to clear a coordinate, so the form never sends a null there.
	 */
	latitude?: number | null;
	longitude?: number | null;
	/**
	 * True marks a demo/synthetic row, excluded from the public catalog and
	 * /facilities/nearby by default. False (the default) is a real facility.
	 */
	is_demo?: boolean;
}

export function createFacility(
	input: FacilityInput,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>('/api/v1/admin/facilities', {
		method: 'POST',
		body: input,
		signal
	});
}

export function updateFacility(
	id: string,
	input: Partial<FacilityInput>,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>(`/api/v1/admin/facilities/${encodeURIComponent(id)}`, {
		method: 'PATCH',
		body: input,
		signal
	});
}

/**
 * Deactivates a facility. Soft delete: the row is retained and `is_active`
 * flips to false, which is why this is PATCH and not DELETE.
 *
 * The response types `is_active` as a string, matching the backend's
 * map[string]string literal.
 */
export function deactivateFacility(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<FacilityDeactivateResult>> {
	return apiFetch<FacilityDeactivateResult>(
		`/api/v1/admin/facilities/${encodeURIComponent(id)}/deactivate`,
		{ method: 'PATCH', signal }
	);
}

/**
 * Reactivates a facility. P-15: deactivation is no longer one-way, so the
 * reverse operation is PATCH on a sibling path, mirroring deactivate —
 * same permission, same scope, same string-typed `is_active` response.
 */
export function reactivateFacility(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<FacilityDeactivateResult>> {
	return apiFetch<FacilityDeactivateResult>(
		`/api/v1/admin/facilities/${encodeURIComponent(id)}/reactivate`,
		{ method: 'PATCH', signal }
	);
}

/**
 * Deletes a facility. This is the one DELETE in the admin client, and it
 * is guarded server-side: a facility with any child data (appointments,
 * queue tickets, schedules, service units, practitioners, medical records,
 * counters, role grants, audit rows, notifications) is refused with 409
 * and a message naming what blocks it. Only a facility with zero history
 * deletes — the "created by mistake" case.
 */
export function deleteFacility(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>(`/api/v1/admin/facilities/${encodeURIComponent(id)}`, {
		method: 'DELETE',
		signal
	});
}

/* ----------------------------- organizations ---------------------------- */

/**
 * A tenant directory row from `GET /api/v1/admin/organizations`.
 *
 * The list carries ONLY the organizations inside the caller's resolved
 * organization scope (`ListOrganizations` narrows to `OrganizationScope`), so
 * what the client receives is already the authorized view — never a directory
 * the client may trim or expand. A caller without `organization.read` receives
 * `HTTP 200 + []`, deliberately the same shape as "an org-scoped actor with no
 * orgs", so the empty directory is rendered as a plain empty state rather than
 * as a distinct refusal: existence across organizations is not leaked.
 */
export interface AdminOrganization {
	id: string;
	name: string;
	region: string;
	is_active: boolean;
	/** `omitempty` on the wire; absent when the column is NULL. */
	created_at?: string;
	updated_at?: string;
}

export function listOrganizations(
	signal?: AbortSignal
): Promise<ApiResult<AdminOrganization[]>> {
	return apiFetchList<AdminOrganization>('/api/v1/admin/organizations', { signal });
}

/**
 * The tenant-aware operational stats aggregate for one organization, from
 * `GET /api/v1/admin/organizations/{id}`.
 *
 * Every count is an integer aggregate bounded by the facilities where the actor
 * holds `facility.read` — never a patient row, a medical record, or PII. A
 * forged or sibling organization id, or a caller without `organization.read`,
 * is answered 404 (not 403): the org's existence is never disclosed across
 * scopes, so a 404 here must be shown as "not found / not authorized" rather
 * than as a transient failure the client could retry.
 */
export interface AdminOrganizationOverview {
	id: string;
	name: string;
	region: string;
	is_active: boolean;
	facility_count: number;
	service_unit_count: number;
	active_queue_count: number;
	appointment_count: number;
}

export function getOrganizationOverview(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminOrganizationOverview>> {
	return apiFetch<AdminOrganizationOverview>(
		`/api/v1/admin/organizations/${encodeURIComponent(id)}`,
		{ signal }
	);
}

/**
 * The organization create/update bodies, matching `CreateOrganizationRequest`
 * / `UpdateOrganizationRequest` in admin_users.go field for field.
 * `is_active` is only ever sent on update; creation always starts active.
 */
export interface OrganizationInput {
	name: string;
	region: string;
}

export function createOrganization(
	input: OrganizationInput,
	signal?: AbortSignal
): Promise<ApiResult<AdminOrganization>> {
	return apiFetch<AdminOrganization>('/api/v1/admin/organizations', {
		method: 'POST',
		body: input,
		signal
	});
}

export function updateOrganization(
	id: string,
	input: Partial<OrganizationInput> & { is_active?: boolean },
	signal?: AbortSignal
): Promise<ApiResult<AdminOrganization>> {
	return apiFetch<AdminOrganization>(
		`/api/v1/admin/organizations/${encodeURIComponent(id)}`,
		{ method: 'PATCH', body: input, signal }
	);
}

/* ------------------------------ users / roles ----------------------------- */

/**
 * One row of the admin user directory from `GET /api/v1/admin/users`.
 *
 * `roles` are the user's GLOBAL active roles only. Facility/org-scoped
 * assignments are a different axis: they are never listed here and the
 * role editor never touches them (see `updateUserRoles`).
 * `email` / `display_name` are absent when the account has none on file.
 */
export interface AdminUser {
	id: string;
	email?: string;
	display_name?: string;
	status: 'active' | 'disabled';
	roles: string[];
	created_at?: string;
	/** When the account was disabled; absent while active. */
	disabled_at?: string;
}

export interface ListUsersOptions {
	limit?: number;
	offset?: number;
	signal?: AbortSignal;
}

export function listUsers(options: ListUsersOptions = {}): Promise<ApiResult<AdminUser[]>> {
	return apiFetchList<AdminUser>('/api/v1/admin/users', {
		query: { limit: options.limit, offset: options.offset },
		signal: options.signal
	});
}

export function getUser(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminUser>> {
	return apiFetch<AdminUser>(`/api/v1/admin/users/${encodeURIComponent(id)}`, { signal });
}

/**
 * One assignable role from `GET /api/v1/admin/roles`. The list comes from
 * the API, not from a hard-coded client list: a role the client invents is
 * a role the server 400s, and a role the server adds stays invisible until
 * the client is redeployed. There is no create-role endpoint in v1.
 */
export interface AdminRole {
	id: string;
	name: string;
	description: string;
	is_system: boolean;
}

export function listRoles(signal?: AbortSignal): Promise<ApiResult<AdminRole[]>> {
	return apiFetchList<AdminRole>('/api/v1/admin/roles', { signal });
}

/**
 * Replaces a user's GLOBAL role assignments (`PATCH
 * /api/v1/admin/users/{id}/roles`). The array is the whole new set: an
 * empty array revokes every global role. Facility/org-scoped assignments
 * are untouched by the server. The server refuses (409) a self-revocation
 * of super_admin and a revocation from the last active super_admin, and
 * refuses (400) an unknown role name.
 */
export function updateUserRoles(
	id: string,
	roles: string[],
	signal?: AbortSignal
): Promise<ApiResult<AdminUser>> {
	return apiFetch<AdminUser>(`/api/v1/admin/users/${encodeURIComponent(id)}/roles`, {
		method: 'PATCH',
		body: { roles },
		signal
	});
}

/**
 * Disables a user account (`PATCH /api/v1/admin/users/{id}/disable`):
 * the offboarding flip. A disabled account cannot sign in again, and
 * the API resolves an already-issued token to zero permissions, so
 * access ends immediately; roles and history are preserved. The server
 * refuses (409) disabling your own account and disabling the last
 * active super_admin. Idempotent: disabling an already-disabled user
 * answers 200 with the state as it stands.
 */
export function disableUser(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminUser>> {
	return apiFetch<AdminUser>(`/api/v1/admin/users/${encodeURIComponent(id)}/disable`, {
		method: 'PATCH',
		signal
	});
}

/**
 * Re-enables a disabled user account (`PATCH
 * /api/v1/admin/users/{id}/enable`), restoring exactly the access the
 * account had — roles were preserved across the disable. Idempotent.
 */
export function enableUser(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminUser>> {
	return apiFetch<AdminUser>(`/api/v1/admin/users/${encodeURIComponent(id)}/enable`, {
		method: 'PATCH',
		signal
	});
}

/* -------------------------------- queues -------------------------------- */

export interface ListQueueTicketsOptions {
	/**
	 * The service day to read, `YYYY-MM-DD` in WIB. Omit to let the server apply
	 * its own default — today in Asia/Jakarta. A past date reads that day's
	 * history, never a different write path. See
	 * `design/service-day-queue-policy.md`.
	 */
	date?: string;
	signal?: AbortSignal;
}

export function listQueueTickets(
	options: ListQueueTicketsOptions = {}
): Promise<ApiResult<AdminQueueTicket[]>> {
	return apiFetchList<AdminQueueTicket>('/api/v1/admin/queues', {
		signal: options.signal,
		// `query.date` is dropped by `buildUrl` when undefined/null, so omitting
		// `date` produces the plain `/api/v1/admin/queues` URL and the server's
		// today-in-WIB default applies.
		query: { date: options.date }
	});
}

export function getQueueTicket(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminQueueTicket>> {
	return apiFetch<AdminQueueTicket>(`/api/v1/admin/queues/${encodeURIComponent(id)}`, {
		signal
	});
}

/**
 * Advances a ticket.
 *
 * The response is `{id, status, updated_at}` — the server does NOT echo the
 * whole ticket, so a caller must reload to see the `called_at` / `completed_at`
 * columns the transition stamps. Patching the local row instead would claim a
 * timestamp the server has not confirmed.
 *
 * STATUS CODES, corrected against the source rather than assumed. An illegal
 * transition is **400**, not 409, and the message names both statuses:
 * "Transisi status tidak valid: waiting → in_service." The client surfaces that
 * text verbatim — see `mutationFailure`, which prefers the server's words over
 * any generic fallback. The only 409s in this admin surface belong to the
 * notification endpoints, so a caller that assumes 409 here will mis-classify
 * every rejected transition.
 */
export function updateQueueTicketStatus(
	id: string,
	status: QueueStatus,
	signal?: AbortSignal
): Promise<ApiResult<StatusUpdateResult>> {
	return apiFetch<StatusUpdateResult>(
		`/api/v1/admin/queues/${encodeURIComponent(id)}/status`,
		{ method: 'PATCH', body: { status }, signal }
	);
}

/* ----------------------------- service units ---------------------------- */

export function listServiceUnits(
	signal?: AbortSignal
): Promise<ApiResult<AdminServiceUnit[]>> {
	return apiFetchList<AdminServiceUnit>('/api/v1/admin/service-units', { signal });
}

export function getServiceUnit(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminServiceUnit>> {
	return apiFetch<AdminServiceUnit>(`/api/v1/admin/service-units/${encodeURIComponent(id)}`, {
		signal
	});
}

export interface ServiceUnitInput {
	name: string;
	code?: string;
	description?: string;
}

/**
 * Creates a service unit under one facility.
 *
 * `facility_id` travels in the BODY, not the path. The path form
 * (`/api/v1/admin/facilities/{id}/service-units`) is not registered in the Go
 * route table, so every call to it was answered by the deny-by-default
 * middleware with a 401 that reads like an auth failure. The handler
 * (`CreateServiceUnit` in admin.go) parses the facility from the request body
 * and then checks `schedule.manage` at that specific facility — which is the
 * real authorization step, and the reason the id must be the caller's target
 * rather than something the server infers.
 */
export function createServiceUnit(
	facilityId: string,
	input: ServiceUnitInput,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>('/api/v1/admin/service-units', {
		method: 'POST',
		body: { facility_id: facilityId, ...input },
		signal
	});
}

/* ---------------------------- practitioners ----------------------------- */

/**
 * One row of the practitioner catalog (P-12).
 *
 * The list is already the authorized view: `ListPractitioners` narrows to
 * the facilities where the caller holds `practitioner.read`, and carries
 * both active and inactive rows (see `AdminPractitioner` — a deactivated
 * practitioner still names the schedules they practiced). An optional
 * `facility_id` narrows to one facility; an out-of-scope value narrows to
 * nothing, never an error.
 */
export interface ListPractitionersOptions {
	facility_id?: string;
	signal?: AbortSignal;
}

export function listPractitioners(
	options: ListPractitionersOptions = {}
): Promise<ApiResult<AdminPractitioner[]>> {
	return apiFetchList<AdminPractitioner>('/api/v1/admin/practitioners', {
		signal: options.signal,
		query: { facility_id: options.facility_id }
	});
}

export function getPractitioner(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminPractitioner>> {
	return apiFetch<AdminPractitioner>(
		`/api/v1/admin/practitioners/${encodeURIComponent(id)}`,
		{ signal }
	);
}

/**
 * The practitioner create/update body, matching
 * `CreatePractitionerRequest` / `UpdatePractitionerRequest` in
 * admin_practitioners.go field for field.
 *
 * `facility_id` travels in the BODY, not the path — the handler checks
 * `practitioner.manage` AT that specific facility, mirroring service
 * units. `is_active` is only ever sent on update; creation always starts
 * active. There is deliberately no field for NIK, STR, address, or
 * personal phone: the catalog stores no sensitive PII.
 */
export interface PractitionerInput {
	facility_id: string;
	display_name: string;
	role?: string;
}

export function createPractitioner(
	input: PractitionerInput,
	signal?: AbortSignal
): Promise<ApiResult<AdminPractitioner>> {
	return apiFetch<AdminPractitioner>('/api/v1/admin/practitioners', {
		method: 'POST',
		body: input,
		signal
	});
}

export function updatePractitioner(
	id: string,
	// `role: null` is the explicit clear: an absent key leaves the old
	// role in place, so the builder needs a way to say "no role".
	input: Omit<Partial<PractitionerInput>, 'role'> & { role?: string | null; is_active?: boolean },
	signal?: AbortSignal
): Promise<ApiResult<AdminPractitioner>> {
	return apiFetch<AdminPractitioner>(
		`/api/v1/admin/practitioners/${encodeURIComponent(id)}`,
		{ method: 'PATCH', body: input, signal }
	);
}

/**
 * The practitioner mutation-options list (P-12).
 *
 * The same contract as `getScheduleMutationOptions`: an empty
 * `facilities` array is a SUCCESSFUL response meaning "you may manage
 * practitioners at no facility" — not a 403 and not an error. The
 * editor renders a capability refusal from it. ADVISORY ONLY: the
 * mutation endpoints re-derive authorization from the submitted
 * facility on every call.
 */
export function getPractitionerMutationOptions(
	signal?: AbortSignal
): Promise<ApiResult<PractitionerMutationOptions>> {
	return apiFetch<PractitionerMutationOptions>('/api/v1/admin/practitioners/options', { signal });
}

/* ------------------------------- schedules ------------------------------ */

export function listSchedules(signal?: AbortSignal): Promise<ApiResult<AdminSchedule[]>> {
	return apiFetchList<AdminSchedule>('/api/v1/admin/schedules', { signal });
}

export function getSchedule(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<AdminSchedule>> {
	return apiFetch<AdminSchedule>(`/api/v1/admin/schedules/${encodeURIComponent(id)}`, {
		signal
	});
}

/**
 * Schedule MUTATION options (Phase 3B5.0).
 *
 * The list above is the read table: it answers "what schedules exist?".
 * This one answers the different question a create/edit form has to ask
 * first — "which facilities may I actually build a schedule for?" — and the
 * server answers it by including only facilities where the actor holds
 * schedule.manage AT that facility.
 *
 * That is the whole point, and it is why the browser is not asked to work it
 * out. The client holds `hasSession` and nothing else; there is no permission
 * list here to reason from, by design. The list of options IS the answer, and
 * it is a list of ids and names with no accompanying reason, no role, and no
 * scope echo, so it cannot be used to infer the authorization model.
 *
 * An empty `facilities` array is a SUCCESSFUL response meaning "you may manage
 * schedules at no facility" — not a 403 and not an error. The caller renders a
 * capability refusal from it. Treating it as a failure would be wrong: the
 * request was authorized, it simply had nothing to offer.
 *
 * ADVISORY ONLY. The mutation endpoints re-derive authorization from the
 * submitted facility on every call, so a grant revoked between this call and a
 * later POST is still refused.
 */
export function getScheduleMutationOptions(
	signal?: AbortSignal
): Promise<ApiResult<ScheduleMutationOptions>> {
	return apiFetch<ScheduleMutationOptions>('/api/v1/admin/schedules/options', { signal });
}

/**
 * The schedule create/update body.
 *
 * `practitioner_id` is OPTIONAL and NULLABLE, and that is the P-12
 * contract this phase establishes. Before P-12 it was DELIBERATELY
 * ABSENT from this type: there was no practitioner catalog, no UI, and
 * no E2E, so any value would have been unfalsifiable — a body carrying it
 * would have been accepted, persisted, and silently attached a real
 * schedule row to a practitioner no human could check. The phase this
 * comment waited for is now here: the catalog (`/admin/practitioners`),
 * the editor select, and the tests below exist, so the key may be
 * carried — but ONLY from the offered catalog, never typed in, and only
 * when the catalog actually names someone.
 *
 * The wire rules, which the tests in `admin.scheduleBody.test.ts` pin:
 *
 *   - Create with a practitioner chosen: the key is present with that id.
 *   - Create with no practitioner (empty catalog, or "Tanpa praktisi"):
 *     the key is ABSENT — not null, not "". The server treats an absent
 *     key as NULL on create, and an explicit "" on update as "unlink",
 *     so the two spellings mean different things and must not be
 *     conflated.
 *   - Update: the key is always present (possibly ""), because an update
 *     that omits it would silently keep a practitioner the operator just
 *     cleared in the form.
 *
 * `toScheduleRequest` in `scheduleForm.ts` is the single place that
 * builds this body, so no other call site can put a different value on
 * the wire.
 */
export interface ScheduleInput {
	facility_id: string;
	service_unit_id: string;
	/** The practitioner on this schedule, when one is named. Absent means "none". */
	practitioner_id?: string | null;
	/** YYYY-MM-DD */
	schedule_date: string;
	/** HH:MM or HH:MM:SS */
	start_time: string;
	/** HH:MM or HH:MM:SS */
	end_time: string;
	slot_minutes: number;
	capacity_per_slot: number;
}

/**
 * Schedule fields that can be changed after creation.
 *
 * `is_active` is present because the backend honours it on PATCH, and every
 * other field is optional there too — a partial update is legal. Note the
 * asymmetry with `ScheduleInput`, which is total: create requires everything,
 * update requires nothing. That is the backend's contract, not a client
 * convenience.
 */
export type ScheduleUpdateInput = Partial<ScheduleInput> & { is_active?: boolean };

export function createSchedule(
	input: ScheduleInput,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>('/api/v1/admin/schedules', {
		method: 'POST',
		body: input,
		signal
	});
}

export function updateSchedule(
	id: string,
	input: ScheduleUpdateInput,
	signal?: AbortSignal
): Promise<ApiResult<{ id: string }>> {
	return apiFetch<{ id: string }>(`/api/v1/admin/schedules/${encodeURIComponent(id)}`, {
		method: 'PATCH',
		body: input,
		signal
	});
}

/* ----------------------------- appointments ----------------------------- */

export function listAppointments(
	signal?: AbortSignal
): Promise<ApiResult<AdminAppointment[]>> {
	return apiFetchList<AdminAppointment>('/api/v1/admin/appointments', { signal });
}

export function updateAppointmentStatus(
	id: string,
	status: AppointmentStatus,
	signal?: AbortSignal
): Promise<ApiResult<StatusUpdateResult>> {
	return apiFetch<StatusUpdateResult>(
		`/api/v1/admin/appointments/${encodeURIComponent(id)}/status`,
		{ method: 'PATCH', body: { status }, signal }
	);
}

/**
 * Create an appointment on a patient's behalf (P-19).
 *
 * The operator books for a patient who is at the desk or on the phone.
 * The server validates the same way as citizen booking (schedule, slot
 * capacity, consent) and returns the check-in code the operator must hand
 * to the patient — no confirmation notification is sent for
 * operator-created appointments.
 */
export function createAppointment(
	input: AdminAppointmentInput,
	signal?: AbortSignal
): Promise<ApiResult<AdminAppointmentCreateResult>> {
	return apiFetch<AdminAppointmentCreateResult>('/api/v1/admin/appointments', {
		method: 'POST',
		body: input,
		signal
	});
}

/**
 * The appointment mutation-options list (P-19).
 *
 * The same contract as `getScheduleMutationOptions`: an empty
 * `facilities` array is a SUCCESSFUL response meaning "you may manage
 * appointments at no facility" — not a 403 and not an error. The
 * editor renders a capability refusal from it. ADVISORY ONLY: the
 * mutation endpoint re-derives authorization from the submitted
 * facility on every call.
 */
export function getAppointmentMutationOptions(
	signal?: AbortSignal
): Promise<ApiResult<AppointmentMutationOptions>> {
	return apiFetch<AppointmentMutationOptions>('/api/v1/admin/appointments/options', { signal });
}

/* ----------------------------- notifications ---------------------------- */

/**
 * Outbox listing.
 *
 * The query bag is the one place a real backend filter is forwarded; the P1
 * query-forwarding correction made this actually reach the handler, which reads
 * limit, status, channel, template_key, created_from, and created_to.
 */
export interface NotificationQuery {
	limit?: number;
	status?: string;
	channel?: string;
	template_key?: string;
	created_from?: string;
	created_to?: string;
	/**
	 * Index signature so the query bag satisfies the client option type. Every
	 * value is still optional, and `undefined` values are dropped when the URL
	 * is built, so no `?status=` is ever sent for an unset filter.
	 */
	[key: string]: string | number | boolean | undefined | null;
}

export function listNotifications(
	query: NotificationQuery = {},
	signal?: AbortSignal
): Promise<ApiResult<NotificationOutboxRow[]>> {
	return apiFetchList<NotificationOutboxRow>('/api/v1/admin/notifications', {
		signal,
		query
	});
}

/* ------------------------------ audit log (P-18) ------------------------------ */

/**
 * Query for GET /api/v1/admin/audit-events. Every key maps to a server
 * filter; unset keys are dropped when the URL is built, so no `?action=`
 * is ever sent for an unset filter.
 */
export interface AuditQuery {
	limit?: number;
	offset?: number;
	action?: string;
	actor_type?: string;
	actor_user_id?: string;
	facility_id?: string;
	resource_type?: string;
	request_id?: string;
	from?: string;
	to?: string;
	[key: string]: string | number | boolean | undefined | null;
}

/**
 * Reads the append-only audit log (P-18). Uses apiFetchEnvelope, not
 * apiFetch and not apiFetchList: the envelope carries `total` alongside
 * `data`, and the page needs the total for its "Menampilkan X dari Y"
 * line and its load-more control.
 *
 * The Go handler answers the standard envelope `{success: true, data,
 * total, limit, offset}` — `total` at the top level, `data` the array
 * of rows, nothing nested inside `data`. The plain `apiFetch` unwraps
 * any body carrying a `success` key down to `envelope.data`, so it
 * handed the page a bare array: `result.data.total` and
 * `result.data.data` were both `undefined`, and `rows.length` threw a
 * TypeError mid-flush, leaving `/admin/audit` on its loading spinner
 * forever (Dec 2026). `apiFetchEnvelope` returns the whole body, so
 * the page's `result.data.data` / `result.data.total` reads are true
 * again. The page itself and the Go handler are unchanged.
 */
export function listAuditEvents(
	query: AuditQuery = {},
	signal?: AbortSignal
): Promise<ApiResult<AuditListResponse>> {
	return apiFetchEnvelope<AuditListResponse>('/api/v1/admin/audit-events', {
		signal,
		query
	});
}

export function getNotification(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<NotificationOutboxRow>> {
	return apiFetch<NotificationOutboxRow>(
		`/api/v1/admin/notifications/${encodeURIComponent(id)}`,
		{ signal }
	);
}

/** Counts by status. Always carries all five keys, zero-filled. */
export function getNotificationSummary(
	facilityId?: string,
	signal?: AbortSignal
): Promise<ApiResult<NotificationSummary>> {
	return apiFetch<NotificationSummary>('/api/v1/admin/notifications/summary', {
		signal,
		query: { facility_id: facilityId }
	});
}

/**
 * Retries a failed delivery. Answers 409 when the state machine forbids it,
 * for example a row that is already delivered.
 */
export function retryNotification(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<NotificationOutboxRow>> {
	return apiFetch<NotificationOutboxRow>(
		`/api/v1/admin/notifications/${encodeURIComponent(id)}/retry`,
		{ method: 'POST', signal }
	);
}

/** Cancels a pending delivery. Also answers 409 for a terminal state. */
export function cancelNotification(
	id: string,
	signal?: AbortSignal
): Promise<ApiResult<NotificationOutboxRow>> {
	return apiFetch<NotificationOutboxRow>(
		`/api/v1/admin/notifications/${encodeURIComponent(id)}/cancel`,
		{ method: 'POST', signal }
	);
}
