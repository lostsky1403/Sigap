package main

import (
	"net/http"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/handler"
	"github.com/sigap/sigap/apps/api/internal/router"
)

// Fase 2 seal routes must be reachable without auth (third-party
// verification) — which means declared in the Registry AND registered on
// the mux, proven through DenyByDefault against the real registration,
// same apparatus as public_catalog_routing_test.go.
func TestSealRoutes_DeclaredInRegistry(t *testing.T) {
	paths := []string{
		"/.well-known/sigap-keys",
		"/api/v1/public/audit-checkpoints",
		"/api/v1/public/audit-checkpoints/latest",
	}
	for _, path := range paths {
		rt, ok := router.Match(http.MethodGet, path)
		if !ok {
			t.Errorf("GET %s has no Registry entry — DenyByDefault will answer it 401", path)
			continue
		}
		if rt.RequiredPolicy != "" {
			t.Errorf("GET %s requires policy %q; seal publication must be public", path, rt.RequiredPolicy)
		}
	}
	mux := http.NewServeMux()
	registerSealRoutes(mux, handler.NewSealHandler(nil))
	for _, path := range paths {
		reached, status := serveThroughDenyByDefault(mux, http.MethodGet, path)
		switch {
		case status == http.StatusUnauthorized:
			t.Errorf("GET %s answered 401 — not declared in the Registry", path)
		case status == http.StatusNotFound && !reached:
			t.Errorf("GET %s answered 404 — not registered on the mux", path)
		}
	}
}
