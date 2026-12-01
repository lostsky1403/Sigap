<script lang="ts">
	import Button from '$lib/ui/Button.svelte';
	import { MapPin } from 'lucide-svelte';
	import type { CitizenLocation } from '$lib/citizen/usePublicFacilities';

	/**
	 * "Pakai lokasi saya" — the one place the citizen's position is read.
	 *
	 * The position is read exactly once, on tap, from the browser
	 * geolocation API. It is never read on page load, never stored anywhere
	 * (no localStorage, no sessionStorage, no cookie), and never sent to
	 * anyone but the same-origin catalog proxy as ?lat=&lon= for that one
	 * request. Denying the permission is an ordinary outcome, not an error
	 * state: the caller shows the message and the catalog stays
	 * alphabetical.
	 *
	 * `navigator.geolocation` is absent in some browsers and in jsdom, so
	 * that case is a message, not a crash. The 10-second timeout keeps a
	 * stalled GPS read from holding the button forever.
	 */
	export let onLocation: (location: CitizenLocation) => void;
	export let onError: (message: string) => void;
	export let disabled: boolean = false;

	let locating = false;

	function messageFor(error: GeolocationPositionError): string {
		if (error.code === error.PERMISSION_DENIED) {
			return 'Izin lokasi ditolak. Katalog tetap diurutkan berdasarkan nama.';
		}
		if (error.code === error.POSITION_UNAVAILABLE) {
			return 'Lokasi tidak dapat ditentukan saat ini. Coba lagi nanti.';
		}
		if (error.code === error.TIMEOUT) {
			return 'Pembacaan lokasi kehabisan waktu. Coba lagi.';
		}
		return 'Lokasi tidak dapat dibaca saat ini.';
	}

	function requestLocation() {
		if (locating || disabled) return;
		if (!('geolocation' in navigator)) {
			onError('Peramban ini tidak mendukung pembacaan lokasi.');
			return;
		}
		locating = true;
		navigator.geolocation.getCurrentPosition(
			(position) => {
				locating = false;
				onLocation({
					lat: position.coords.latitude,
					lon: position.coords.longitude
				});
			},
			(error) => {
				locating = false;
				onError(messageFor(error));
			},
			{ timeout: 10000 }
		);
	}
</script>

<Button
	variant="secondary"
	icon={MapPin}
	disabled={disabled || locating}
	onClick={requestLocation}
>
	{locating ? 'Membaca lokasi…' : 'Pakai lokasi saya'}
</Button>
