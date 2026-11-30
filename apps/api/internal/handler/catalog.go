package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CatalogHandler serves public, unauthenticated catalog data for the
// patient booking flow.  Responses contain only non-sensitive fields: the
// facility identity and its public contact info (address, region, phone),
// plus coordinates and today's opening window when they exist. Bed counts
// stay out: they are operational data an operator maintains by hand, and a
// stale bed count on a public page reads as a live claim about a real
// hospital. The facility type is a public classification, not operational
// data, so it is safe to expose; the exact field set is pinned by
// catalog_test.go.
type CatalogHandler struct {
	pool *pgxpool.Pool
}

// NewCatalogHandler creates a catalog handler backed by a pgx pool.
func NewCatalogHandler(pool *pgxpool.Pool) *CatalogHandler {
	return &CatalogHandler{pool: pool}
}

// publicFacility is the facility shape for the public catalog (P-08).
//
// `type` is the existing facilities.type column, whose values are the
// facility_type enum: 'rumah_sakit' and 'puskesmas'. It is exposed
// verbatim rather than translated here, because the wire value is a
// database enum and the human label belongs in the presentation layer.
// Translating server-side would give the same Indonesian label to an
// English client and would mean the filter had to un-translate it.
//
// The field set is the P-08 catalog contract. Address, kecamatan,
// kabupaten_kota, provinsi, and phone are the facility's public contact
// info — a citizen choosing where to go needs them, and a public health
// facility's address is not private data. That reverses the pre-P-08
// exclusion, deliberately: the old allowlist kept them out on caution, but
// a catalog that hides the address cannot do its job. Deliberately absent,
// and asserted absent in catalog_test.go: total_beds, available_beds, and
// the timestamps.
//
// latitude/longitude are already public through /facilities/nearby.
// distance_km is computed only when the caller supplies ?lat=&lon= (the
// haversine expression is the same one /facilities/nearby orders by).
// today_open/today_close are the day's opening window in WIB "HH:MM"
// (MIN start_time / MAX end_time over the facility's active schedules for
// today, the WIB service day) — absent when the facility has no schedule
// today, which the booking flow already treats as closed (P-03 Q2).
type publicFacility struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	ShortCode     string   `json:"short_code"`
	Type          string   `json:"type"`
	IsActive      bool     `json:"is_active"`
	Address       string   `json:"address"`
	Kecamatan     string   `json:"kecamatan"`
	KabupatenKota string   `json:"kabupaten_kota"`
	Provinsi      string   `json:"provinsi"`
	Phone         string   `json:"phone"`
	Latitude      *float64 `json:"latitude,omitempty"`
	Longitude     *float64 `json:"longitude,omitempty"`
	DistanceKm    *float64 `json:"distance_km,omitempty"`
	TodayOpen     *string  `json:"today_open,omitempty"`
	TodayClose    *string  `json:"today_close,omitempty"`
}

// publicServiceUnit is the minimal service-unit shape for the booking dropdown.
type publicServiceUnit struct {
	ID         string `json:"id"`
	FacilityID string `json:"facility_id"`
	Name       string `json:"name"`
	Code       string `json:"code"`
	IsActive   bool   `json:"is_active"`
}

// publicCoords is the optional citizen position for distance sorting.
// Both values are nil when the caller did not supply ?lat=&lon=.
type publicCoords struct {
	lat, lon float64
}

// parsePublicCoords reads ?lat=&lon= the same way /facilities/nearby does:
// if either is present both must parse and be non-zero, otherwise the
// request is a 400. A coordinate of exactly 0 is rejected like nearby
// rejects it — the equator/prime-meridian edge is not worth a second
// validation rule, and parity with nearby keeps one rule for callers.
func parsePublicCoords(r *http.Request) (publicCoords, bool, error) {
	latStr := r.URL.Query().Get("lat")
	lonStr := r.URL.Query().Get("lon")
	if latStr == "" && lonStr == "" {
		return publicCoords{}, false, nil
	}
	lat, errLat := strconv.ParseFloat(latStr, 64)
	lon, errLon := strconv.ParseFloat(lonStr, 64)
	if errLat != nil || errLon != nil || lat == 0 || lon == 0 {
		return publicCoords{}, false, errors.New("koordinat tidak valid")
	}
	return publicCoords{lat: lat, lon: lon}, true, nil
}

// facilitySelectColumns is the public facility projection shared by the
// list and detail endpoints. The scan order must match the SELECT order
// exactly; latitude/longitude/distance/today_* are nullable, so they scan
// into pointers and are omitted from the wire when absent.
//
// $1/$2 are the optional ?lat/&lon (NULL when the caller did not supply
// them — the distance expression then yields NULL per row), $3 is today in
// WIB (YYYY-MM-DD). The distance expression is the same haversine
// /facilities/nearby orders by; the today window is MIN/MAX over the
// facility's active schedules for today.
const facilitySelectColumns = `f.id, f.name, f.short_code, f.type, f.is_active,
		f.address, f.kecamatan, f.kabupaten_kota, f.provinsi, f.phone,
		f.latitude, f.longitude,
		CASE WHEN $1::double precision IS NULL OR $2::double precision IS NULL THEN NULL
		     ELSE 6371.0 * 2 * ASIN(SQRT(
		       POWER(SIN(RADIANS(f.latitude - $1) / 2), 2) +
		       COS(RADIANS($1)) * COS(RADIANS(f.latitude)) *
		       POWER(SIN(RADIANS(f.longitude - $2) / 2), 2)
		     ))
		END AS distance_km,
		(SELECT to_char(MIN(start_time), 'HH24:MI') FROM practitioner_schedules s
		  WHERE s.facility_id = f.id AND s.is_active = true AND s.schedule_date = $3) AS today_open,
		(SELECT to_char(MAX(end_time), 'HH24:MI') FROM practitioner_schedules s
		  WHERE s.facility_id = f.id AND s.is_active = true AND s.schedule_date = $3) AS today_close`

// scanPublicFacility scans one row of facilitySelectColumns in order.
func scanPublicFacility(rows pgx.Rows) (publicFacility, error) {
	var f publicFacility
	if err := rows.Scan(&f.ID, &f.Name, &f.ShortCode, &f.Type, &f.IsActive,
		&f.Address, &f.Kecamatan, &f.KabupatenKota, &f.Provinsi, &f.Phone,
		&f.Latitude, &f.Longitude, &f.DistanceKm, &f.TodayOpen, &f.TodayClose); err != nil {
		return publicFacility{}, err
	}
	return f, nil
}

// ListPublicFacilities returns active facilities with their public contact
// info (address, region, phone), coordinates, today's opening window, and
// — when ?lat=&lon= is supplied — the distance from the caller, nearest
// first. No authentication required. Demo rows (is_demo = true) are
// excluded: the public catalog must never present demo data as real
// facilities.
func (h *CatalogHandler) ListPublicFacilities(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	coords, hasCoords, err := parsePublicCoords(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Koordinat tidak valid.")
		return
	}
	var lat, lon any
	if hasCoords {
		lat, lon = coords.lat, coords.lon
	}
	today := serviceDayDate(time.Now())

	// Distance is the point when the citizen shared a position: nearest
	// first, facilities without coordinates last. Without a position the
	// catalog stays alphabetical — there is nothing honest to sort by.
	orderBy := "ORDER BY f.name"
	if hasCoords {
		orderBy = "ORDER BY distance_km ASC NULLS LAST, f.name"
	}
	rows, err := h.pool.Query(ctx,
		`SELECT `+facilitySelectColumns+`
		 FROM facilities f
		 WHERE f.is_active = true AND NOT f.is_demo
		 `+orderBy,
		lat, lon, today)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data fasilitas.")
		return
	}
	defer rows.Close()

	var results []publicFacility
	for rows.Next() {
		f, err := scanPublicFacility(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data fasilitas.")
			return
		}
		results = append(results, f)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
}

// publicServiceUnitDetail is one active service unit of a facility with
// today's opening window for that unit. No practitioner name: the
// practitioner catalog (P-12) does not exist yet, and the slot merge is per
// unit (P-03 Q3), so a unit's hours are the honest unit of display.
type publicServiceUnitDetail struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Code        string  `json:"code"`
	Description string  `json:"description"`
	TodayOpen   *string `json:"today_open,omitempty"`
	TodayClose  *string `json:"today_close,omitempty"`
}

// publicFacilityDetail is the /faskes/[id] payload: the public facility
// fields plus its active service units. The embedded publicFacility keeps
// the list and detail shapes identical for the shared fields, so a client
// cannot learn a different address from the two endpoints.
type publicFacilityDetail struct {
	publicFacility
	ServiceUnits []publicServiceUnitDetail `json:"service_units"`
}

// GetPublicFacility returns one active, non-demo facility with its service
// units: GET /api/v1/public/facilities/{id}. No authentication required.
// An unknown id, an inactive facility, or a demo row is a 404 — demo data
// must never be reachable as a real facility through the public surface,
// and an invalid UUID is a 400.
func (h *CatalogHandler) GetPublicFacility(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusBadRequest, "ID fasilitas tidak valid.")
		return
	}
	coords, hasCoords, err := parsePublicCoords(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Koordinat tidak valid.")
		return
	}
	var lat, lon any
	if hasCoords {
		lat, lon = coords.lat, coords.lon
	}
	today := serviceDayDate(time.Now())

	var f publicFacility
	err = h.pool.QueryRow(ctx,
		`SELECT `+facilitySelectColumns+`
		 FROM facilities f
		 WHERE f.id = $4 AND f.is_active = true AND NOT f.is_demo`,
		lat, lon, today, id).Scan(&f.ID, &f.Name, &f.ShortCode, &f.Type, &f.IsActive,
		&f.Address, &f.Kecamatan, &f.KabupatenKota, &f.Provinsi, &f.Phone,
		&f.Latitude, &f.Longitude, &f.DistanceKm, &f.TodayOpen, &f.TodayClose)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Fasilitas tidak ditemukan.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data fasilitas.")
		return
	}

	unitRows, err := h.pool.Query(ctx,
		`SELECT u.id, u.name, COALESCE(u.code, ''), COALESCE(u.description, ''),
			(SELECT to_char(MIN(start_time), 'HH24:MI') FROM practitioner_schedules s
			  WHERE s.service_unit_id = u.id AND s.is_active = true AND s.schedule_date = $2) AS today_open,
			(SELECT to_char(MAX(end_time), 'HH24:MI') FROM practitioner_schedules s
			  WHERE s.service_unit_id = u.id AND s.is_active = true AND s.schedule_date = $2) AS today_close
		 FROM service_units u
		 WHERE u.facility_id = $1 AND u.is_active = true
		 ORDER BY u.name`,
		id, today)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data unit layanan.")
		return
	}
	defer unitRows.Close()

	detail := publicFacilityDetail{publicFacility: f, ServiceUnits: []publicServiceUnitDetail{}}
	for unitRows.Next() {
		var u publicServiceUnitDetail
		if err := unitRows.Scan(&u.ID, &u.Name, &u.Code, &u.Description, &u.TodayOpen, &u.TodayClose); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data unit layanan.")
			return
		}
		detail.ServiceUnits = append(detail.ServiceUnits, u)
	}
	if err := unitRows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal membaca data unit layanan.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    detail,
	})
}

// ListPublicServiceUnits returns active service units for a facility.
// No authentication required.  Accepts optional ?facility_id= filter.
func (h *CatalogHandler) ListPublicServiceUnits(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	facilityID := r.URL.Query().Get("facility_id")

	var rows pgx.Rows
	var err error

	// `code` is nullable in the schema, and most seeded units have no code: it
	// is an operator-assigned shorthand, not an identifier the system needs.
	// Scanning NULL into a plain string aborts the whole response, so one
	// un-coded unit would 500 the booking dropdown for every facility. The
	// wire contract is `code: string`, so the absence is carried as "".
	if facilityID != "" {
		rows, err = h.pool.Query(ctx,
			`SELECT id, facility_id, name, COALESCE(code, ''), is_active
			 FROM service_units
			 WHERE is_active = true AND facility_id = $1
			 ORDER BY name`, facilityID)
	} else {
		rows, err = h.pool.Query(ctx,
			`SELECT id, facility_id, name, COALESCE(code, ''), is_active
			 FROM service_units
			 WHERE is_active = true
			 ORDER BY name`)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data unit layanan.")
		return
	}
	defer rows.Close()

	var results []publicServiceUnit
	for rows.Next() {
		var u publicServiceUnit
		if err := rows.Scan(&u.ID, &u.FacilityID, &u.Name, &u.Code, &u.IsActive); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data unit layanan.")
			return
		}
		results = append(results, u)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    results,
	})
}
