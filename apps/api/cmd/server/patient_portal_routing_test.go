package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sigap/sigap/apps/api/internal/handler"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/router"
)

// Why this test exists.
//
// P-14 adds POST /api/v1/patient/appointments/claim to the patient portal.
// P-03 proved the cost of a route that exists on the mux but not in the
// router Registry (401 from DenyByDefault) — and that handler-level tests
// cannot catch it, because they exercise the handler directly, without the
// middleware. So the assertion has to be made through DenyByDefault, and
// against the REAL registration: following the registerPublicCatalogRoutes
// precedent, the patient portal registration lives in the named function
// registerPatientPortalRoutes so this test can call it instead of building
// its own mux — a test that constructs its own mux is testing the test's
// fixture, not the server.
//
// The claim handler resolves a citizen identity from context, so the
// request carries a citizen actor (the same shape the handler unit tests
// use). A request that reaches a handler either answers directly (the
// claim validates its body and answers 400/500 before touching the pool
// in the failure cases) or panics on the nil pool; either outcome IS the
// routing signal — the request passed DenyByDefault and matched a mux
// pattern. A 401 means the route is missing from the Registry; a 404
// means it is missing from the mux. Either one fails.

// patientPortalPaths is the full patient portal surface. Keep it in sync
// with registerPatientPortalRoutes: if you add a route there, add it here.
// The test fails loudly (401) if the Registry entry is missing — that is
// the point.
var patientPortalPaths = []struct {
	method, path string
}{
	{http.MethodGet, "/api/v1/patient/status?code=ABCDEF"},
	{http.MethodGet, "/api/v1/patient/appointments"},
	{http.MethodPost, "/api/v1/patient/appointments/claim"},
	// P-18: consent withdrawal, proved by the same two facts as the
	// claim (check-in code + booking phone). The Layer 2 body below is
	// a valid code + phone pair for it too.
	{http.MethodPost, "/api/v1/patient/appointments/consent/withdraw"},
}

// realPatientPortalMux builds a mux from the REAL patient portal
// registration, the same function main() calls.
func realPatientPortalMux() *http.ServeMux {
	mux := http.NewServeMux()
	registerPatientPortalRoutes(mux, handler.NewPatientHandler(nil, nil))
	return mux
}

// citizenActor is a grant-free authenticated user: the only actor shape
// that resolves to a patient account id.
func citizenActor() identity.Actor {
	return identity.Actor{
		Type:      identity.ActorUser,
		UserID:    "test-citizen",
		AppUserID: uuid.NewString(),
	}
}

// servePatientThroughDenyByDefault serves one request through
// DenyByDefault(mux) with a citizen actor in context, and reports whether
// the request reached a downstream handler. A handler panic (nil pool
// dereference) counts as "reached": the request passed the middleware and
// matched a mux pattern.
func servePatientThroughDenyByDefault(mux http.Handler, method, path, body string) (reached bool, status int) {
	h := router.DenyByDefault(mux)
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req = req.WithContext(identity.ContextWithActor(req.Context(), citizenActor()))
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if r := recover(); r != nil {
				reached = true
			}
		}()
		h.ServeHTTP(rec, req)
	}()
	return reached, rec.Code
}

func TestPatientPortalRoutes_DeclaredInRegistry(t *testing.T) {
	// Layer 1: every patient portal path must match a Registry entry.
	// This is the direct mux ⊆ Registry assertion — the exact check P-03
	// was missing. The status path carries a query string; Match sees
	// paths only, so it is stripped here (layer 2 serves the full URL).
	for _, p := range patientPortalPaths {
		matchPath := p.path
		if i := strings.Index(matchPath, "?"); i >= 0 {
			matchPath = matchPath[:i]
		}
		if _, ok := router.Match(p.method, matchPath); !ok {
			t.Errorf("%s %s is registered on the mux but has no Registry "+
				"entry — DenyByDefault will answer it 401", p.method, p.path)
		}
	}

	// Layer 2: the real mux, through the real middleware, reaches a
	// downstream handler for every portal path. The claim body is a valid
	// code + phone pair, so the handler passes validation and fails only
	// on the nil pool — that failure IS the routing signal.
	mux := realPatientPortalMux()
	for _, p := range patientPortalPaths {
		body := ""
		if p.method == http.MethodPost {
			body = `{"checkin_code":"ABCDEF","patient_phone":"081234567890"}`
		}
		reached, status := servePatientThroughDenyByDefault(mux, p.method, p.path, body)
		if !reached && status == http.StatusUnauthorized {
			t.Errorf("%s %s answered 401 through DenyByDefault — the route "+
				"is missing from the Registry", p.method, p.path)
		}
		if !reached && status == http.StatusNotFound {
			t.Errorf("%s %s answered 404 — the route is missing from the mux", p.method, p.path)
		}
	}

	// Layer 3: the claim is POST-only. A GET on the claim path must NOT
	// reach a handler — DenyByDefault answers it 401, exactly as it
	// answers any undeclared method+path.
	reached, status := servePatientThroughDenyByDefault(mux, http.MethodGet, "/api/v1/patient/appointments/claim", "")
	if reached || status != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/patient/appointments/claim reached=%v status=%d, want unreached 401", reached, status)
	}
}
