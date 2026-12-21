package proxy

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestSubscriptionCollectionVisitsIdleTenantsAndReleasesLeaseOnRetirement(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	var tenants []tenant.Tenant
	for _, workspace := range []string{"workspace", "waiting"} {
		created, _, err := registry.Create(workspace)
		if err != nil {
			t.Fatal(err)
		}
		tenants = append(tenants, created)
		store := accounts.CodexStore{Dir: filepath.Join(registry.Dir(created.ID), "codex", "accounts")}
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email: workspace, Provider: accounts.ProviderCodex,
			OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
			Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{
				AccessToken: "fixture-token", AccountID: workspace,
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan struct{})
	lifecycle := NewLifecycle()
	multi := &MultiTenant{Registry: registry, Base: Server{
		Lifecycle: lifecycle,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("ChatGPT-Account-ID") == "waiting" {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
		}),
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		multi.RunSubscriptionMetadataRefresher(t.Context())
	}()
	t.Cleanup(lifecycle.Retire)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("billing collector did not visit an idle tenant")
	}
	if lock, acquired, err := registry.TryAcquireExclusiveUse(tenants[1].ID); err != nil || acquired {
		if acquired {
			lock.Close()
		}
		t.Fatalf("collector did not hold a shared tenant lease, exclusive acquired=%v, error=%v", acquired, err)
	}
	lifecycle.Retire()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("billing collector did not stop on retirement")
	}
	lock, acquired, err := registry.TryAcquireExclusiveUse(tenants[1].ID)
	if err != nil || !acquired {
		t.Fatalf("collector did not release tenant lease, exclusive acquired=%v, error=%v", acquired, err)
	}
	defer lock.Close()
	if len(multi.servers) != 0 {
		t.Fatal("billing collector initialized an idle tenant handler")
	}
	server, err := multi.newTenantServer(t.Context(), tenants[0])
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := server.AccountRef.Snapshot()
	if len(stored) != 1 {
		t.Fatalf("loaded %d tenant accounts, want 1", len(stored))
	}
	record, ok := server.AccountRef.subscriptionRecord(stored[0], "subscription")
	if !ok || record.Status == nil || record.Status.Subscription == nil || record.Status.Subscription.Currency != "CAD" {
		t.Fatal("billing metadata was not persisted for the idle tenant")
	}
}
