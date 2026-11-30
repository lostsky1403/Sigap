/**
 * T-3B5-04: facility form validation, mirroring `validateCreateFacility` and
 * `validateUpdateFacility` in admin.go.
 *
 * The phone rule deserves a note, because it looks arbitrary and is not.
 *
 * Go rejects a phone containing any of `< > " ' &`:
 *
 *     if strings.ContainsAny(req.Phone, "<>\"'&")
 *
 * These are the characters that break out of an HTML attribute or a text node
 * in the surfaces this data is later rendered into. The API does not escape on
 * the way out because it is not its job to know the consumers — so the
 * restriction lives on input, at the point where the data enters the system,
 * where it is cheap and applies to every future consumer at once.
 *
 * So this is a real rule and the client enforces it, with the server's own
 * message. It is NOT a digit-only or length rule, because the API does not
 * impose one: Indonesian landlines and the `000-000000` placeholder the seed
 * uses both contain characters outside `[0-9]`, and inventing a stricter rule
 * here would reject data the server accepts.
 *
 * The bed rules are enforced on create in full, and on update only for the
 * fields actually present — matching the two Go functions, which is why
 * `validateFacilityForm` takes a mode.
 */

import { facilityTypeLabel } from '$lib/citizen/facilityType';
import type { FacilityInput } from '$lib/api/endpoints/admin';

/** Mirrors validFacilityTypes. */
export const FACILITY_TYPES = ['rumah_sakit', 'puskesmas'] as const;
export type FacilityType = (typeof FACILITY_TYPES)[number];

/**
 * The type choices as an operator reads them.
 *
 * The error used to print the raw enum ("pilih: rumah_sakit, puskesmas") while
 * the select right above it offered "Rumah sakit" / "Puskesmas". An operator
 * who has just been told their choice is invalid is then given two tokens that
 * appear nowhere on screen — a message that cannot be acted on.
 */
function facilityTypeChoices(): string {
	return FACILITY_TYPES.map((t) => facilityTypeLabel(t)).join(', ');
}

/** The exact character set Go's ContainsAny rejects. */
export const FORBIDDEN_PHONE_CHARACTERS = '<>"\'' + '&';

export interface FacilityFormValues {
	name: string;
	type: FacilityType | '';
	address: string;
	kecamatan: string;
	kabupaten_kota: string;
	provinsi: string;
	phone: string;
	/** Kept as a string: a number input that is cleared reports "", not 0. */
	total_beds: string;
	available_beds: string;
	short_code: string;
	/**
	 * Kept as strings like the bed counts: empty means "not set", which the
	 * request builders translate to JSON null, and Go decodes to a nil
	 * *float64 — the column stays NULL and the facility stays out of
	 * /facilities/nearby until both coordinates are set.
	 */
	latitude: string;
	longitude: string;
	/**
	 * False = a real facility, shown in the public catalog and /nearby.
	 * True = a demo/synthetic row, excluded from both by default.
	 */
	is_demo: boolean;
}

export type FacilityFormErrors = Partial<Record<keyof FacilityFormValues, string>>;

export function blankFacility(): FacilityFormValues {
	return {
		name: '',
		type: '',
		address: '',
		kecamatan: '',
		kabupaten_kota: '',
		provinsi: '',
		phone: '',
		total_beds: '0',
		available_beds: '0',
		short_code: '',
		latitude: '',
		longitude: '',
		is_demo: false
	};
}

/** True when the value contains any character Go's ContainsAny rejects. */
export function hasForbiddenPhoneCharacter(value: string): boolean {
	for (const character of FORBIDDEN_PHONE_CHARACTERS) {
		if (value.includes(character)) return true;
	}
	return false;
}

function parseBedCount(value: string): number {
	const trimmed = value.trim();
	if (trimmed === '') return Number.NaN;
	const parsed = Number(trimmed);
	return Number.isInteger(parsed) ? parsed : Number.NaN;
}

/**
 * Parses one coordinate field.
 *
 * Empty means "not set" (undefined), which the request builders send as
 * JSON null — matching Go, where a nil *float64 leaves the column NULL.
 * A lone coordinate is valid on both sides: Go's `validateCoordinates`
 * accepts it, and the row simply stays out of /facilities/nearby until both
 * are set, so the client must not demand the pair.
 */
function parseCoordinate(value: string): number | undefined {
	const trimmed = value.trim();
	if (trimmed === '') return undefined;
	// Indonesian decimal comma: "-6,2088" means the same as "-6.2088".
	// `Number` only understands the dot, so the comma is normalized here
	// rather than rejecting a value the operator wrote correctly.
	const parsed = Number(trimmed.replace(',', '.'));
	return Number.isFinite(parsed) ? parsed : Number.NaN;
}

/**
 * Validates the form.
 *
 * `mode: 'create'` applies the full set the POST handler applies, including the
 * required address fields. `mode: 'update'` applies only what the PATCH handler
 * applies, so an edit that changes one field is not told that six other fields
 * are required — the API does not require them either, and requiring them here
 * would block a legitimate partial update.
 */
export function validateFacilityForm(
	values: FacilityFormValues,
	mode: 'create' | 'update' = 'create'
): FacilityFormErrors {
	const errors: FacilityFormErrors = {};
	const isCreate = mode === 'create';

	if (values.name.trim() === '') {
		errors.name = isCreate
			? 'Nama fasilitas wajib diisi.'
			: 'Nama fasilitas tidak boleh kosong.';
	}

	if (values.type !== '' && !FACILITY_TYPES.includes(values.type as FacilityType)) {
		errors.type = `Tipe fasilitas tidak valid (pilih: ${facilityTypeChoices()}).`;
	} else if (isCreate && values.type === '') {
		errors.type = `Tipe fasilitas tidak valid (pilih: ${facilityTypeChoices()}).`;
	}

	if (isCreate) {
		if (
			values.address.trim() === '' ||
			values.kecamatan.trim() === '' ||
			values.kabupaten_kota.trim() === '' ||
			values.provinsi.trim() === ''
		) {
			// One message for the group, as the server does: naming which of the
			// four was missed would be a guess, and the operator can see all four.
			errors.address =
				'Alamat lengkap (jalan, kecamatan, kabupaten/kota, provinsi) wajib diisi.';
		}
	}

	const total = parseBedCount(values.total_beds);
	const available = parseBedCount(values.available_beds);

	if (isCreate || values.total_beds.trim() !== '') {
		if (Number.isNaN(total)) {
			errors.total_beds = 'Total tempat tidur tidak boleh negatif.';
		} else if (total < 0) {
			errors.total_beds = 'Total tempat tidur tidak boleh negatif.';
		}
	}

	if (isCreate || values.available_beds.trim() !== '') {
		if (Number.isNaN(available)) {
			errors.available_beds = 'Tempat tidur tersedia tidak boleh negatif.';
		} else if (available < 0) {
			errors.available_beds = 'Tempat tidur tersedia tidak boleh negatif.';
		}
	}

	// The cross-field rule only bites when BOTH counts are known, which mirrors
	// the Go condition (`req.TotalBeds != nil && req.AvailableBeds != nil`).
	if (!Number.isNaN(total) && !Number.isNaN(available) && available > total) {
		errors.available_beds = 'Tempat tidur tersedia tidak boleh melebihi total.';
	}

	if (isCreate && values.phone.trim() === '') {
		errors.phone = 'Nomor telepon wajib diisi.';
	} else if (values.phone !== '' && hasForbiddenPhoneCharacter(values.phone)) {
		errors.phone = 'Nomor telepon mengandung karakter tidak valid.';
	}

	if (isCreate && values.short_code.trim() === '') {
		errors.short_code = 'Kode singkat wajib diisi.';
	}

	// The range rule mirrors Go's `validateCoordinates` and the CHECK
	// constraints `facilities_latitude_range` / `facilities_longitude_range`
	// from migration 0016, including the exact messages, so an operator who
	// fixes the client-side error never meets a different server-side one.
	// Coordinates are optional in both modes and a lone one is accepted, so
	// only a field that is actually filled is checked.
	const latitude = parseCoordinate(values.latitude);
	const longitude = parseCoordinate(values.longitude);

	if (latitude !== undefined) {
		if (Number.isNaN(latitude)) {
			errors.latitude = 'Lintang harus berupa angka.';
		} else if (latitude < -90 || latitude > 90) {
			errors.latitude = 'Lintang harus di antara -90 dan 90.';
		}
	}

	if (longitude !== undefined) {
		if (Number.isNaN(longitude)) {
			errors.longitude = 'Bujur harus berupa angka.';
		} else if (longitude < -180 || longitude > 180) {
			errors.longitude = 'Bujur harus di antara -180 dan 180.';
		}
	}

	return errors;
}

export function isFacilityFormValid(
	values: FacilityFormValues,
	mode: 'create' | 'update' = 'create'
): boolean {
	return Object.keys(validateFacilityForm(values, mode)).length === 0;
}

/**
 * Builds the create body.
 *
 * `available_beds` is included because the API's create request declares it and
 * the existing `FacilityInput` type omitted it — a gap that would have made
 * every created facility default its availability to whatever the column's
 * default is, which is not something the operator asked for.
 *
 * Numbers are converted here so the JSON carries ints, matching Go's decode.
 * An empty bed field becomes 0 rather than NaN, because `JSON.stringify(NaN)`
 * produces `null` and Go's `int` decode rejects null with a type error instead
 * of the validation message naming the real problem.
 *
 * Coordinates are the opposite case: an empty field becomes JSON null, which
 * Go decodes to a nil *float64 and the column stays NULL — exactly "no
 * coordinates yet". `is_demo` is always sent (false by default), because a
 * real facility is the default an operator onboards and the column is
 * NOT NULL.
 */
export function toFacilityCreateRequest(values: FacilityFormValues): {
	name: string;
	type: FacilityType;
	address: string;
	kecamatan: string;
	kabupaten_kota: string;
	provinsi: string;
	phone: string;
	total_beds: number;
	available_beds: number;
	short_code: string;
	latitude: number | null;
	longitude: number | null;
	is_demo: boolean;
} {
	return {
		name: values.name.trim(),
		type: values.type as FacilityType,
		address: values.address.trim(),
		kecamatan: values.kecamatan.trim(),
		kabupaten_kota: values.kabupaten_kota.trim(),
		provinsi: values.provinsi.trim(),
		phone: values.phone.trim(),
		total_beds: parseBedCount(values.total_beds) || 0,
		available_beds: parseBedCount(values.available_beds) || 0,
		short_code: values.short_code.trim(),
		latitude: parseCoordinate(values.latitude) ?? null,
		longitude: parseCoordinate(values.longitude) ?? null,
		is_demo: values.is_demo
	};
}

/**
 * Builds the update body from only the fields that changed.
 *
 * A partial update is legal on the server, and sending every field would be
 * wrong in a way that matters: a form that was seeded from a row the operator
 * only meant to rename would also write back the address, the bed counts, and
 * the short code. If the row changed underneath them in the meantime, their
 * edit would silently revert someone else's change. Sending only the diff makes
 * the update mean what it says.
 *
 * One field cannot be cleared this way, and the diff drops it rather than
 * pretending otherwise: a JSON null decodes in Go to a nil *float64, which the
 * PATCH handler reads as "untouched", and a body of only nulls is rejected as
 * "no fields". So clearing a stored coordinate leaves the stored value in
 * place — the page re-reads the row after save and the operator sees the old
 * value still there. Clearing coordinates needs a dedicated API change, not a
 * form that claims it worked.
 */
export function toFacilityUpdateRequest(
	values: FacilityFormValues,
	original: FacilityFormValues
): Partial<FacilityInput> {
	const next = toFacilityCreateRequest(values);
	const before = toFacilityCreateRequest(original);
	const body: Partial<FacilityInput> = {};

	for (const key of Object.keys(next) as (keyof typeof next)[]) {
		if (next[key] !== before[key]) {
			(body as Record<string, string | number | boolean | null>)[key] = next[key];
		}
	}

	// See the block comment above: null means "untouched" to the PATCH
	// handler, so a cleared coordinate must not be sent at all.
	if (body.latitude === null) delete body.latitude;
	if (body.longitude === null) delete body.longitude;

	return body;
}
