<script lang="ts">
	import { RADIUS } from '$lib/design/tokens';
	import { ChevronRight } from 'lucide-svelte';
	import Icon from '$lib/ui/Icon.svelte';
	import { facilityTypeLabel } from '$lib/citizen/facilityType';
	import { formatDistanceKm } from '$lib/citizen/formatDistance';
	import type { PublicFacility } from '$lib/api/types/api';
	import type { CitizenLocation } from '$lib/citizen/usePublicFacilities';

	/**
	 * One catalog row (P-08).
	 *
	 * The row shows what the public catalog now projects: the address, the
	 * phone, the distance from the citizen (only when they shared a
	 * position), and today's opening window. Everything shown is a real
	 * field from the API — the row shows the truth or it does not show it.
	 *
	 * Still absent, deliberately: bed counts (operational data; a stale
	 * public bed count reads as a live claim), live queue, rating, and map.
	 * "Tutup hari ini" is the booking flow's own rule (P-03 Q2: no schedule
	 * that day means the service is closed), not a guess about the building.
	 *
	 * `type` is the one classification shown, because a citizen choosing where
	 * to go needs to tell a district clinic from a hospital. It is the real
	 * database enum, translated through the shared label map — never inferred
	 * from the name, so a facility named "RS Foo" that is registered as a
	 * Puskesmas displays as "Puskesmas".
	 *
	 * The UUID is used for the booking link and keyed list rendering, but never
	 * displayed: a raw identifier is noise to a citizen, and it is not a field
	 * anyone needs to read.
	 */
	export let facility: PublicFacility;

	/**
	 * The citizen's position, when shared on the catalog page. It rides on
	 * the detail link as ?lat=&lon= so the detail page can show the same
	 * distance without asking for the position a second time. Absent means
	 * the catalog is alphabetical and the row shows no distance.
	 */
	export let location: CitizenLocation | null = null;

	/**
	 * Booking preselection.
	 *
	 * `facility_id` is carried as a query parameter on the canonical booking
	 * route so the appointment form can preselect this facility. Booking itself
	 * is Phase 3B3: this phase only preserves the contract by arriving there
	 * with the facility already chosen, which is the difference between a
	 * citizen picking their faskes twice and picking them once.
	 */
	$: bookingHref = `/appointments/new?facility_id=${encodeURIComponent(facility.id)}`;
	$: walkInHref = `/queues/new?facility_id=${encodeURIComponent(facility.id)}`;
	$: detailHref =
		`/faskes/${encodeURIComponent(facility.id)}` +
		(location ? `?lat=${location.lat}&lon=${location.lon}` : '');
	$: typeLabel = facilityTypeLabel(facility.type);

	/**
	 * The address as one line: street, then district and regency/city.
	 * The province is the detail page's, not the row's — three levels of
	 * region in a list row is orientation nobody scans for.
	 */
	$: addressLine = [facility.address, facility.kecamatan, facility.kabupaten_kota]
		.filter((part) => part)
		.join(', ');

	$: distanceText =
		typeof facility.distance_km === 'number'
			? formatDistanceKm(facility.distance_km)
			: null;

	/**
	 * Today's window, in the booking flow's own words. Both ends are
	 * present together or not at all: the API projects them as a pair, so
	 * one without the other would mean a corrupt row, and a corrupt row
	 * must not invent half a window.
	 */
	$: hoursText =
		facility.today_open && facility.today_close
			? `Buka hari ini ${facility.today_open}–${facility.today_close}`
			: 'Tutup hari ini';
</script>

<div class="sigap-facility-row">
	<div class="sigap-facility-row__text">
		<div class="sigap-facility-row__head">
			<a
				class="sigap-facility-row__name"
				href={detailHref}
				aria-label="Lihat detail {facility.name}"
			>
				{facility.name}
			</a>
			{#if facility.short_code}
				<span class="sigap-facility-row__code" style:border-radius={RADIUS.control}>
					{facility.short_code}
				</span>
			{/if}
		</div>
		<p class="sigap-facility-row__type">{typeLabel}</p>
		{#if addressLine}
			<p class="sigap-facility-row__address">{addressLine}</p>
		{/if}
		<p class="sigap-facility-row__meta">
			{#if distanceText}
				<span>{distanceText}</span>
				<span aria-hidden="true"> · </span>
			{/if}
			<span>{hoursText}</span>
		</p>
		{#if facility.phone}
			<a class="sigap-facility-row__phone" href="tel:{facility.phone.replace(/\s+/g, '')}">
				{facility.phone}
			</a>
		{/if}
	</div>

	<div class="sigap-facility-row__actions">
		<a
			class="sigap-facility-row__action"
			href={bookingHref}
			aria-label="Buat janji temu di {facility.name}"
		>
			<span>Buat janji temu</span>
			<Icon icon={ChevronRight} size={16} />
		</a>
		<a
			class="sigap-facility-row__walkin"
			href={walkInHref}
			aria-label="Datang langsung ke {facility.name}"
		>
			<span>Datang langsung</span>
		</a>
	</div>
</div>

<style>
	.sigap-facility-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		padding: 12px 16px;
	}

	.sigap-facility-row__text {
		min-width: 0;
	}

	.sigap-facility-row__head {
		display: flex;
		align-items: center;
		gap: 8px;
	}

	.sigap-facility-row__name {
		min-width: 0;
		font-size: 15px;
		font-weight: 500;
		color: var(--sigap-foreground);
		/* Long facility names wrap instead of overflowing at 390px. */
		overflow-wrap: anywhere;
		text-decoration: none;
	}

	.sigap-facility-row__name:hover {
		color: var(--sigap-primary);
		text-decoration: underline;
	}

	.sigap-facility-row__name:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-facility-row__code {
		flex: none;
		display: inline-flex;
		align-items: center;
		height: 20px;
		padding: 0 6px;
		font-size: 11px;
		font-weight: 500;
		color: var(--sigap-muted);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	/*
		The classification, on its own line under the identity.

		Below the name rather than beside it: at 390px the name and the short
		code already compete for a single row, and a third badge there pushes
		long facility names into two cramped lines. Muted, because it is
		orientation, not the thing the citizen is scanning for — the booking
		action stays the only high-contrast element in the row.
	*/
	.sigap-facility-row__type {
		margin: 2px 0 0;
		font-size: 12px;
		color: var(--sigap-muted);
	}

	/*
		The address and the today line, same muted voice as the type: the
		citizen scans name first, then where it is, then whether it is open
		today. The phone is a link, not plain text, so a tap on a phone dials
		rather than selecting text to copy.
	*/
	.sigap-facility-row__address {
		margin: 2px 0 0;
		font-size: 12px;
		color: var(--sigap-muted);
		overflow-wrap: anywhere;
	}

	.sigap-facility-row__meta {
		margin: 2px 0 0;
		font-size: 12px;
		color: var(--sigap-muted);
	}

	.sigap-facility-row__phone {
		display: inline-block;
		margin-top: 2px;
		font-size: 12px;
		color: var(--sigap-primary);
		text-decoration: none;
	}

	.sigap-facility-row__phone:hover {
		text-decoration: underline;
	}

	.sigap-facility-row__phone:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-facility-row__action {
		flex: none;
		display: inline-flex;
		align-items: center;
		gap: 4px;
		/* Citizen touch floor. */
		min-height: 44px;
		padding: 0 12px;
		font-size: 13px;
		font-weight: 500;
		color: var(--sigap-primary);
		text-decoration: none;
	}

	.sigap-facility-row__action:hover {
		background-color: var(--sigap-canvas);
	}

	.sigap-facility-row__action:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: -2px;
	}

	/*
	 * Two stacked actions on the trailing edge: the filled booking affordance
	 * and, below it, the walk-in path. Stacking rather than placing them side
	 * by side keeps the row narrow enough to avoid forcing the facility name
	 * into a third line at 390px, and the hierarchy is unambiguous — the teal
	 * action is the primary journey, the muted one the alternative.
	 */
	.sigap-facility-row__actions {
		flex: none;
		display: flex;
		flex-direction: column;
		align-items: flex-end;
		gap: 2px;
	}

	.sigap-facility-row__walkin {
		flex: none;
		display: inline-flex;
		align-items: center;
		justify-content: flex-end;
		/* Citizen touch floor, matching the booking action above it. */
		min-height: 44px;
		padding: 0 12px;
		font-size: 13px;
		font-weight: 500;
		color: var(--sigap-muted);
		text-decoration: none;
	}

	.sigap-facility-row__walkin:hover {
		color: var(--sigap-primary);
	}

	.sigap-facility-row__walkin:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: -2px;
	}
</style>
