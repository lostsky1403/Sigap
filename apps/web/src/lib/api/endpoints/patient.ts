import { apiFetch, apiFetchList, type ApiResult } from '../client';
import type { ClaimedAppointment, MyAppointment } from '../types/api';

/**
 * Patient-portal endpoints for a signed-in citizen.
 *
 * The difference from citizen.ts is the trust model. citizen.ts is code-keyed:
 * a citizen proves they hold a check-in code, and the endpoint keys off that
 * bearer token. This module is account-keyed: the request carries the session,
 * the Go API resolves the citizen's internal patient identity server-side, and
 * the answer is scoped to exactly the appointments that identity owns.
 *
 * The client never sends an identifier. There is no `accountId` parameter on
 * `listMyAppointments` for the same reason there is no `facilityId` on the
 * admin read surfaces: the identity is the session's, and the client is never
 * an authorization authority.
 */

/**
 * Lists the signed-in citizen's own appointments, newest first.
 *
 * The backend returns only appointments whose `patient_account_id` matches the
 * authenticated identity; a missing or staff identity answers 401, and a valid
 * identity with no appointments answers an empty list.
 */
export function listMyAppointments(signal?: AbortSignal): Promise<ApiResult<MyAppointment[]>> {
	return apiFetchList<MyAppointment>('/api/v1/patient/appointments', { signal });
}

/**
 * Claims an anonymous appointment into the signed-in citizen's account
 * (P-14).
 *
 * The proof is the check-in code AND the phone number used at booking —
 * both are forwarded verbatim; the server normalizes the phone
 * digits-only, the same way booking stores it. A code alone never
 * claims: the code is a bearer <redacted> that can be shoulder-surfed, and a
 * claim also transfers the cancel lock, so the second fact is what stops
 * a stranger from locking the real patient out of their own visit.
 *
 * The backend answers 200 with the claimed appointment (facility, time,
 * status) so the caller can confirm the RIGHT appointment was claimed;
 * 401 when not signed in, 403 when the phone does not match, 404 when
 * the code is unknown, 409 when another account already owns it.
 */
export function claimAppointment(
	checkinCode: string,
	patientPhone: string,
	signal?: AbortSignal
): Promise<ApiResult<ClaimedAppointment>> {
	return apiFetch<ClaimedAppointment>('/api/v1/patient/appointments/claim', {
		method: 'POST',
		body: { checkin_code: checkinCode, patient_phone: patientPhone },
		signal
	});
}

/**
 * Withdraws the booking consent for one appointment (P-18).
 *
 * The proof is the same two facts as the claim — check-in code AND the
 * phone used at booking — so a stranger who shoulder-surfed the code
 * alone cannot withdraw someone else's consent. The backend answers 200
 * (idempotent: withdrawing twice is still 200), 403 on a phone mismatch,
 * 404 on an unknown code or on an appointment that has no consent row
 * (booked before P-18), 401 when not signed in.
 *
 * Withdrawal stops FUTURE notification sends only. It does not delete
 * the appointment and does not undo processing that already happened —
 * that is a data-subject-rights flow (finding #4 L6), not this button.
 */
export function withdrawConsent(
	checkinCode: string,
	patientPhone: string,
	signal?: AbortSignal
): Promise<ApiResult<{ withdrawn: boolean; withdrawn_at?: string }>> {
	return apiFetch<{ withdrawn: boolean; withdrawn_at?: string }>(
		'/api/v1/patient/appointments/consent/withdraw',
		{
			method: 'POST',
			body: { checkin_code: checkinCode, patient_phone: patientPhone },
			signal
		}
	);
}