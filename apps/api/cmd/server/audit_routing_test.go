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
// P-18 adds GET /api/v1/admin/audit-events, the read side of the
// append-only audit log. P-03 proved the cost of a route that exists on
// the mux but not in the router Registry (401 from DenyByDefault) — and
// that handler-level tests cannot catch it, because they exercise the
// handler directly, without the middleware. So the assertion has to be
// made through DenyByDefault, and against the REAL registration:
// registerAuditRoutes is the named function main() calls, so this test
// calls it instead of building its own mux.
//
// The handler needs a pool only after passing validation; a request with
// no query filters reaches the handler and fails on the nil pool — that
// failure IS the routing signal. A 401 means the route is missing from
// the Registry; a 404 means it is missing from the mux. Either one fails.
func TestAuditRoutes_DeclaredInRegistry(t *testing.T) {
	mux := http.NewServeMux()
	registerAuditRoutes(mux, handler.NewAuditHandler(nil))

	// Layer 1: the path matches a Registry entry with the audit.read
	// policy (the key that existed since migration 0017 but gated
	// nothing until this route).
	rt, ok := router.Match(http.MethodGet, "/api/v1/admin/audit-events")
	if !ok {
		t.Fatalf("GET /api/v1/admin/audit-events has no Registry entry — DenyByDefault will answer it 401")
	}
	if rt.RequiredPolicy != "audit.read" {
		t.Errorf("audit-events policy=%q, want audit.read", rt.RequiredPolicy)
	}

	// Layer 2: the real mux, through the real middleware, reaches the
	// handler. The nil pool panics inside the handler, which the
	// recover below counts as "reached".
	h := router.DenyByDefault(mux)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events", nil)
	rec := httptest.NewRecorder()
	reached := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				reached = true
			}
		}()
		h.ServeHTTP(rec, req)
	}()
	if !reached && rec.Code == http.StatusUnauthorized {
		t.Errorf("GET /api/v1/admin/audit-events answered 401 through DenyByDefault — the route is missing from the Registry")
	}
	if !reached && rec.Code == http.StatusNotFound {
		t.Errorf("GET /api/v1/admin/audit-events answered 404 — the route is missing from the mux")
	}

	// Layer 3: the audit list is GET-only. A POST on the path must NOT
	// reach a handler — DenyByDefault answers it 401, exactly as it
	// answers any undeclared method+path.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/audit-events", nil)
	rec = httptest.NewRecorder()
	reached = false
	func() {
		defer func() {
			if r := recover(); r != nil {
				reached = true
			}
		}()
		h.ServeHTTP(rec, req)
	}()
	if reached || rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/v1/admin/audit-events reached=%v status=%d, want unreached 401", reached, rec.Code)
	}
}
