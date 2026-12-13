package proxy

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRetiredLeaseRequestsStayLocal(t *testing.T) {
	encode := base64.RawURLEncoding.EncodeToString
	legacy := encode([]byte(`{"typ":"SRLEASE"}`)) + "." + encode([]byte(`{"cloudmux_session_lease":true}`)) + ".signature"
	h := (Server{}).Handler()
	for _, tc := range []struct {
		name   string
		method string
		path   string
		header string
		value  string
		status int
	}{
		{name: "session issuance", method: http.MethodPost, path: "/internal/v1/session-leases", status: http.StatusGone},
		{name: "session renewal", method: http.MethodPost, path: "/internal/v1/session-leases/old/renew", status: http.StatusGone},
		{name: "tenant credential export", method: http.MethodPost, path: "/_subrouter/leases", status: http.StatusGone},
		{name: "tenant credential report", method: http.MethodPost, path: "/_subrouter/leases/old/events", status: http.StatusGone},
		{name: "explicit lease", method: http.MethodHead, path: "/", header: "X-Subrouter-Lease", value: "legacy", status: http.StatusUnauthorized},
		{name: "lease bearer", method: http.MethodHead, path: "/", header: "Authorization", value: "Bearer " + legacy, status: http.StatusUnauthorized},
		{name: "lease api key", method: http.MethodGet, path: "/claude-code/v1/models", header: "X-Api-Key", value: legacy, status: http.StatusUnauthorized},
		{name: "lease under Claude mount", method: http.MethodGet, path: "/claude-code/api/v2/models", header: "X-Subrouter-Lease", value: "legacy", status: http.StatusUnauthorized},
		{name: "ordinary probe", method: http.MethodHead, path: "/", status: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.header != "" {
				r.Header.Set(tc.header, tc.value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.status, w.Body.String())
			}
		})
	}
}
