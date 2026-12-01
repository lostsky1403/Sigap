package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/handler"
	"github.com/sigap/sigap/apps/api/internal/router"
)

// Why this test exists.
//
// P-03 added `GET /api/v1/public/schedules` to the mux (main.go) but not to
// the router Registry, so DenyByDefault answered it 401 and the booking page
// could never load a slot. No test caught it: availability_test.go exercised
// the handler directly, without the middleware, and no test asserted
// mux ⊆ Registry.
//
// So the assertion has to be made through DenyByDefault, and against the
// REAL registration. Following the registerAdminRoutes precedent, the public
// catalog registration lives in the named function registerPublicCatalogRoutes
// so this test can call it instead of building its own mux — a test that
// constructs its own mux is testing the test's fixture, not the server.
//
// The catalog handlers query the database, so the test builds the handler
// with a nil pool. A request that reaches a handler either panics on the nil
// pool or is answered directly by the handler itself (e.g. ListPublicSchedules
// validates its query params and answers 400 before touching the pool);
// either outcome IS the routing signal — the request passed DenyByDefault
// and matched a mux pattern. A 401 means the route is missing from the
// Registry; a 404 means it is missing from the mux. Either one fails.

// publicCatalogPaths is the full public catalog surface. Keep it in sync
// with registerPublicCatalogRoutes: if you add a route there, add it here.
// The test fails loudly (401) if the Registry entry is missing — that is
// the point.
var publicCatalogPaths = []string{
	"/api/v1/public/facilities",
	// P-08: the detail route, exercised with a concrete id so the prefix
	// Registry entry has to match a real path, not just the pattern.
	"/api/v1/public/facilities/11111111-1111-4111-8111-111111111111",
	"/api/v1/public/service-units",
	"/api/v1/public/schedules",
}

// realPublicCatalogMux builds a mux from the REAL public catalog
// registration, the same function main() calls.
func realPublicCatalogMux() *http.ServeMux {
	mux := http.NewServeMux()
	registerPublicCatalogRoutes(mux, handler.NewCatalogHandler(nil))
	return mux
}

// serveThroughDenyByDefault serves one request through DenyByDefault(mux)
// and reports whether the request reached a downstream handler. A handler
// panic (nil pool dereference) counts as "reached": the request passed the
// middleware and matched a mux pattern.
func serveThroughDenyByDefault(mux http.Handler, method, path string) (reached bool, status int) {
	h := router.DenyByDefault(mux)
	req := httptest.NewRequest(method, path, nil)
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

func TestPublicCatalogRoutes_DeclaredInRegistry(t *testing.T) {
	// Layer 1: every catalog path must match a Registry entry. This is the
	// direct mux ⊆ Registry assertion — the exact check P-03 was missing.
	for _, path := range publicCatalogPaths {
		if _, ok := router.Match(http.MethodGet, path); !ok {
			t.Errorf("GET %s is registered on the mux but has no Registry "+
				"entry — DenyByDefault will answer it 401", path)
		}
	}

	// Layer 2: the same fact, proven through the real HTTP plumbing
	// (DenyByDefault → mux → handler), so a future wiring change that
	// bypasses Match cannot silently reintroduce the bug. Any status other
	// than 401/404 proves a handler answered — including a 400 validation
	// answer or a nil-pool panic on the way in.
	mux := realPublicCatalogMux()
	for _, path := range publicCatalogPaths {
		reached, status := serveThroughDenyByDefault(mux, http.MethodGet, path)
		switch {
		case status == http.StatusUnauthorized:
			t.Errorf("GET %s answered 401 — the route is not declared in the Registry", path)
		case status == http.StatusNotFound && !reached:
			t.Errorf("GET %s answered 404 — the route is not registered on the mux", path)
		}
	}
}

// TestPublicCatalogRoutes_UndeclaredRouteIsRejected is the negative control:
// it proves the apparatus above would have caught the P-03 defect. A route
// that exists on the mux but NOT in the Registry must be answered 401 and
// must never reach its handler. If this test ever started failing, the
// DenyByDefault gate itself would be broken and every "declared" claim
// built on it would be hollow.
func TestPublicCatalogRoutes_UndeclaredRouteIsRejected(t *testing.T) {
	mux := http.NewServeMux()
	reachedHandler := false
	mux.HandleFunc("/api/v1/public/unregistered", func(w http.ResponseWriter, r *http.Request) {
		reachedHandler = true
		w.WriteHeader(http.StatusOK)
	})

	reached, status := serveThroughDenyByDefault(mux, http.MethodGet, "/api/v1/public/unregistered")
	if reached || reachedHandler {
		t.Fatal("an undeclared route reached its handler — DenyByDefault is not enforcing the Registry")
	}
	if status != http.StatusUnauthorized {
		t.Errorf("undeclared route answered %d, want 401", status)
	}
}
