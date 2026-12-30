package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/handler"
	"github.com/sigap/sigap/apps/api/internal/router"
)

// Fase 4 wiring: the SATUSEHAT admin routes must be declared in the
// Registry with their policies (or DenyByDefault 401s them) and
// registered on the real mux (or they 404). With the flag off the
// handler holds a nil sync service and answers an honest 503 — that
// 503 through the real middleware is the proof both layers agree,
// and it is also the flag-off contract an operator sees.
func TestSatusehatRoutes_DeclaredAndFlagOff503(t *testing.T) {
	mux := http.NewServeMux()
	registerSatusehatRoutes(mux, handler.NewSatusehatHandler(nil, nil))

	cases := []struct {
		method, path, policy string
	}{
		{http.MethodPut, "/api/v1/admin/patients/11111111-1111-4111-8111-111111111111/external-identifiers", "patient.identifier.manage"},
		{http.MethodGet, "/api/v1/admin/patients/11111111-1111-4111-8111-111111111111/external-identifiers", "patient.identifier.manage"},
		{http.MethodGet, "/api/v1/admin/satusehat/sync", "satusehat.sync.read"},
	}
	for _, tc := range cases {
		rt, ok := router.Match(tc.method, tc.path)
		if !ok {
			t.Fatalf("%s %s has no Registry entry", tc.method, tc.path)
		}
		if rt.RequiredPolicy != tc.policy {
			t.Errorf("%s %s policy=%q, want %q", tc.method, tc.path, rt.RequiredPolicy, tc.policy)
		}
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		router.DenyByDefault(mux).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s flag-off status=%d, want 503", tc.method, tc.path, rec.Code)
		}
	}
}
