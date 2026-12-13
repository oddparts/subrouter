package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestV2RejectsRetiredLeaseCredential(t *testing.T) {
	base := Server{}
	handler := base.Handler()
	tenants := (&MultiTenant{Base: base, Registry: tenant.NewRegistry(t.TempDir())}).Handler(handler)
	for _, test := range []struct {
		path    string
		handler http.Handler
	}{
		{"/api/v2/health", handler},
		{"/api/v2/admin/tenants", tenants},
	} {
		t.Run(test.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, test.path, nil)
			req.Header.Set("X-Subrouter-Lease", "retired")
			response := httptest.NewRecorder()
			test.handler.ServeHTTP(response, req)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusUnauthorized)
			}
			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload.Error.Code != "authentication_error" {
				t.Fatal("response did not contain a v2 authentication error")
			}
		})
	}
}
