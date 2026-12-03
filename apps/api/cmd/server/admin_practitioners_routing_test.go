package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// P-12 routing test: the practitioner catalog routes, asserted at the
// REAL ServeMux built by registerAdminRoutes — the same precedent as the
// P-11 admin_users_routing_test.go. A route that exists in the Registry
// but is missing (or shadowed) on the mux is a 401 from DenyByDefault in
// production, and only a mux-level test against the real registration can
// see it.
//
// The handler is built with a nil pool, exactly like the facilities test:
// every case below is settled before any database access (validation,
// permission, or the empty-list defence-in-depth answer), so a request
// that escaped routing into a real query would panic and fail loudly
// rather than pass silently.

func TestAdminPractitionersRouting_RealMux(t *testing.T) {
	mux := realAdminMux()
	const validUUID = "550e8400-e29b-41d4-a716-446655440000"

	cases := []struct {
		name        string
		method      string
		path        string
		body        string
		wantStatus  int
		wantErrText string
		wantList    bool
		wantOptions bool
	}{
		{
			name:     "GET practitioners collection is answered by ListPractitioners, not a 401",
			method:   http.MethodGet,
			path:     "/api/v1/admin/practitioners",
			wantList: true,
		},
		{
			name:        "GET practitioners options is answered by ListPractitionerOptions, not a 404",
			method:      http.MethodGet,
			path:        "/api/v1/admin/practitioners/options",
			wantOptions: true,
		},
		{
			name:        "GET practitioner member without permission is a 404, not a panic",
			method:      http.MethodGet,
			path:        "/api/v1/admin/practitioners/" + validUUID,
			wantStatus:  http.StatusNotFound,
			wantErrText: "Praktisi tidak ditemukan.",
		},
		{
			name:        "POST practitioners reaches CreatePractitioner validation, not the list",
			method:      http.MethodPost,
			path:        "/api/v1/admin/practitioners",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantErrText: "Facility ID tidak valid.",
		},
		{
			name:        "POST practitioners with a valid body reaches the scope gate",
			method:      http.MethodPost,
			path:        "/api/v1/admin/practitioners",
			body:        `{"facility_id":"` + validUUID + `","display_name":"Dr. Uji"}`,
			wantStatus:  http.StatusNotFound,
			wantErrText: "Praktisi tidak ditemukan.",
		},
		{
			name:        "PATCH practitioner with no fields is a 400, not the detail",
			method:      http.MethodPatch,
			path:        "/api/v1/admin/practitioners/" + validUUID,
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantErrText: "Tidak ada field yang diupdate.",
		},
		{
			name:       "DELETE practitioner is a 405: no DELETE in v1",
			method:     http.MethodDelete,
			path:       "/api/v1/admin/practitioners/" + validUUID,
			wantStatus: http.StatusMethodNotAllowed,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body *strings.Reader
			if c.body != "" {
				body = strings.NewReader(c.body)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(c.method, c.path, body)
			if c.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != c.wantStatus && !((c.wantList || c.wantOptions) && rec.Code == http.StatusOK) {
				t.Fatalf("status=%d want %d: %s", rec.Code, c.wantStatus, rec.Body.String())
			}
			if c.wantOptions {
				var env struct {
					Success bool `json:"success"`
					Data    struct {
						Facilities []any `json:"facilities"`
					} `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode options envelope: %v: %s", err, rec.Body.String())
				}
				if !env.Success || env.Data.Facilities == nil {
					t.Fatalf("options envelope=%s want success with a facilities array", rec.Body.String())
				}
				return
			}
			if c.wantList {
				var env struct {
					Success bool  `json:"success"`
					Data    []any `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode list envelope: %v: %s", err, rec.Body.String())
				}
				if !env.Success || env.Data == nil {
					t.Fatalf("list envelope=%s want success with a data array", rec.Body.String())
				}
				return
			}
			if c.wantErrText != "" && !strings.Contains(rec.Body.String(), c.wantErrText) {
				t.Fatalf("body=%s want text %q", rec.Body.String(), c.wantErrText)
			}
		})
	}
}
