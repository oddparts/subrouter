package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/selectacct"
)

func TestTenantNativeAccountPolicyRoutesAreScopedAndPassive(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("api")
	if err != nil {
		t.Fatal(err)
	}
	other, otherKey, err := registry.Create("other")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:main", "key-a")
	writeTenantAPIKeyAccount(t, registry, other.ID, "apikey:main", "key-b")
	base := Server{ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
		t.Error("administrative mutation started provider scoring")
		return nil, 0
	}}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())
	call := func(token, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/t/"+token+path, strings.NewReader(body))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}
	for _, body := range []string{`{"enabled":false}`, `{"enabled":true}`, `{"priority":17}`, `{"ends_at":"2030-01-01T00:00:00Z"}`, `{"renews_at":null}`} {
		resp := call(key, http.MethodPatch, "/_subrouter/accounts/codex/apikey:main", body)
		if resp.Code != 200 {
			t.Fatalf("PATCH %s = %d: %s", body, resp.Code, resp.Body.String())
		}
	}
	resp := call(otherKey, http.MethodGet, "/_subrouter/accounts", "")
	var listed []struct {
		Priority int `json:"priority"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Priority != 0 {
		t.Fatalf("other tenant policy changed: %s", resp.Body.String())
	}
	resp = call(key, http.MethodDelete, "/_subrouter/accounts/codex/apikey:main", "")
	if resp.Code != 200 {
		t.Fatalf("qualified DELETE = %d: %s", resp.Code, resp.Body.String())
	}
	resp = call(otherKey, http.MethodGet, "/_subrouter/accounts", "")
	if !strings.Contains(resp.Body.String(), "apikey:main") {
		t.Fatal("tenant deletion removed another tenant account")
	}
}

func TestTenantManageAndUseKeysSharePoolWithoutSharingCrossTenantLeases(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	const useKey = "srt_11111111111111111111111111111111"
	const manageKey = "srt_22222222222222222222222222222222"
	created, err := registry.EnsureExternalRestricted("policy", "policy", useKey, []tenant.Capability{tenant.CapabilityUse})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.EnsureExternalRestricted("policy", "policy", manageKey, []tenant.Capability{tenant.CapabilityManageAccounts}); err != nil {
		t.Fatal(err)
	}
	other, otherKey, err := registry.Create("other")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:main", "key-a")
	writeTenantAPIKeyAccount(t, registry, other.ID, "apikey:main", "key-b")
	base := Server{}
	handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	call := func(key, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/t/"+key+path, strings.NewReader(body))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("%s returned %d, want %d", method, resp.Code, want)
		}
		return resp
	}
	const policyPath = "/_subrouter/accounts/codex/apikey:main"
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		call(useKey, method, policyPath, `{"enabled":false}`, http.StatusForbidden)
	}
	const leasePath = "/_subrouter/leases"
	const requestLease = `{"provider":"codex","sessionId":"shared-session","requiredAuthMode":"apikey"}`
	call(manageKey, http.MethodPost, leasePath, requestLease, http.StatusForbidden)
	issue := func(key, wantToken string) string {
		t.Helper()
		resp := call(key, http.MethodPost, leasePath, requestLease, http.StatusOK)
		var result struct {
			Lease struct {
				ID    string `json:"leaseId"`
				Token string `json:"token"`
			} `json:"lease"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Lease.ID == "" || result.Lease.Token != wantToken {
			t.Fatal("lease did not return the credential scoped to the tenant")
		}
		return result.Lease.ID
	}
	id := issue(useKey, "key-a")
	const event = `{"outcome":"success","statusCode":200}`
	call(otherKey, http.MethodPost, leasePath+"/"+id+"/events", event, http.StatusNotFound)
	call(useKey, http.MethodPost, leasePath+"/"+id+"/events", event, http.StatusNoContent)
	call(manageKey, http.MethodPatch, policyPath, `{"enabled":false}`, http.StatusOK)
	call(useKey, http.MethodPost, leasePath, requestLease, http.StatusServiceUnavailable)
	issue(otherKey, "key-b")
}

func TestAccountAdministrationPublishesWithoutScoringProviders(t *testing.T) {
	_, ref, _, _, sessions := newAccountPolicyAdminServer(t)
	server := Server{AccountRef: ref, Sessions: sessions,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
			t.Error("policy/delete administration fetched provider usage")
			return nil, 0
		},
	}
	handler := server.Handler()
	for _, step := range []struct{ method, body string }{{http.MethodPatch, `{"enabled":false}`}, {http.MethodDelete, ""}} {
		req := httptest.NewRequest(step.method, "/_subrouter/accounts/codex/shared", strings.NewReader(step.body))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != 200 {
			t.Fatalf("%s = %d: %s", step.method, resp.Code, resp.Body.String())
		}
	}
}

func TestTenantLegacyDeleteRejectsAmbiguousProviderLabel(t *testing.T) {
	_, ref, codex, claude, sessions := newAccountPolicyAdminServer(t)
	w := httptest.NewRecorder()
	handleTenantAccountDelete(&Server{AccountRef: ref, Sessions: sessions}, w, httptest.NewRequest("DELETE", "/_subrouter/accounts/shared", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("ambiguous legacy delete=%d: %s", w.Code, w.Body.String())
	}
	if _, ok, err := codex.FindStored("shared"); err != nil || !ok {
		t.Fatal("ambiguous delete removed Codex account")
	}
	if _, ok := claude.FindProfile("shared"); !ok {
		t.Fatal("ambiguous delete removed Claude account")
	}
}
