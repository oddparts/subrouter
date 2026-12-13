package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/stackauth"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestV2TenantKeyLifecycle(t *testing.T) {
	base := Server{AdminToken: "test-tenant-operator"}
	registry := tenant.NewRegistry(t.TempDir())
	handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	request := func(method, path, body, identity, idem, revision string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v2/admin/tenants"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+identity)
		r.Header.Set("Content-Type", "application/json")
		if idem != "" {
			r.Header.Set("Idempotency-Key", idem)
		}
		if revision != "" {
			r.Header.Set("If-Match", revision)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d", method, w.Code, want)
		}
		return w
	}
	authority := base.AdminToken
	request(http.MethodPost, "", `{"name":"Acme"}`, authority, "", "", http.StatusBadRequest)
	request(http.MethodPost, "", `{"name":"Acme"} {}`, authority, "malformed", "", http.StatusBadRequest)
	resp := request(http.MethodPost, "", `{"name":"Acme"}`, authority, "create", "", http.StatusOK)
	if resp.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("tenant issuance response is cacheable")
	}
	var initial, issued struct {
		Tenant v2TenantView `json:"tenant"`
		Key    string       `json:"key"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &initial); err != nil || !tenant.ValidKeyFormat(initial.Key) {
		t.Fatal("tenant creation did not return a tenant credential")
	}
	replay := request(http.MethodPost, "", `{"name":"Acme"}`, authority, "create", "", http.StatusConflict)
	if strings.Contains(replay.Body.String(), initial.Key) {
		t.Fatal("idempotency replay returned a credential")
	}
	path := "/" + initial.Tenant.ID + "/keys"
	request(http.MethodPost, path, `{"capabilities":["use","use"]}`, authority, "duplicate", "", http.StatusBadRequest)
	resp = request(http.MethodPost, path, `{"capabilities":["use"]}`, authority, "scoped", "", http.StatusOK)
	if err := json.Unmarshal(resp.Body.Bytes(), &issued); err != nil || len(issued.Tenant.Keys) != 2 {
		t.Fatal("scoped issuance did not list both keys")
	}
	_, credential, ok, err := registry.ResolveFreshCredential(issued.Key)
	if err != nil || !ok || !credential.Allows(tenant.CapabilityUse) || credential.Allows(tenant.CapabilityManageAccounts) {
		t.Fatal("scoped key has incorrect authority")
	}
	request(http.MethodGet, "", "", initial.Key, "", "", http.StatusForbidden)
	listing := request(http.MethodGet, "", "", authority, "", "", http.StatusOK)
	if strings.Contains(listing.Body.String(), issued.Key) || strings.Contains(listing.Body.String(), credential.Prefix) || strings.Contains(listing.Body.String(), credential.Hash) {
		t.Fatal("tenant inventory exposed credential material")
	}
	var page struct {
		Data []v2TenantView `json:"data"`
	}
	if err := json.Unmarshal(listing.Body.Bytes(), &page); err != nil || len(page.Data) != 1 || len(page.Data[0].Keys) != 2 {
		t.Fatal("tenant inventory did not return a page of tenants with exact key references")
	}
	key := issued.Tenant.Keys[1]
	revokePath := path + "/" + key.ID
	request(http.MethodDelete, revokePath, "", authority, "", "", http.StatusPreconditionRequired)
	request(http.MethodDelete, revokePath, "", authority, "", "*", http.StatusConflict)
	request(http.MethodDelete, path+"/"+credential.Prefix, "", authority, "", key.Revision, http.StatusNotFound)
	request(http.MethodDelete, revokePath, "", authority, "", key.Revision, http.StatusOK)
	if _, ok, err := registry.ResolveFresh(issued.Key); err != nil || ok {
		t.Fatal("revoked tenant key still resolves")
	}
	if _, ok, err := registry.ResolveFresh(initial.Key); err != nil || !ok {
		t.Fatal("tenant's other key stopped resolving")
	}
}

func TestV2StackTenantProjectBindingAndDeletion(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	base := Server{AdminToken: "test-stack-operator"}
	claims := stackauth.Claims{Subject: "user", ProjectID: "wrong-project", SelectedTeamID: "team"}
	multi := &MultiTenant{
		Base: base, Registry: registry, PublicURL: "https://sr.example",
		StackProjectID: "project", StackVerifier: fakeStackVerifier{claims: claims},
		StackTeams:             fakeStackTeams{},
		StackTenantKeySecret:   []byte("0123456789abcdef0123456789abcdef"),
		StackTenantDeleteToken: []byte(testStackTenantDeleteToken),
	}
	handler := multi.Handler(base.Handler())
	request := func(method, suffix, body, controlHeader string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v2/auth/stack"+suffix, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer stack-access")
		r.Header.Set("Content-Type", "application/json")
		if controlHeader != "" {
			r.Header.Set(controlHeader, testStackTenantDeleteToken)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("Stack %s returned %d, want %d", method, w.Code, want)
		}
		return w
	}
	const exchangeControl = "X-Subrouter-Stack-Control-Token"
	const deleteControl = "X-Subrouter-Tenant-Delete-Token"
	body := `{"team_name":"Acme","capabilities":["use"]}`
	request(http.MethodPost, "", body, exchangeControl, http.StatusUnauthorized)
	request(http.MethodDelete, "/tenant", "", deleteControl, http.StatusUnauthorized)
	claims.ProjectID = "project"
	multi.StackVerifier = fakeStackVerifier{claims: claims}
	request(http.MethodPost, "", body, "", http.StatusUnauthorized)
	request(http.MethodPost, "", `{"team_id":"other-team"}`, exchangeControl, http.StatusForbidden)
	response := request(http.MethodPost, "", body, exchangeControl, http.StatusOK)
	var exchange struct {
		ID       string `json:"tenant_id"`
		Key      string `json:"tenant_key"`
		ProxyURL string `json:"proxy_url"`
	}
	if json.Unmarshal(response.Body.Bytes(), &exchange) != nil || exchange.ID != "team" || !tenant.ValidKeyFormat(exchange.Key) || exchange.ProxyURL != "https://sr.example/api/v2" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("Stack exchange did not return a separate bearer credential and API URL")
	}
	stored, key, ok, err := registry.ResolveFreshCredential(exchange.Key)
	if err != nil || !ok || !key.Allows(tenant.CapabilityUse) || key.Allows(tenant.CapabilityManageAccounts) {
		t.Fatal("Stack exchange did not issue the requested key scope")
	}
	path := "/api/v2/admin/tenants/" + stored.ID + "/keys/" + key.Reference(stored.ID)
	revoke := httptest.NewRequest(http.MethodDelete, path, nil)
	revoke.Header.Set("Authorization", "Bearer "+base.AdminToken)
	revoke.Header.Set("If-Match", key.Revision(stored.ID))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, revoke)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Stack key revocation returned %d, want 422", w.Code)
	}
	request(http.MethodDelete, "/tenant", "", exchangeControl, http.StatusUnauthorized)
	request(http.MethodDelete, "/tenant", "", deleteControl, http.StatusOK)
	if _, ok, err := registry.ResolveFresh(exchange.Key); err != nil || ok {
		t.Fatal("deleted Stack tenant's credential still resolves")
	}
	request(http.MethodPost, "", body, exchangeControl, http.StatusGone)
}
