package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRegistry_PHIRoutesHavePolicy is the seed of the Phase-1 CI gate: every
// route that serves PHI MUST declare a non-empty RequiredPolicy.
func TestRegistry_PHIRoutesHavePolicy(t *testing.T) {
	if len(Registry) == 0 {
		t.Fatal("route registry is empty")
	}
	for _, rt := range Registry {
		if rt.PHI && rt.RequiredPolicy == "" {
			t.Errorf("PHI route %s %s has empty RequiredPolicy", rt.Method, rt.Path)
		}
	}
}

// TestRegistry_NoEmptyFields guards against malformed declarations.
func TestRegistry_NoEmptyFields(t *testing.T) {
	for i, rt := range Registry {
		if rt.Method == "" || rt.Path == "" {
			t.Errorf("registry[%d] has empty Method or Path: %+v", i, rt)
		}
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/api/v1/queues/generate", true},
		{http.MethodGet, "/api/v1/queues/generate", false},      // wrong method
		{http.MethodGet, "/api/v1/records/081234567890", false}, // PHI route removed (AUDIT-803)
		{http.MethodGet, "/api/v1/facilities/nearby", true},
		{http.MethodGet, "/api/v1/public/facilities", true},
		{http.MethodGet, "/api/v1/public/service-units", true},
		{http.MethodGet, "/api/v1/public/schedules", true},
		// P-14: claim. A route on the mux but not in the Registry is
		// answered 401 by DenyByDefault (P-03), so this is pinned here.
		{http.MethodPost, "/api/v1/patient/appointments/claim", true},
		{http.MethodGet, "/api/v1/patient/appointments/claim", false}, // POST-only
		{http.MethodGet, "/api/v1/admin/facilities", true},
		{http.MethodGet, "/api/v1/admin/facilities/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPost, "/api/v1/admin/facilities", true},
		{http.MethodPatch, "/api/v1/admin/facilities/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodGet, "/api/v1/admin/queues", true},
		{http.MethodGet, "/api/v1/admin/queues/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPatch, "/api/v1/admin/queues/550e8400-e29b-41d4-a716-446655440000/status", true},
		{http.MethodGet, "/api/v1/admin/service-units", true},
		{http.MethodGet, "/api/v1/admin/service-units/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPost, "/api/v1/admin/service-units", true},
		{http.MethodPatch, "/api/v1/admin/service-units/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodGet, "/api/v1/admin/schedules", true},
		{http.MethodGet, "/api/v1/admin/schedules/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPost, "/api/v1/admin/schedules", true},
		{http.MethodPatch, "/api/v1/admin/schedules/550e8400-e29b-41d4-a716-446655440000", true},
		// P-12: practitioner catalog. A route on the mux but not in the
		// Registry is answered 401 by DenyByDefault (P-03), so these are
		// pinned here, with their policies in TestRegistry_P12Policies.
		{http.MethodGet, "/api/v1/admin/practitioners", true},
		{http.MethodGet, "/api/v1/admin/practitioners/options", true},
		{http.MethodGet, "/api/v1/admin/practitioners/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPost, "/api/v1/admin/practitioners", true},
		{http.MethodPatch, "/api/v1/admin/practitioners/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodDelete, "/api/v1/admin/practitioners/550e8400-e29b-41d4-a716-446655440000", false}, // no DELETE in v1
		{http.MethodGet, "/api/v1/admin/appointments", true},
		{http.MethodGet, "/api/v1/admin/appointments/options", true},
		{http.MethodPost, "/api/v1/admin/appointments", true},
		{http.MethodPatch, "/api/v1/admin/appointments/550e8400-e29b-41d4-a716-446655440000/status", true},
		// P-11: the admin user/role directory, the role list, and the
		// organization create/update routes. P-03 proved the cost of a
		// route that exists on the mux but not in the Registry (401 from
		// DenyByDefault), so these are pinned here, with their policies.
		{http.MethodGet, "/api/v1/admin/users", true},
		{http.MethodGet, "/api/v1/admin/users/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodPatch, "/api/v1/admin/users/550e8400-e29b-41d4-a716-446655440000/roles", true},
		{http.MethodGet, "/api/v1/admin/roles", true},
		{http.MethodPost, "/api/v1/admin/organizations", true},
		{http.MethodPatch, "/api/v1/admin/organizations/550e8400-e29b-41d4-a716-446655440000", true},
		{http.MethodGet, "/api/v1/unknown", false},
	}
	for _, c := range cases {
		if _, ok := Match(c.method, c.path); ok != c.want {
			t.Errorf("Match(%s,%s)=%v want %v", c.method, c.path, ok, c.want)
		}
	}
}

// TestRegistry_P11Policies pins the authorization policy of every P-11
// route. A route registered with the wrong policy (or none) fails closed
// the wrong way: either a reader is locked out of the directory, or a
// role write is reachable with a read key.
func TestRegistry_P11Policies(t *testing.T) {
	cases := []struct {
		method, path, policy string
	}{
		{http.MethodGet, "/api/v1/admin/users", "user.read"},
		{http.MethodGet, "/api/v1/admin/users/550e8400-e29b-41d4-a716-446655440000", "user.read"},
		{http.MethodPatch, "/api/v1/admin/users/550e8400-e29b-41d4-a716-446655440000/roles", "user.manage"},
		{http.MethodGet, "/api/v1/admin/roles", "user.read"},
		{http.MethodPost, "/api/v1/admin/organizations", "organization.manage"},
		{http.MethodPatch, "/api/v1/admin/organizations/550e8400-e29b-41d4-a716-446655440000", "organization.manage"},
		{http.MethodGet, "/api/v1/admin/organizations", "organization.read"},
	}
	for _, c := range cases {
		rt, ok := Match(c.method, c.path)
		if !ok {
			t.Errorf("Match(%s,%s) not found", c.method, c.path)
			continue
		}
		if rt.RequiredPolicy != c.policy {
			t.Errorf("Match(%s,%s) policy=%q want %q", c.method, c.path, rt.RequiredPolicy, c.policy)
		}
	}
}

// TestRegistry_P12Policies pins the authorization policy of every P-12
// practitioner route. The read pair mirrors schedule.read and the manage
// pair mirrors schedule.manage (migration 0019 grants the same sets),
// so a wrong policy here would either hide schedule names from a reader
// or let a reader edit the catalog.
func TestRegistry_P12Policies(t *testing.T) {
	cases := []struct {
		method, path, policy string
	}{
		{http.MethodGet, "/api/v1/admin/practitioners", "practitioner.read"},
		// The mutation-options list is matched by the practitioner.read
		// prefix rule above, deliberately — see the schedule-options note
		// in router.go. No separate entry is registered for it.
		{http.MethodGet, "/api/v1/admin/practitioners/options", "practitioner.read"},
		{http.MethodGet, "/api/v1/admin/practitioners/550e8400-e29b-41d4-a716-446655440000", "practitioner.read"},
		{http.MethodPost, "/api/v1/admin/practitioners", "practitioner.manage"},
		{http.MethodPatch, "/api/v1/admin/practitioners/550e8400-e29b-41d4-a716-446655440000", "practitioner.manage"},
	}
	for _, c := range cases {
		rt, ok := Match(c.method, c.path)
		if !ok {
			t.Errorf("Match(%s,%s) not found", c.method, c.path)
			continue
		}
		if rt.RequiredPolicy != c.policy {
			t.Errorf("Match(%s,%s) policy=%q want %q", c.method, c.path, rt.RequiredPolicy, c.policy)
		}
	}
}

func TestRegistry_P15Policies(t *testing.T) {
	cases := []struct {
		method, path, policy string
	}{
		// P-15: reactivate rides the PATCH prefix rule, delete has its own
		// entry. Both demand facility.manage, like every other facility
		// mutation — a reader must never be able to reopen or delete a
		// facility, and a delete must never slip past the registry.
		{http.MethodPatch, "/api/v1/admin/facilities/550e8400-e29b-41d4-a716-446655440000/reactivate", "facility.manage"},
		{http.MethodDelete, "/api/v1/admin/facilities/550e8400-e29b-41d4-a716-446655440000", "facility.manage"},
	}
	for _, c := range cases {
		rt, ok := Match(c.method, c.path)
		if !ok {
			t.Errorf("Match(%s,%s) not found", c.method, c.path)
			continue
		}
		if rt.RequiredPolicy != c.policy {
			t.Errorf("Match(%s,%s) policy=%q want %q", c.method, c.path, rt.RequiredPolicy, c.policy)
		}
	}
}

// TestRegistry_P18Policies pins the two P-18 routes. The audit list
// demands audit.read — the key that existed since migration 0017 but
// gated nothing until this route, granted to super_admin only. The
// consent withdrawal carries NO policy: like the claim it is proved by
// check-in code + booking phone, not by a staff permission, so a
// permission key here would 403 the very citizen it serves.
func TestRegistry_P18Policies(t *testing.T) {
	cases := []struct {
		method, path, policy string
	}{
		{http.MethodGet, "/api/v1/admin/audit-events", "audit.read"},
		{http.MethodGet, "/api/v1/admin/audit-events/", "audit.read"},
		{http.MethodPost, "/api/v1/patient/appointments/consent/withdraw", ""},
	}
	for _, c := range cases {
		rt, ok := Match(c.method, c.path)
		if !ok {
			t.Errorf("Match(%s,%s) not found", c.method, c.path)
			continue
		}
		if rt.RequiredPolicy != c.policy {
			t.Errorf("Match(%s,%s) policy=%q want %q", c.method, c.path, rt.RequiredPolicy, c.policy)
		}
	}
}

func TestDenyByDefault(t *testing.T) {
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	h := DenyByDefault(next)

	t.Run("undeclared route returns 401", func(t *testing.T) {
		reached = false
		req := httptest.NewRequest(http.MethodGet, "/api/v1/secret", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("got %d want 401", rec.Code)
		}
		if reached {
			t.Error("undeclared route reached downstream handler")
		}
	})

	t.Run("declared route passes through", func(t *testing.T) {
		reached = false
		req := httptest.NewRequest(http.MethodPost, "/api/v1/queues/generate", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !reached {
			t.Error("declared route did not reach downstream handler")
		}
	})

	t.Run("allow-listed health passes", func(t *testing.T) {
		reached = false
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !reached {
			t.Error("/health was blocked")
		}
	})

	t.Run("OPTIONS preflight passes", func(t *testing.T) {
		reached = false
		req := httptest.NewRequest(http.MethodOptions, "/api/v1/queues/generate", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !reached {
			t.Error("OPTIONS preflight was blocked")
		}
	})
}
