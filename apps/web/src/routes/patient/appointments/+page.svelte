<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import PageHeader from '$lib/ui/PageHeader.svelte';
	import LoadingState from '$lib/ui/LoadingState.svelte';
	import EmptyState from '$lib/ui/EmptyState.svelte';
	import ErrorState from '$lib/ui/ErrorState.svelte';
	import UnauthPanel from '$lib/ui/UnauthPanel.svelte';
	import StatusBadge from '$lib/ui/StatusBadge.svelte';
	import Button from '$lib/ui/Button.svelte';
	import Dialog from '$lib/ui/Dialog.svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { CalendarX } from 'lucide-svelte';
	import { claimAppointment, listMyAppointments } from '$lib/api/endpoints/patient';
	import { cancelAppointmentByCode } from '$lib/api/endpoints/citizen';
	import { describe, type ApiError } from '$lib/api/errors';
	import { formatDateTime } from '$lib/domain/format';
	import {
		normalizeLookupCode,
		validateLookupCode,
		validatePhone
	} from '$lib/citizen/citizenFlow';
	import { APPOINTMENT_STATUS_LABEL, appointmentTone } from '$lib/domain/status';
	import type { AppointmentStatus, ClaimedAppointment, MyAppointment } from '$lib/api/types/api';
	import type { PageData } from './$types';

	export let data: PageData;

	/**
	 * /patient/appointments — "Janji Saya".
	 *
	 * The account-scoped counterpart to the code-keyed status page. There is no
	 * input and no check-in code: the list is whatever the authenticated citizen
	 * account owns, resolved server-side. A code never drives this list.
	 *
	 * Five states are reachable and each has a distinct presentation:
	 *   - loading: the first fetch is in flight;
	 *   - unauthorized: there is no session, so there is nothing to show;
	 *   - expired: a session exists but the backend rejected it (a 401);
	 *   - failure: the request failed for a network/server reason;
	 *   - ready: a successful list, which is either empty or rendered.
	 *
	 * Cancel is wired to the code-keyed cancel endpoint, but only for the
	 * citizen's OWN scheduled appointments — and the server re-checks ownership
	 * on that endpoint anyway, so the button here is a convenience, not an
	 * authorization decision.
	 */

	/** The one session fact the client is allowed to know: whether a valid
	 * session cookie existed server-side. From layout data, not from the client
	 * store (which this branch never populates). */
	$: hasSession = data.hasSession ?? false;

	type View = 'loading' | 'unauthorized' | 'expired' | 'failure' | 'ready';

	let view: View = 'loading';
	let appointments: MyAppointment[] = [];
	let error: ApiError | null = null;

	async function load(): Promise<void> {
		view = 'loading';
		error = null;
		const result = await listMyAppointments();
		if (result.ok) {
			appointments = result.data;
			view = 'ready';
		} else {
			error = result.error;
			// The SERVER is authoritative: an unauthenticated request 401s here the
			// same as a missing session. `hasSession` (from server layout data) only
			// distinguishes an expired real session from a missing one; the fetch is
			// never skipped client-side, so the dev citizen actor (forwarded by the
			// proxy) still reaches the account list rather than a decorative gate.
			if (result.error.kind === 'unauthorized') {
				view = hasSession ? 'expired' : 'unauthorized';
			} else {
				view = 'failure';
			}
		}
	}

	onMount(() => {
		void load();

		const params = new URLSearchParams(window.location.search);
		const handedOver = params.get('code');
		if (!handedOver) return;
		claimCode = handedOver;
		params.delete('code');
		const rest = params.toString();
		window.history.replaceState(
			null,
			'',
			`${window.location.pathname}${rest ? `?${rest}` : ''}${window.location.hash}`
		);
	});

	/**
	 * Cancel state, orthogonal to the list.
	 *
	 * `cancelTarget` doubles as the dialog-open signal: null means closed, a
	 * value means open and names the appointment whose code will be posted.
	 */
	let cancelTarget: MyAppointment | null = null;
	let cancelling = false;
	let cancelError: ApiError | null = null;

	function openCancel(appt: MyAppointment) {
		cancelTarget = appt;
		cancelError = null;
	}

	function closeCancel() {
		if (cancelling) return;
		cancelTarget = null;
		cancelError = null;
	}

	async function confirmCancel(): Promise<void> {
		if (!cancelTarget || cancelling) return;
		cancelling = true;
		cancelError = null;
		const result = await cancelAppointmentByCode(cancelTarget.checkin_code);
		cancelling = false;
		if (result.ok) {
			cancelTarget = null;
			// Refresh rather than locally slice: the server decided the new state.
			await load();
		} else {
			cancelError = result.error;
		}
	}

	function canCancel(status: AppointmentStatus): boolean {
		// The backend only permits the citizen-controlled transition out of
		// 'scheduled'. Everything else is staff's to handle.
		return status === 'scheduled';
	}

	function statusLabel(status: AppointmentStatus): string {
		return APPOINTMENT_STATUS_LABEL[status];
	}

	$: cancelMessage = cancelError ? describe(cancelError, hasSession) : '';

	/**
	 * Claim (P-14): link an appointment booked anonymously — before the
	 * citizen registered — into this account, by its check-in code plus
	 * the phone number used at booking.
	 *
	 * The code is prefilled when another screen hands it over in `?code=`
	 * (the status page links here that way), then stripped from the URL
	 * immediately: a check-in code is a bearer <redacted>, and leaving it in
	 * the address bar would persist it in history and in the Referer
	 * header of outbound requests.
	 *
	 * Client validation mirrors the server's (code shape, 10–15 phone
	 * digits); the server is still authoritative, and its error is shown
	 * verbatim through describe() — including the honest 403 when the
	 * phone does not match and the 409 when another account owns the
	 * appointment. On success the list reloads from the server, and the
	 * confirmation names the facility and time so the citizen can see
	 * the RIGHT appointment was claimed.
	 */
	let claimCode = '';
	let claimPhone = '';
	let claimCodeError = '';
	let claimPhoneError = '';
	let claiming = false;
	let claimError: ApiError | null = null;
	let claimed: ClaimedAppointment | null = null;

	$: claimMessage = claimError ? describe(claimError, hasSession) : '';

	async function submitClaim(): Promise<void> {
		if (claiming) return;
		claimCodeError = validateLookupCode(claimCode);
		claimPhoneError = validatePhone(claimPhone);
		claimError = null;
		claimed = null;
		if (claimCodeError || claimPhoneError) return;
		claiming = true;
		const result = await claimAppointment(normalizeLookupCode(claimCode), claimPhone);
		claiming = false;
		if (result.ok) {
			claimed = result.data;
			claimCode = '';
			claimPhone = '';
			// Refresh rather than locally appending: the server decided
			// the new state, and the list is the source of truth.
			await load();
		} else {
			claimError = result.error;
		}
	}
</script>

<svelte:head>
	<title>Janji Saya — Sigap</title>
</svelte:head>

<div class="sigap-page sigap-page--tight sigap-janjisaya">
	<PageHeader
		rule="compact"
		title="Janji saya"
		description="Daftar janji temu yang terdaftar pada akun Anda, dari yang paling baru."
	/>

	{#if view === 'loading'}
		<LoadingState label="Memuat janji temu Anda" showLabel />
	{:else if view === 'unauthorized'}
		<UnauthPanel
			title="Silakan masuk"
			description="Masuk terlebih dahulu untuk melihat daftar janji temu Anda."
			signInHref="/auth/login"
			signInLabel="Masuk"
		/>
	{:else if view === 'expired'}
		<UnauthPanel
			title="Sesi berakhir"
			description="Sesi Anda telah berakhir. Silakan masuk kembali untuk melihat janji temu Anda."
			signInHref="/auth/login"
			signInLabel="Masuk kembali"
		/>
	{:else if view === 'failure' && error}
		<ErrorState {error} {hasSession} onRetry={() => void load()} retryLabel="Muat ulang" />
	{:else if appointments.length === 0}
		<EmptyState
			title="Belum ada janji temu"
			description="Anda belum memiliki janji temu. Mulai dengan membuat janji temu baru di faskes terdekat."
			icon={CalendarX}
			actionLabel="Buat janji temu"
			onAction={() => goto('/appointments/new')}
		/>
	{:else}
		<section class="sigap-janjisaya__list" aria-label="Daftar janji temu Anda">
			{#each appointments as appt (appt.id)}
				<article class="sigap-janjisaya__card" style:border-radius={RADIUS.panel}>
					<div class="sigap-janjisaya__card-main">
						<h2 class="sigap-janjisaya__facility">{appt.facility_name}</h2>
						{#if appt.service_unit_name}
							<p class="sigap-janjisaya__unit">{appt.service_unit_name}</p>
						{/if}
						<p class="sigap-janjisaya__time">{formatDateTime(appt.appointment_time)}</p>
					</div>
					<div class="sigap-janjisaya__card-side">
						<StatusBadge
							label={statusLabel(appt.appointment_status)}
							tone={appointmentTone(appt.appointment_status)}
						/>
						{#if canCancel(appt.appointment_status)}
							<Button
								variant="danger"
								label="Batalkan"
								onClick={() => openCancel(appt)}
							/>
						{/if}
					</div>
				</article>
			{/each}
		</section>
	{/if}

	<!--
		Claim (P-14): link an appointment booked anonymously — before the
		citizen registered — into this account. Shown only once the list
		loaded (ready), so a citizen who is not signed in never sees a
		form the server would 401: the unauthorized/expired states above
		already explain that sign-in comes first.

		The proof is the check-in code plus the phone number used at
		booking. The code alone is not enough: it is a bearer <redacted> that
		can be shoulder-surfed, and a claim also transfers the cancel
		lock, so the phone is what stops a stranger from locking the
		real patient out of their own visit. The copy says so plainly
		instead of letting a 403 arrive unexplained.
	-->
	{#if view === 'ready'}
		<section
			class="sigap-janjisaya__claim"
			aria-label="Tautkan janji temu lama"
			style:border-radius={RADIUS.panel}
		>
			<h2 class="sigap-janjisaya__claim-title">Punya janji temu dari sebelum mendaftar?</h2>
			<p class="sigap-janjisaya__claim-body">
				Janji temu yang dibuat tanpa akun tidak muncul di daftar ini. Masukkan kode
				check-in dan nomor HP yang dipakai saat membuat janji temu untuk menautkannya
				ke akun Anda. Kode saja tidak cukup — nomor HP memastikan hanya yang membuat
				janji temu yang bisa menautkannya.
			</p>
			<form novalidate on:submit|preventDefault={() => void submitClaim()}>
				<Field
					id="sigap-claim-code"
					label="Kode check-in"
					required
					error={claimCodeError}
					helper="Enam karakter, dari halaman konfirmasi janji temu Anda."
				>
					<Input
						id="sigap-claim-code"
						bind:value={claimCode}
						describedBy={claimCodeError ? 'sigap-claim-code-error' : ''}
						invalid={Boolean(claimCodeError)}
						placeholder="Contoh: AB24CD"
						autocomplete="off"
						disabled={claiming}
					/>
				</Field>
				<Field
					id="sigap-claim-phone"
					label="Nomor HP saat booking"
					required
					error={claimPhoneError}
					helper="Nomor yang sama dengan yang dipakai saat membuat janji temu."
				>
					<Input
						id="sigap-claim-phone"
						bind:value={claimPhone}
						describedBy={claimPhoneError ? 'sigap-claim-phone-error' : ''}
						invalid={Boolean(claimPhoneError)}
						placeholder="Contoh: 081234567890"
						autocomplete="tel"
						disabled={claiming}
						type="tel"
						inputmode="tel"
					/>
				</Field>
				{#if claimMessage}
					<p class="sigap-janjisaya__claim-error" role="alert">{claimMessage}</p>
				{/if}
				{#if claimed}
					<p class="sigap-janjisaya__claim-success" role="status">
						Janji temu di {claimed.facility_name} pada {formatDateTime(
							claimed.appointment_time
						)} berhasil ditautkan ke akun Anda.
					</p>
				{/if}
				<Button type="submit" disabled={claiming}>
					{claiming ? 'Menautkan…' : 'Tautkan ke akun saya'}
				</Button>
			</form>
		</section>
	{/if}

	<Dialog
		open={cancelTarget !== null}
		title="Batalkan janji temu"
		description={
			cancelTarget
				? 'Janji temu di ' +
				  cancelTarget.facility_name +
				  ' pada ' +
				  formatDateTime(cancelTarget.appointment_time) +
				  ' akan dibatalkan. Tindakan ini tidak dapat dibatalkan.'
				: ''
		}
		onClose={closeCancel}
	>
		{#if cancelMessage}
			<p class="sigap-janjisaya__cancel-error" role="alert">{cancelMessage}</p>
		{/if}
		<svelte:fragment slot="footer">
			<Button variant="ghost" label="Kembali" onClick={closeCancel} disabled={cancelling} />
			<Button
				variant="danger"
				label={cancelling ? 'Membatalkan…' : 'Ya, batalkan'}
				onClick={() => void confirmCancel()}
				disabled={cancelling}
			/>
		</svelte:fragment>
	</Dialog>
</div>

<style>
	.sigap-janjisaya__list {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-3);
	}

	.sigap-janjisaya__card {
		display: flex;
		align-items: flex-start;
		justify-content: space-between;
		gap: 16px;
		padding: 16px;
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-janjisaya__card-main {
		display: flex;
		flex-direction: column;
		gap: 4px;
		min-width: 0;
	}

	.sigap-janjisaya__facility {
		margin: 0;
		font-size: 16px;
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-janjisaya__unit {
		margin: 0;
		font-size: 14px;
		color: var(--sigap-muted);
	}

	.sigap-janjisaya__time {
		margin: 0;
		font-size: 13px;
		color: var(--sigap-muted);
	}

	.sigap-janjisaya__card-side {
		display: flex;
		flex-direction: column;
		align-items: flex-end;
		gap: 8px;
		flex-shrink: 0;
	}

	.sigap-janjisaya__cancel-error {
		margin: 0;
		font-size: 14px;
		line-height: 1.5;
		color: var(--sigap-danger);
	}

	.sigap-janjisaya__claim {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-3);
		margin-top: var(--sigap-space-5);
		padding: 16px;
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-janjisaya__claim-title {
		margin: 0;
		font-size: 16px;
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-janjisaya__claim-body {
		margin: 0;
		font-size: 14px;
		line-height: 1.6;
		color: var(--sigap-muted);
	}

	.sigap-janjisaya__claim form {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-3);
	}

	.sigap-janjisaya__claim-error {
		margin: 0;
		font-size: 14px;
		line-height: 1.5;
		color: var(--sigap-danger);
	}

	.sigap-janjisaya__claim-success {
		margin: 0;
		font-size: 14px;
		line-height: 1.5;
		color: var(--sigap-success);
	}

	@media (max-width: 480px) {
		.sigap-janjisaya__card {
			flex-direction: column;
		}

		.sigap-janjisaya__card-side {
			flex-direction: row;
			align-items: center;
			justify-content: space-between;
			width: 100%;
		}
	}
</style>