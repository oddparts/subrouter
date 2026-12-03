package proxy

import (
	"context"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestTenantAdmissionNamespaceIsolatedButSharedAcrossGenerations(t *testing.T) {
	t.Setenv("SUBROUTER_ADMISSION_DIR", t.TempDir())
	t.Setenv("SUBROUTER_ADMISSION_LAYOUT", "tenant-v2")
	registry := tenant.NewRegistry(t.TempDir())
	a, _, err := registry.Create("a")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := registry.Create("b")
	if err != nil {
		t.Fatal(err)
	}
	key := admissionKeyFor(accounts.ProviderCodex, "apikey:main", "model")
	controls := make([]*admissionControl, 0, 3)
	for _, identity := range []tenant.Tenant{a, a, b} {
		s, err := (&MultiTenant{Registry: registry}).newTenantServer(context.Background(), identity)
		if err != nil {
			t.Fatal(err)
		}
		s.admission.limit = 1
		controls = append(controls, s.admission)
	}
	first, err := controls[0].acquire(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	if extra, ok := controls[1].tryAcquire(key, admissionSessionKey{}); ok {
		extra.release()
		t.Fatal("same tenant exceeded shared generation cap")
	}
	other, ok := controls[2].tryAcquire(key, admissionSessionKey{})
	if !ok {
		t.Fatal("independent tenant was blocked by matching account label")
	}
	other.release()
	now := time.Now()
	controls[0].pause(key, now.Add(time.Hour))
	if !controls[0].paused(key, now) || controls[2].paused(key, now) {
		t.Fatal("a quota hold crossed tenant boundaries")
	}
}

func TestTenantAdmissionLayoutMigrationRefusesLiveLegacyGeneration(t *testing.T) {
	t.Setenv("SUBROUTER_ADMISSION_DIR", t.TempDir())
	t.Setenv("SUBROUTER_ADMISSION_LAYOUT", "")
	legacy := newAdmissionControl()
	if err := legacy.shared.prepare(legacy.limit, legacy.modelLimits); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_ADMISSION_LAYOUT", "tenant-v2")
	scoped := newAdmissionControl()
	if err := scoped.shared.prepare(scoped.limit, scoped.modelLimits); err == nil {
		t.Fatal("new namespace activated while old unscoped generation was live")
	}
	if err := legacy.shared.active.Close(); err != nil {
		t.Fatal(err)
	}
	scoped = newAdmissionControl()
	if err := scoped.shared.prepare(scoped.limit, scoped.modelLimits); err != nil {
		t.Fatal(err)
	}
	defer scoped.shared.active.Close()
	t.Setenv("SUBROUTER_ADMISSION_LAYOUT", "")
	old := newAdmissionControl()
	if err := old.shared.prepare(old.limit, old.modelLimits); err == nil {
		t.Fatal("old unscoped generation joined active namespaced layout")
	}
}
