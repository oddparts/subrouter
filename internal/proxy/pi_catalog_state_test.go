package proxy

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestPiCatalogSkipsNonServingAccountsWithoutMarkingPartial(t *testing.T) {
	var kimiProbes atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models": func(w http.ResponseWriter, r *http.Request) {
			kimiProbes.Add(1)
			jsonHandler(`{"data":[{"id":"k3"}]}`)(w, r)
		},
	})
	accountsIn := []accounts.Account{
		{ID: "org-disabled", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "disabled-token"},
		{ID: "bad-key", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "bad-token"},
		{ID: "serving", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "serving-token"},
	}
	ref := &AccountRef{usageStatusCache: []AccountUsageStatus{
		{AccountStatus: AccountStatus{ID: "org-disabled", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey}, RevokedKind: "org_oauth_disallowed"},
		{AccountStatus: AccountStatus{ID: "bad-key", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey}, ProviderHealth: "bad key"},
	}}
	ref.store.Dir = t.TempDir()
	ref.usageSweepAt = time.Now()
	server := Server{AccountRef: ref, Accounts: accountsIn, KimiUpstream: up.url(t, "/kimi"), Sessions: newSessionStore(t), MaxBodyBytes: 4096}
	h := server.Handler()
	w := piRequest(h, "models", "")
	var result struct {
		Data    []piModel
		Partial bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if w.Code != http.StatusOK || result.Partial || len(result.Data) != 1 {
		t.Fatalf("catalog status=%d partial=%t models=%d Kimi probes=%d", w.Code, result.Partial, len(result.Data), kimiProbes.Load())
	}
	if kimiProbes.Load() != 1 {
		t.Fatalf("Kimi probes=%d, want only the serving account", kimiProbes.Load())
	}
}

func TestPiCatalogKeepsPartialForFailedServingAccountProbe(t *testing.T) {
	var probes atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models": func(w http.ResponseWriter, _ *http.Request) {
			probes.Add(1)
			http.Error(w, "unavailable", http.StatusBadGateway)
		},
	})
	h := Server{Accounts: []accounts.Account{{ID: "serving", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "token"}}, KimiUpstream: up.url(t, "/kimi"), Sessions: newSessionStore(t), MaxBodyBytes: 4096}.Handler()
	w := piRequest(h, "models", "")
	var result struct{ Partial bool }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if w.Code != http.StatusOK || !result.Partial || probes.Load() != 1 {
		t.Fatalf("catalog status=%d partial=%t probes=%d", w.Code, result.Partial, probes.Load())
	}
}
