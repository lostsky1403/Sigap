<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/stores';
	import { apiFetch } from '$lib/api/client';
	import { isAbort, type ApiError } from '$lib/api/errors';
	import type { PublicFacilityDetail } from '$lib/api/types/api';
	import { facilityTypeLabel } from '$lib/citizen/facilityType';
	import { formatDistanceKm } from '$lib/citizen/formatDistance';
	import CitizenLocationButton from '$lib/citizen/CitizenLocationButton.svelte';
	import type { CitizenLocation } from '$lib/citizen/usePublicFacilities';
	import Skeleton from '$lib/ui/Skeleton.svelte';
	import EmptyState from '$lib/ui/EmptyState.svelte';
	import ErrorState from '$lib/ui/ErrorState.svelte';
	import Button from '$lib/ui/Button.svelte';
	import PageHeader from '$lib/ui/PageHeader.svelte';
	import { hasSession as readHasSession } from '$lib/stores/session';
	import { RADIUS } from '$lib/design/tokens';
	import { FolderSearch, CloudOff, ArrowLeft } from 'lucide-svelte';

	/**
	 * /faskes/[id] — one facility, in full (P-08).
	 *
	 * Four states, mirroring the catalog's discipline: loading, ready,
	 * not-found (a 404 is its own state with its own guidance — nothing is
	 * broken, the id simply does not resolve), and error with retry. An
	 * abort is a navigation, not a result, and leaves the state alone.
	 *
	 * The position comes from the URL (?lat=&lon=, carried by the catalog
	 * row's detail link) or from the button below, which reads it once on
	 * tap. Without a position there is no distance line — a distance
	 * without a position to measure from would be invented.
	 *
	 * Hours are per unit, from today's schedules (P-03 Q2: no schedule
	 * today means closed). No practitioner names: the practitioner catalog
	 * (P-12) does not exist yet. No bed counts: operational data, and a
	 * stale public bed count reads as a live claim.
	 */

	type DetailState = 'loading' | 'ready' | 'not-found' | 'error';

	const facilityId: string = $page.params.id ?? '';

	function coordsFromUrl(): CitizenLocation | null {
		const lat = Number($page.url.searchParams.get('lat'));
		const lon = Number($page.url.searchParams.get('lon'));
		if (!Number.isFinite(lat) || !Number.isFinite(lon) || lat === 0 || lon === 0) {
			return null;
		}
		return { lat, lon };
	}

	let state: DetailState = 'loading';
	let facility: PublicFacilityDetail | null = null;
	let error: ApiError | null = null;
	let location: CitizenLocation | null = coordsFromUrl();
	let locationError: string | null = null;
	let controller: AbortController | null = null;

	$: hasSession = readHasSession();
	$: bookingHref = `/appointments/new?facility_id=${encodeURIComponent(facilityId)}`;
	$: walkInHref = `/queues/new?facility_id=${encodeURIComponent(facilityId)}`;
	$: typeLabel = facility ? facilityTypeLabel(facility.type) : '';
	$: distanceText =
		facility && typeof facility.distance_km === 'number'
			? `${formatDistanceKm(facility.distance_km)} dari lokasimu`
			: null;
	$: addressLines = facility
		? [facility.address, facility.kecamatan, facility.kabupaten_kota, facility.provinsi].filter(
				(part) => part
			)
		: [];
	$: overallHours =
		facility && facility.today_open && facility.today_close
			? `Buka hari ini ${facility.today_open}–${facility.today_close}`
			: 'Tutup hari ini';

	function unitHours(unit: PublicFacilityDetail['service_units'][number]): string {
		return unit.today_open && unit.today_close
			? `${unit.today_open}–${unit.today_close}`
			: 'Tutup hari ini';
	}

	async function load() {
		controller?.abort();
		const next = new AbortController();
		controller = next;
		state = 'loading';
		error = null;

		const result = await apiFetch<PublicFacilityDetail>(
			`/api/v1/public/facilities/${encodeURIComponent(facilityId)}`,
			{
				signal: next.signal,
				query: location ? { lat: location.lat, lon: location.lon } : undefined
			}
		);
		if (result.ok) {
			// apiFetch already unwraps the {success, data} envelope: result.data
			// IS the facility. Unwrapping a second time would set facility to
			// undefined and render the ready branch empty.
			facility = result.data;
			state = 'ready';
			return;
		}
		if (isAbort(result.error)) return;
		if (result.error.kind === 'not_found') {
			state = 'not-found';
			return;
		}
		error = result.error;
		state = 'error';
	}

	function onLocation(next: CitizenLocation) {
		locationError = null;
		location = next;
		void load();
	}

	function onLocationError(message: string) {
		locationError = message;
	}

	function backToCatalog() {
		void goto('/faskes');
	}

	onMount(() => {
		void load();
		return () => controller?.abort();
	});

	onDestroy(() => controller?.abort());
</script>

<svelte:head>
	<title>{facility ? facility.name : 'Detail faskes'} — Sigap</title>
</svelte:head>

<div class="sigap-page sigap-page--tight sigap-facility-detail">
	{#if state === 'loading'}
		<PageHeader rule="compact" title="Memuat detail faskes…" description="" />
		<div
			class="sigap-facility-detail__status"
			role="status"
			aria-busy="true"
			aria-live="polite"
		>
			<div class="sigap-facility-detail__skeletons" style:border-radius={RADIUS.panel}>
				<Skeleton width="60%" height="20px" />
				<Skeleton width="40%" height="13px" />
				<Skeleton width="100%" height="13px" />
				<Skeleton width="80%" height="13px" />
			</div>
		</div>
	{:else if state === 'not-found'}
		<PageHeader rule="compact" title="Detail faskes" description="" />
		<EmptyState
			title="Faskes tidak ditemukan"
			description="Tautan yang Anda buka tidak mengarah ke faskes yang aktif. Faskes mungkin sudah dinonaktifkan atau tautannya sudah tidak berlaku."
			icon={FolderSearch}
			actionLabel="Kembali ke daftar faskes"
			onAction={backToCatalog}
		/>
	{:else if state === 'error' && error}
		<PageHeader rule="compact" title="Detail faskes" description="" />
		<ErrorState
			{error}
			{hasSession}
			icon={CloudOff}
			onRetry={() => void load()}
			retryLabel="Coba lagi"
		/>
	{:else if facility}
		<PageHeader
			rule="compact"
			title={facility.name}
			description={`${typeLabel}${facility.short_code ? ` · ${facility.short_code}` : ''}`}
		/>

		<section
			class="sigap-facility-detail__section"
			aria-labelledby="sigap-facility-detail-address-title"
		>
			<h2 id="sigap-facility-detail-address-title">Alamat &amp; kontak</h2>
			<address class="sigap-facility-detail__address">
				{#each addressLines as line (line)}
					<span>{line}</span>
				{/each}
			</address>
			{#if facility.phone}
				<p class="sigap-facility-detail__phone">
					Telepon:
					<a href="tel:{facility.phone.replace(/\s+/g, '')}">{facility.phone}</a>
				</p>
			{/if}
			{#if distanceText}
				<p class="sigap-facility-detail__distance">{distanceText}</p>
			{:else}
				<div class="sigap-facility-detail__location">
					<CitizenLocationButton
						{onLocation}
						onError={onLocationError}
						disabled={false}
					/>
				</div>
				{#if locationError}
					<p class="sigap-facility-detail__location-error" role="status">
						{locationError}
					</p>
				{/if}
			{/if}
		</section>

		<section
			class="sigap-facility-detail__section"
			aria-labelledby="sigap-facility-detail-hours-title"
		>
			<h2 id="sigap-facility-detail-hours-title">Jadwal hari ini</h2>
			<p class="sigap-facility-detail__overall">{overallHours}</p>
			{#if facility.service_units.length === 0}
				<p class="sigap-facility-detail__empty-units">
					Belum ada unit layanan yang aktif di faskes ini.
				</p>
			{:else}
				<ul class="sigap-facility-detail__units">
					{#each facility.service_units as unit (unit.id)}
						<li class="sigap-facility-detail__unit">
							<span class="sigap-facility-detail__unit-name">
								{unit.name}{unit.code ? ` (${unit.code})` : ''}
							</span>
							<span class="sigap-facility-detail__unit-hours">{unitHours(unit)}</span>
						</li>
					{/each}
				</ul>
				<p class="sigap-facility-detail__hours-note">
					Jam di atas berasal dari jadwal hari ini. Bila suatu unit tidak punya
					jadwal hari ini, unit itu tutup hari ini.
				</p>
			{/if}
		</section>

		<div class="sigap-facility-detail__actions">
			<Button variant="primary" onClick={() => void goto(bookingHref)}>
				Buat janji temu
			</Button>
			<Button variant="secondary" onClick={() => void goto(walkInHref)}>
				Datang langsung
			</Button>
		</div>

		<div class="sigap-facility-detail__back">
			<Button variant="ghost" icon={ArrowLeft} onClick={backToCatalog}>
				Kembali ke daftar faskes
			</Button>
		</div>
	{/if}
</div>

<style>
	.sigap-facility-detail__status {
		margin-top: var(--sigap-space-4);
	}

	.sigap-facility-detail__skeletons {
		display: flex;
		flex-direction: column;
		gap: 12px;
		padding: var(--sigap-space-4);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
	}

	.sigap-facility-detail__section {
		margin-top: var(--sigap-space-4);
		padding: var(--sigap-space-4);
		background-color: var(--sigap-surface);
		border: 1px solid var(--sigap-border-subtle);
		border-radius: var(--sigap-radius-panel);
	}

	.sigap-facility-detail__section h2 {
		margin: 0 0 8px;
		font-size: 14px;
		font-weight: 600;
		color: var(--sigap-foreground);
	}

	.sigap-facility-detail__address {
		display: flex;
		flex-direction: column;
		font-style: normal;
		font-size: 13px;
		line-height: 1.5;
		color: var(--sigap-foreground);
		overflow-wrap: anywhere;
	}

	.sigap-facility-detail__phone,
	.sigap-facility-detail__distance,
	.sigap-facility-detail__overall {
		margin: 8px 0 0;
		font-size: 13px;
		color: var(--sigap-muted);
	}

	.sigap-facility-detail__phone a {
		color: var(--sigap-primary);
		text-decoration: none;
	}

	.sigap-facility-detail__phone a:hover {
		text-decoration: underline;
	}

	.sigap-facility-detail__phone a:focus-visible {
		outline: 2px solid var(--sigap-primary);
		outline-offset: 2px;
	}

	.sigap-facility-detail__location {
		margin-top: 12px;
	}

	.sigap-facility-detail__location-error {
		margin: 8px 0 0;
		font-size: 12px;
		color: var(--sigap-muted);
	}

	.sigap-facility-detail__empty-units,
	.sigap-facility-detail__hours-note {
		margin: 8px 0 0;
		font-size: 12px;
		color: var(--sigap-muted);
	}

	.sigap-facility-detail__units {
		margin: 8px 0 0;
		padding: 0;
		list-style: none;
	}

	.sigap-facility-detail__unit {
		display: flex;
		align-items: baseline;
		justify-content: space-between;
		gap: 12px;
		padding: 8px 0;
		font-size: 13px;
	}

	.sigap-facility-detail__unit + .sigap-facility-detail__unit {
		border-top: 1px solid var(--sigap-border-subtle);
	}

	.sigap-facility-detail__unit-name {
		min-width: 0;
		color: var(--sigap-foreground);
		overflow-wrap: anywhere;
	}

	.sigap-facility-detail__unit-hours {
		flex: none;
		color: var(--sigap-muted);
	}

	.sigap-facility-detail__actions {
		display: flex;
		flex-wrap: wrap;
		gap: 8px;
		margin-top: var(--sigap-space-4);
	}

	.sigap-facility-detail__back {
		margin-top: var(--sigap-space-3);
	}
</style>
