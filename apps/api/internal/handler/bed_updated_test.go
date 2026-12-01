package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sigap/sigap/apps/api/internal/events"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// P-09: beds_updated_at must move when the bed counts change, and only then.
//
// Before this fix, facilities.last_updated was never written by any Go code
// (only SELECTed by the nearby handler), so the stamp the public API
// returned was the row's creation/seed time. UpdateFacility now sets
// last_updated = NOW() exactly when total_beds or available_beds is in the
// PATCH, and broadcasts a bed_updated SSE event with the stored values.
// A name-only edit must leave both the stamp and the stream untouched.
// ---------------------------------------------------------------------------

func TestFacilityBeds_UpdateMovesStampAndPublishes(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	appUserID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas Kasur"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if err := seedAppUser(ctx, pool, appUserID, "alice-beds"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedUserRoles(ctx, pool, appUserID, facID, []string{"facility.manage"}); err != nil {
		t.Fatalf("seed user_roles: %v", err)
	}

	// Pin the stamp to a known old instant.
	oldStamp := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := pool.Exec(ctx, `UPDATE facilities SET last_updated = $1 WHERE id = $2`, oldStamp, facID); err != nil {
		t.Fatalf("pin last_updated: %v", err)
	}

	// Subscribe before the PATCH so the broadcast cannot slip past us.
	sub := events.Bus.Subscribe()
	defer events.Bus.Unsubscribe(sub)

	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)

	body := `{"available_beds":7}`
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/facilities/"+facID, stringReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.UpdateFacility(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 1. The stamp moved to (approximately) now.
	var stored time.Time
	var available, total int
	if err := pool.QueryRow(ctx,
		`SELECT available_beds, total_beds, last_updated FROM facilities WHERE id = $1`,
		facID).Scan(&available, &total, &stored); err != nil {
		t.Fatalf("read back facility: %v", err)
	}
	if available != 7 || total != 10 {
		t.Errorf("beds = %d/%d, want 7/10", available, total)
	}
	if !stored.After(oldStamp) {
		t.Errorf("last_updated = %v, want after the pinned %v", stored, oldStamp)
	}
	if time.Since(stored) > 60*time.Second {
		t.Errorf("last_updated = %v, want approximately now", stored)
	}

	// 2. A bed_updated event arrived carrying the stored values. Other
	// tests share the global bus, so ignore frames for other facilities.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-sub:
			if f.Event != "bed_updated" {
				continue
			}
			var payload struct {
				FacilityID    string `json:"facility_id"`
				AvailableBeds int    `json:"available_beds"`
				TotalBeds     int    `json:"total_beds"`
				BedsUpdatedAt string `json:"beds_updated_at"`
			}
			if err := json.Unmarshal([]byte(f.Data), &payload); err != nil {
				t.Fatalf("bed_updated payload is not valid JSON: %v", err)
			}
			if payload.FacilityID != facID {
				continue
			}
			if payload.AvailableBeds != 7 || payload.TotalBeds != 10 {
				t.Fatalf("bed_updated payload = %+v, want 7/10", payload)
			}
			stamp, err := time.Parse(time.RFC3339, payload.BedsUpdatedAt)
			if err != nil {
				t.Fatalf("beds_updated_at %q is not RFC3339: %v", payload.BedsUpdatedAt, err)
			}
			if stamp.Sub(stored) > 2*time.Second || stored.Sub(stamp) > 2*time.Second {
				t.Fatalf("beds_updated_at %v differs from stored %v by more than 2s", stamp, stored)
			}
			return
		case <-deadline:
			t.Fatal("no bed_updated event arrived within 2s")
		}
	}
}

func TestFacilityBeds_NameOnlyEditLeavesStampAndStreamAlone(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	appUserID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas Nama"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if err := seedAppUser(ctx, pool, appUserID, "alice-nama"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedUserRoles(ctx, pool, appUserID, facID, []string{"facility.manage"}); err != nil {
		t.Fatalf("seed user_roles: %v", err)
	}

	oldStamp := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := pool.Exec(ctx, `UPDATE facilities SET last_updated = $1 WHERE id = $2`, oldStamp, facID); err != nil {
		t.Fatalf("pin last_updated: %v", err)
	}

	sub := events.Bus.Subscribe()
	defer events.Bus.Unsubscribe(sub)

	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)

	body := `{"name":"Fasilitas Nama Baru"}`
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/facilities/"+facID, stringReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.UpdateFacility(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var stored time.Time
	if err := pool.QueryRow(ctx,
		`SELECT last_updated FROM facilities WHERE id = $1`, facID).Scan(&stored); err != nil {
		t.Fatalf("read back facility: %v", err)
	}
	if !stored.Equal(oldStamp) {
		t.Errorf("last_updated = %v, want the pinned %v (name-only edit)", stored, oldStamp)
	}

	// No bed_updated for this facility within a short window. Frames for
	// other facilities (from parallel tests) are ignored, not failures.
	select {
	case f := <-sub:
		if f.Event == "bed_updated" {
			var payload struct {
				FacilityID string `json:"facility_id"`
			}
			if json.Unmarshal([]byte(f.Data), &payload) == nil && payload.FacilityID == facID {
				t.Errorf("unexpected bed_updated event for a name-only edit: %s", f.Data)
			}
		}
	case <-time.After(300 * time.Millisecond):
		// Expected: silence.
	}
}

func TestFacilityBeds_ListReturnsBedsUpdatedAt(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facID := uuid.NewString()
	appUserID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facID, "Fasilitas Daftar"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if err := seedAppUser(ctx, pool, appUserID, "alice-daftar"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedUserRoles(ctx, pool, appUserID, facID, []string{"facility.read"}); err != nil {
		t.Fatalf("seed user_roles: %v", err)
	}

	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/facilities", nil)
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.ListFacilities(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []struct {
			ID            string  `json:"id"`
			BedsUpdatedAt *string `json:"beds_updated_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	for _, f := range body.Data {
		if f.ID == facID {
			if f.BedsUpdatedAt == nil || *f.BedsUpdatedAt == "" {
				t.Errorf("list row for %s has no beds_updated_at", facID)
			}
			return
		}
	}
	t.Errorf("facility %s not in list response", facID)
}
