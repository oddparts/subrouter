package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/tenant"
)

func TestTenantProxyUsesTenantKeyWithProtectedDefaultPool(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("api")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:console", "sk-tenant-only")
	upstream, _ := url.Parse("https://provider.invalid")
	calls := 0
	base := Server{
		APIUpstream:     upstream,
		LocalProxyToken: "global-proxy-secret",
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Header.Get("Authorization") != "Bearer sk-tenant-only" {
				t.Fatal("tenant request did not use its own provider credential")
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"response-fixture"}`))}, nil
		}),
	}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())
	for _, auth := range []string{key, "srt_00000000000000000000000000000000", ""} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hello"}`))
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if auth == key {
			if response.Code != 200 {
				t.Fatalf("tenant proxy status = %d, want 200; body=%s", response.Code, response.Body.String())
			}
		} else if response.Code != http.StatusUnauthorized {
			t.Fatalf("invalid/missing key status=%d, want 401", response.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("physical requests = %d, want only the authenticated tenant request", calls)
	}
}
