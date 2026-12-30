// Package router declares the API surface as data so access control can be
// reasoned about in one place. Each route records whether it serves PHI and the
// authorization policy that will gate it. A deny-by-default middleware rejects
// any path/method that is neither declared here nor explicitly allow-listed.
//
// Today the middleware enforces only that a route is declared; per-route policy
// enforcement (RBAC) and audit logging are layered on later without changing
// call sites. This is the prerequisite seam for those phases.
package router

import (
	"net/http"
	"strings"
)

// Route declares a single API endpoint and its security posture.
type Route struct {
	Method         string // HTTP method, e.g. http.MethodGet
	Path           string // exact path, or path prefix when Prefix is true
	Prefix         bool   // match Path as a prefix (for parameterized paths)
	PHI            bool   // true when the response may contain patient data
	RequiredPolicy string // authz policy name; MUST be non-empty when PHI is true
}

// AllowList paths bypass authorization entirely. Restricted to liveness and
// readiness probes, which expose no data.
var AllowList = []string{"/health", "/readyz"}

// Registry is the single source of truth for the declared API surface.
// Adding a route here is what makes it reachable through DenyByDefault.
var Registry = []Route{
	{Method: http.MethodPost, Path: "/api/v1/queues/generate"},
	{Method: http.MethodPost, Path: "/api/v1/appointments"},
	{Method: http.MethodPost, Path: "/api/v1/appointments/cancel"},
	{Method: http.MethodPost, Path: "/api/v1/appointments/", Prefix: true},
	{Method: http.MethodGet, Path: "/api/v1/events/beds"},
	{Method: http.MethodGet, Path: "/api/v1/facilities/nearby"},
	{Method: http.MethodGet, Path: "/api/v1/public/facilities"},
	// P-08: the detail route is a prefix entry so a concrete id path
	// matches; the mux pattern is /api/v1/public/facilities/{id}.
	{Method: http.MethodGet, Path: "/api/v1/public/facilities/", Prefix: true},
	{Method: http.MethodGet, Path: "/api/v1/public/service-units"},
	// Fase 2 node seal: public keys + signed audit checkpoints. No auth,
	// no policy — the whole point is third-party verification without an
	// account. Responses carry only hashes, public keys and node
	// metadata (docs/operations/node-seal.md).
	{Method: http.MethodGet, Path: "/.well-known/sigap-keys"},
	{Method: http.MethodGet, Path: "/api/v1/public/audit-checkpoints"},
	{Method: http.MethodGet, Path: "/api/v1/public/audit-checkpoints/latest"},
	{Method: http.MethodGet, Path: "/api/v1/public/schedules"},
	{Method: http.MethodGet, Path: "/api/v1/patient/status"},
	{Method: http.MethodGet, Path: "/api/v1/patient/appointments"},
	// P-14: claim an anonymous appointment (by check-in code + booking
	// phone) into the signed-in citizen's account. Account-scoped like
	// the list above — no permission key, the handler resolves the
	// citizen identity itself and 401s anything else.
	{Method: http.MethodPost, Path: "/api/v1/patient/appointments/claim"},
	// P-18: withdraw the booking consent for an appointment, proved by
	// the same two facts as the claim (check-in code + booking phone).
	// No permission key — the handler resolves the appointment from the
	// code and refuses a phone mismatch, like the claim does.
	{Method: http.MethodPost, Path: "/api/v1/patient/appointments/consent/withdraw"},
	// P-18: the read side of the append-only audit log (F-28). The
	// audit.read key existed since migration 0017 but gated nothing
	// until this route; it is granted to super_admin only.
	{Method: http.MethodGet, Path: "/api/v1/admin/audit-events", RequiredPolicy: "audit.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/audit-events/", Prefix: true, RequiredPolicy: "audit.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/facilities", RequiredPolicy: "facility.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/facilities/", Prefix: true, RequiredPolicy: "facility.read"},
	{Method: http.MethodPost, Path: "/api/v1/admin/facilities", RequiredPolicy: "facility.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/facilities/", Prefix: true, RequiredPolicy: "facility.manage"},
	// P-15: the guarded delete. PATCH covers /reactivate via the prefix
	// rule above; DELETE needs its own entry or DenyByDefault 401s it.
	{Method: http.MethodDelete, Path: "/api/v1/admin/facilities/", Prefix: true, RequiredPolicy: "facility.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/queues", RequiredPolicy: "queue.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/queues/", Prefix: true, RequiredPolicy: "queue.read"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/queues/", Prefix: true, RequiredPolicy: "queue.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/service-units", RequiredPolicy: "schedule.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/service-units/", Prefix: true, RequiredPolicy: "schedule.read"},
	{Method: http.MethodPost, Path: "/api/v1/admin/service-units", RequiredPolicy: "schedule.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/service-units/", Prefix: true, RequiredPolicy: "schedule.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/schedules", RequiredPolicy: "schedule.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/schedules/", Prefix: true, RequiredPolicy: "schedule.read"}, // Phase 3B5.0: the schedule MUTATION OPTIONS list is matched by the
	// `schedule.read` prefix rule above. That policy is deliberate, and it is
	// NOT `schedule.manage`.
	//
	// This route answers "which facilities may I build a schedule for?", and the
	// answer is computed per facility from DB-resolved `schedule.manage`
	// provenance inside the handler. Gating it on schedule.manage would 403 the
	// mixed actor — one who manages only facility B but reads both A and B —
	// before the handler ran, which would (a) refuse a legitimate operator and
	// (b) answer a per-facility domain question with a global status code.
	//
	// No separate entry is registered for it. `Match` returns the FIRST matching
	// rule and the prefix rule above already matches this path, so an exact entry
	// placed after it would be unreachable — and placed BEFORE it, it would
	// silently take over matching for every /api/v1/admin/schedules/* detail
	// read. The prefix rule is the single source of truth, and
	// TestScheduleOptionsRoutePolicy pins that.
	{Method: http.MethodPost, Path: "/api/v1/admin/schedules", RequiredPolicy: "schedule.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/schedules/", Prefix: true, RequiredPolicy: "schedule.manage"},
	// P-12: practitioner catalog. The read pair mirrors schedule.read
	// (any actor who can read a schedule can read the name on it); the
	// manage pair mirrors schedule.manage (only the roles that may create
	// schedules may edit the catalog those schedules link to).
	{Method: http.MethodGet, Path: "/api/v1/admin/practitioners", RequiredPolicy: "practitioner.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/practitioners/", Prefix: true, RequiredPolicy: "practitioner.read"},
	// P-12: the practitioner MUTATION OPTIONS list is matched by the
	// `practitioner.read` prefix rule above, for the same reason as the
	// schedule-options list (see the note there). No separate entry is
	// registered for it; TestRegistry_P12Policies pins the policy.
	{Method: http.MethodPost, Path: "/api/v1/admin/practitioners", RequiredPolicy: "practitioner.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/practitioners/", Prefix: true, RequiredPolicy: "practitioner.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/appointments", RequiredPolicy: "appointment.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/appointments/", Prefix: true, RequiredPolicy: "appointment.read"}, // P-19: the appointment MUTATION OPTIONS list is matched by the
	// `appointment.read` prefix rule above, for the same reason as the
	// schedule-options list (see the note there). No separate entry is
	// registered for it.
	{Method: http.MethodPost, Path: "/api/v1/admin/appointments", RequiredPolicy: "appointment.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/appointments/", Prefix: true, RequiredPolicy: "appointment.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/notifications", RequiredPolicy: "notification.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/notifications/", Prefix: true, RequiredPolicy: "notification.read"},
	{Method: http.MethodPost, Path: "/api/v1/admin/notifications/", Prefix: true, RequiredPolicy: "notification.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/organizations", RequiredPolicy: "organization.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/organizations/", Prefix: true, RequiredPolicy: "organization.read"},
	// P-11: organization create/update, and the admin user/role directory.
	// The roles list is the assignable set for the user editor; there is no
	// create-role endpoint in v1.
	{Method: http.MethodPost, Path: "/api/v1/admin/organizations", RequiredPolicy: "organization.manage"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/organizations/", Prefix: true, RequiredPolicy: "organization.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/roles", RequiredPolicy: "user.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/users", RequiredPolicy: "user.read"},
	{Method: http.MethodGet, Path: "/api/v1/admin/users/", Prefix: true, RequiredPolicy: "user.read"},
	{Method: http.MethodPatch, Path: "/api/v1/admin/users/", Prefix: true, RequiredPolicy: "user.manage"},
	// Fase 4 SATUSEHAT wiring (migration 0028). The routes are always
	// declared so the policies below always run; while
	// SIGAP_SATUSEHAT_ENABLED is off the handler answers an honest
	// 503 and nothing else changes (no config read, no enqueue, no
	// worker). Recording a NIK/IHS is gated on the dedicated
	// patient.identifier.manage key (super_admin + facility_admin);
	// the sync status list on satusehat.sync.read.
	{Method: http.MethodPut, Path: "/api/v1/admin/patients/", Prefix: true, PHI: true, RequiredPolicy: "patient.identifier.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/patients/", Prefix: true, PHI: true, RequiredPolicy: "patient.identifier.manage"},
	{Method: http.MethodGet, Path: "/api/v1/admin/satusehat/sync", PHI: true, RequiredPolicy: "satusehat.sync.read"},
}

// IsAllowListed reports whether a path bypasses authorization.
func IsAllowListed(path string) bool {
	for _, p := range AllowList {
		if path == p {
			return true
		}
	}
	return false
}

// Match reports whether a method+path corresponds to a declared route.
func Match(method, path string) (Route, bool) {
	for _, rt := range Registry {
		if rt.Method != method {
			continue
		}
		if rt.Prefix {
			if strings.HasPrefix(path, rt.Path) {
				return rt, true
			}
			continue
		}
		if path == rt.Path {
			return rt, true
		}
	}
	return Route{}, false
}

// DenyByDefault rejects any request whose method+path is neither allow-listed
// nor present in the Registry, returning 401. CORS preflight (OPTIONS) carries
// no data and is forwarded so the CORS layer can answer it.
func DenyByDefault(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if IsAllowListed(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := Match(r.Method, r.URL.Path); ok {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"success":false,"error":"Akses ditolak: rute tidak dikenali atau memerlukan otorisasi."}`))
	})
}
