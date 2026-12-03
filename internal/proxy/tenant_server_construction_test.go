package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/tenant"
)

func TestTenantConstructionDoesNotInheritRootRuntimeAuthority(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	tenantA, _, err := registry.Create("a")
	if err != nil {
		t.Fatal(err)
	}
	tenantB, _, err := registry.Create("b")
	if err != nil {
		t.Fatal(err)
	}
	rootAdmission := newAdmissionControl()
	rootCosts := newClaudeCostStore(filepath.Join(t.TempDir(), "root-costs.json"))
	base := Server{
		AdminToken: "root-admin", LocalProxyToken: "root-proxy", AccountImportToken: "root-import",
		ClaudeFableAPIKey: "root-api-key", FableBedrockPrimary: true,
		admission: rootAdmission, claudeCosts: rootCosts,
		softMoveState: newSoftMoveState(), retryStatuses: newRetryStatusRegistry(),
		CodexEgress: &CodexEgressConfig{Proxies: []*url.URL{{Scheme: "https", Host: "proxy.invalid"}}, PinStorePath: filepath.Join(t.TempDir(), "root-pins.json")},
	}
	multi := &MultiTenant{Base: base, Registry: registry}
	a, err := multi.newTenantServer(context.Background(), tenantA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := multi.newTenantServer(context.Background(), tenantB)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Server{a, b} {
		if s.AdminToken != "" || s.LocalProxyToken != "" || s.AccountImportToken != "" || s.ClaudeFableAPIKey != "" || s.FableBedrockPrimary {
			t.Fatal("tenant inherited root authentication or inference fallback")
		}
		if s.admission == rootAdmission || s.claudeCosts == rootCosts || s.softMoveState == base.softMoveState || s.retryStatuses == base.retryStatuses {
			t.Fatal("tenant inherited mutable root account runtime")
		}
		if s.CodexEgress == nil || s.CodexEgress.PinStorePath == base.CodexEgress.PinStorePath {
			t.Fatal("tenant egress configuration lost or retained root session state path")
		}
	}
	if a.admission == b.admission {
		t.Fatal("tenant admission controllers are shared")
	}
}

func TestTenantConstructionPreservesRequiredSessionLease(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("api")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:main", "test-key")
	calls := 0
	base := Server{RequireSessionLease: true, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})}
	handler := (&MultiTenant{Registry: registry, Base: base}).Handler(base.Handler())
	r := httptest.NewRequest("POST", "/t/"+key+"/v1/responses", strings.NewReader(`{"model":"test","input":"hi"}`))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code == 200 || calls != 0 {
		t.Fatalf("tenant bypassed required lease: http%d calls%d", w.Code, calls)
	}
}
