package proxy

import (
	"context"
	"path/filepath"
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
		ClaudeFableAPIKey: "root-api-key",
		admission:         rootAdmission, claudeCosts: rootCosts,
		softMoveState: newSoftMoveState(), retryStatuses: newRetryStatusRegistry(),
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
		if s.AdminToken != "" || s.LocalProxyToken != "" || s.AccountImportToken != "" || s.ClaudeFableAPIKey != "" {
			t.Fatal("tenant inherited root authentication or inference fallback")
		}
		if s.admission == rootAdmission || s.claudeCosts == rootCosts || s.softMoveState == base.softMoveState || s.retryStatuses == base.retryStatuses {
			t.Fatal("tenant inherited mutable root account runtime")
		}
	}
	if a.admission == b.admission {
		t.Fatal("tenant admission controllers are shared")
	}
}
