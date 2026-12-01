/**
 * Formats a haversine distance for a citizen.
 *
 * Metres under one kilometre, one decimal of kilometres above it, with the
 * Indonesian decimal comma from the id-ID locale — so "1,2 km" never renders
 * as "1.2 km". The ± prefix is the honesty: a haversine distance is between
 * two coordinates, not a road distance, and the citizen is told so.
 */
export function formatDistanceKm(km: number): string {
	if (km < 1) return `±${Math.round(km * 1000)} m`;
	return `±${km.toLocaleString('id-ID', { maximumFractionDigits: 1 })} km`;
}
