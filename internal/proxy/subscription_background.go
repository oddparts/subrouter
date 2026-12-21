package proxy

import (
	"context"
	"slices"
	"time"

	"oddparts.dev/subrouter/internal/tenant"
)

// RunSubscriptionMetadataRefresher checks billing deadlines for idle pools
// independently of quota refresh and request traffic.
func (m *MultiTenant) RunSubscriptionMetadataRefresher(ctx context.Context) {
	ctx, stop := m.Base.Lifecycle.collectionContext(ctx)
	defer stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() == nil && !m.Base.Lifecycle.Draining() {
				m.refreshSubscriptionPools(ctx)
			}
			timer.Reset(time.Minute)
		}
	}
}

func (m *MultiTenant) refreshSubscriptionPools(ctx context.Context) {
	m.Base.AccountRef.refreshSubscriptionMetadata(ctx)
	if m.Registry == nil || ctx.Err() != nil || m.Base.Lifecycle.Draining() {
		return
	}
	tenants, err := m.Registry.List()
	if err != nil {
		return
	}
	for _, t := range tenants {
		if ctx.Err() != nil || m.Base.Lifecycle.Draining() {
			return
		}
		if !t.Retired {
			m.refreshTenantSubscriptionMetadata(ctx, t.ID)
		}
	}
}

func (m *MultiTenant) refreshTenantSubscriptionMetadata(ctx context.Context, id string) {
	lease, acquired, err := m.Registry.TryAcquireUse(id)
	if err != nil || !acquired {
		return
	}
	defer lease.Close()
	// Retirement or deletion may have finished before we acquired the lease.
	tenants, err := m.Registry.List()
	if err != nil || !slices.ContainsFunc(tenants, func(t tenant.Tenant) bool { return t.ID == id && !t.Retired }) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	m.mu.Lock()
	server := m.servers[id]
	m.mu.Unlock()
	if server != nil {
		server.AccountRef.refreshSubscriptionMetadata(ctx)
		return
	}
	ref, err := m.openTenantAccountRef(ctx, m.Registry.Dir(id))
	if err != nil {
		return
	}
	ref.collectionLifecycle.Store(m.Base.Lifecycle)
	ref.optionalCollectionAllowed = func() bool { return !m.Base.Lifecycle.Draining() }
	ref.refreshSubscriptionMetadata(ctx)
}
