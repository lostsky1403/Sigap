package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// P-11 routing test: the admin user/role directory and the organization
// create/update routes, asserted at the REAL ServeMux built by
// registerAdminRoutes — the same precedent as facilities_routing_test.go.
// A route that exists in the Registry but is missing (or shadowed) on the
// mux is a 401 from DenyByDefault in production, and only a mux-level
// test against the real registration can see it.
//
// The handler is built with a nil pool, exactly like the facilities test:
// every case below is settled before any database access (validation,
// permission, or the empty-list defence-in-depth answer), so a request
// that escaped routing into a real query would panic and fail loudly
// rather than pass silently.

func TestAdminUsersRouting_RealMux(t *testing.T) {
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
	}{
		{
			name:     "GET users collection is answered by ListUsers, not a 401",
			method:   http.MethodGet,
			path:     "/api/v1/admin/users",
			wantList: true,
		},
		{
			name:     "GET roles collection is answered by ListRoles",
			method:   http.MethodGet,
			path:     "/api/v1/admin/roles",
			wantList: true,
		},
		{
			name:        "GET user member without permission is a 404, not a panic",
			method:      http.MethodGet,
			path:        "/api/v1/admin/users/" + validUUID,
			wantStatus:  http.StatusNotFound,
			wantErrText: "Pengguna tidak ditemukan.",
		},
		{
			name:        "POST organizations reaches CreateOrganization validation, not the list",
			method:      http.MethodPost,
			path:        "/api/v1/admin/organizations",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantErrText: "Nama organisasi wajib diisi.",
		},
		{
			name:        "POST organizations with a valid body reaches the permission gate",
			method:      http.MethodPost,
			path:        "/api/v1/admin/organizations",
			body:        `{"name":"Org Uji","region":"Jawa Barat"}`,
			wantStatus:  http.StatusForbidden,
			wantErrText: "Anda tidak memiliki izin",
		},
		{
			name:        "PATCH organization with no fields is a 400, not the overview",
			method:      http.MethodPatch,
			path:        "/api/v1/admin/organizations/" + validUUID,
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantErrText: "Tidak ada data yang diubah.",
		},
		{
			name:        "PATCH user roles with no roles field is a 400",
			method:      http.MethodPatch,
			path:        "/api/v1/admin/users/" + validUUID + "/roles",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantErrText: "Daftar peran wajib diisi.",
		},
		{
			name:       "PATCH user member without /roles is a 405",
			method:     http.MethodPatch,
			path:       "/api/v1/admin/users/" + validUUID,
			body:       `{"roles":[]}`,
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

			if rec.Code != c.wantStatus && !(c.wantList && rec.Code == http.StatusOK) {
				t.Fatalf("status=%d want %d: %s", rec.Code, c.wantStatus, rec.Body.String())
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
