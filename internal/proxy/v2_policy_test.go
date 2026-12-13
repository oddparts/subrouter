package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestV2PolicyRevisionBindsOpaqueAccountAndPolicy(t *testing.T) {
	policy := accounts.AccountPolicy{Enabled: true, Priority: 4, EndsAt: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
	revision := v2PolicyRevision("k7m4xp2n", policy)
	if revision == "" || revision != v2PolicyRevision("k7m4xp2n", policy) {
		t.Fatalf("revision is empty or unstable: %q", revision)
	}
	if revision == v2PolicyRevision("different", policy) {
		t.Fatal("revision did not bind the account ID")
	}
	changed := policy
	changed.Priority++
	if revision == v2PolicyRevision("k7m4xp2n", changed) {
		t.Fatal("revision did not bind policy fields")
	}
}

func TestV2PolicyIfMatchRequiresCurrentStrongRevision(t *testing.T) {
	revision := v2PolicyRevision("k7m4xp2n", accounts.AccountPolicy{Enabled: true})
	if err := checkV2PolicyRevision(revision, revision); err != nil {
		t.Fatalf("current revision rejected: %v", err)
	}
	for _, tc := range []struct {
		name, header string
		want         error
	}{
		{name: "missing", header: "", want: errV2PolicyPreconditionRequired},
		{name: "stale", header: `"stale"`, want: errV2PolicyRevisionConflict},
		{name: "weak", header: "W/" + revision, want: errV2PolicyRevisionConflict},
		{name: "wildcard", header: "*", want: errV2PolicyRevisionConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkV2PolicyRevision(tc.header, revision); !errors.Is(err, tc.want) {
				t.Fatalf("check revision error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestV2PolicyGetAndPatchUseOpaqueIDAndRevision(t *testing.T) {
	account := accounts.Account{ID: "private@example.test", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "synthetic-token"}
	server, store := accountPolicyRoutingServer(t, account)
	if err := server.AccountRef.store.SaveStored(accounts.StoredCodexAccount{
		Email: account.ID, Provider: account.Provider,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "synthetic-key"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.AccountRef.ReloadSnapshot(); err != nil {
		t.Fatal(err)
	}
	server.v2IDs = newV2Identities(server.AccountRef.store.StoreDir())
	if err := store.Update(account.Provider, account.ID, accounts.AccountPolicy{Enabled: true, Priority: 3}); err != nil {
		t.Fatal(err)
	}
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	get := serveV2Policy(server, http.MethodGet, "/api/v2/admin/accounts/"+id+"/policy", id, "", "")
	if get.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", get.Code, get.Body.String())
	}
	var policy v2PolicyResponse
	if err := json.Unmarshal(get.Body.Bytes(), &policy); err != nil {
		t.Fatal(err)
	}
	if policy.Revision == "" || get.Header().Get("ETag") != policy.Revision || policy.Priority != 3 || !policy.Enabled {
		t.Fatalf("policy response = %+v, ETag %q", policy, get.Header().Get("ETag"))
	}
	if strings.Contains(get.Body.String(), account.ID) || strings.Contains(get.Body.String(), "synthetic-token") {
		t.Fatalf("policy response exposed private account data: %s", get.Body.String())
	}

	patch := serveV2Policy(server, http.MethodPatch, "/api/v2/admin/accounts/"+id+"/policy", id, policy.Revision, `{"enabled":false,"priority":9,"ends_at":null}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d: %s", patch.Code, patch.Body.String())
	}
	updated, err := store.Load(account.Provider, account.ID)
	if err != nil || updated.Enabled || updated.Priority != 9 || !updated.EndsAt.IsZero() {
		t.Fatalf("stored policy = %+v, error = %v", updated, err)
	}
	var updatedView v2PolicyResponse
	if err := json.Unmarshal(patch.Body.Bytes(), &updatedView); err != nil {
		t.Fatal(err)
	}
	if updatedView.Revision == policy.Revision || updatedView.Enabled || updatedView.Priority != 9 {
		t.Fatalf("updated policy response = %+v", updatedView)
	}
	stale := serveV2Policy(server, http.MethodPatch, "/api/v2/admin/accounts/"+id+"/policy", id, policy.Revision, `{"priority":10}`)
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), "revision_conflict") {
		t.Fatalf("stale PATCH = %d %s", stale.Code, stale.Body.String())
	}
	missing := serveV2Policy(server, http.MethodPatch, "/api/v2/admin/accounts/"+id+"/policy", id, "", `{"priority":10}`)
	if missing.Code != http.StatusPreconditionRequired {
		t.Fatalf("PATCH without If-Match = %d %s", missing.Code, missing.Body.String())
	}
}

func TestV2PolicyRejectsRawIDsAndUnsupportedActions(t *testing.T) {
	account := accounts.Account{ID: "private@example.test", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "synthetic-key"}
	server, _ := accountPolicyRoutingServer(t, account)
	server.v2IDs = newV2Identities(server.AccountRef.store.StoreDir())
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	raw := serveV2Policy(server, http.MethodGet, "/api/v2/admin/accounts/private%40example.test/policy", "private@example.test", "", "")
	if raw.Code != http.StatusNotFound {
		t.Fatalf("raw account ID status = %d, want 404: %s", raw.Code, raw.Body.String())
	}
	unsupported := serveV2Policy(server, http.MethodPost, "/api/v2/admin/accounts/"+id+"/rename", id, `"anything"`, `{"name":"new-name"}`)
	if unsupported.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported rename = %d: %s", unsupported.Code, unsupported.Body.String())
	}
	unsupported = serveV2Policy(server, http.MethodDelete, "/api/v2/admin/accounts/"+id, id, "", "")
	if unsupported.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported delete = %d: %s", unsupported.Code, unsupported.Body.String())
	}
}

func TestV2PolicyRenamePreservesOpaqueIDAndHidesNames(t *testing.T) {
	_, ref, _, claudeStore, sessions := newAccountPolicyAdminServer(t)
	account, err := exactAccountForProvider(ref.All(), accounts.ProviderClaude, "shared")
	if err != nil {
		t.Fatal(err)
	}
	server := Server{
		AccountRef: ref, Sessions: sessions, v2IDs: newV2Identities(ref.store.StoreDir()),
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
	}
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	get := serveV2Policy(&server, http.MethodGet, "/api/v2/admin/accounts/"+id+"/policy", id, "", "")
	var policy v2PolicyResponse
	if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &policy) != nil {
		t.Fatalf("GET policy = %d %s", get.Code, get.Body.String())
	}
	response := serveV2Policy(&server, http.MethodPost, "/api/v2/admin/accounts/"+id+"/rename", id, policy.Revision, `{"name":"renamed-private-profile"}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) || strings.Contains(response.Body.String(), "renamed-private-profile") || strings.Contains(response.Body.String(), "shared") {
		t.Fatalf("rename response = %d %s", response.Code, response.Body.String())
	}
	rename, err := server.v2Account(httptest.NewRequest(http.MethodGet, "/api/v2/accounts/"+id, nil), id)
	if err != nil || rename.Account.ID != "renamed-private-profile" {
		t.Fatalf("renamed opaque account = %q, err = %v", rename.Account.ID, err)
	}
	if _, found := claudeStore.FindProfile("renamed-private-profile"); !found {
		t.Fatal("renamed Claude profile was not published")
	}
}

func TestV2PolicyDeleteChecksRevisionBeforeCredentialRemoval(t *testing.T) {
	_, ref, codexStore, _, sessions := newAccountPolicyAdminServer(t)
	account, err := exactAccountForProvider(ref.All(), accounts.ProviderCodex, "shared")
	if err != nil {
		t.Fatal(err)
	}
	server := Server{AccountRef: ref, Sessions: sessions, v2IDs: newV2Identities(ref.store.StoreDir())}
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	get := serveV2Policy(&server, http.MethodGet, "/api/v2/admin/accounts/"+id+"/policy", id, "", "")
	var policy v2PolicyResponse
	if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &policy) != nil {
		t.Fatalf("GET policy = %d %s", get.Code, get.Body.String())
	}
	if err := ref.policyStore.Update(accounts.ProviderCodex, account.ID, accounts.AccountPolicy{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	stale := serveV2Policy(&server, http.MethodDelete, "/api/v2/admin/accounts/"+id, id, policy.Revision, "")
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale DELETE = %d %s", stale.Code, stale.Body.String())
	}
	if _, found, err := codexStore.FindStored(account.ID); err != nil || !found {
		t.Fatalf("stale DELETE changed credentials: found=%t err=%v", found, err)
	}
	get = serveV2Policy(&server, http.MethodGet, "/api/v2/admin/accounts/"+id+"/policy", id, "", "")
	if err := json.Unmarshal(get.Body.Bytes(), &policy); err != nil {
		t.Fatal(err)
	}
	deleted := serveV2Policy(&server, http.MethodDelete, "/api/v2/admin/accounts/"+id, id, policy.Revision, "")
	if deleted.Code != http.StatusOK || strings.Contains(deleted.Body.String(), account.ID) || strings.Contains(deleted.Body.String(), "codex-secret") {
		t.Fatalf("DELETE = %d %s", deleted.Code, deleted.Body.String())
	}
	if _, err := server.v2Account(httptest.NewRequest(http.MethodGet, "/api/v2/accounts/"+id, nil), id); !errors.Is(err, errAccountPolicyNotFound) {
		t.Fatalf("deleted account lookup error = %v", err)
	}
}

func TestV2PolicyRefreshReturnsOpaqueSafeStatus(t *testing.T) {
	_, ref, _, _, _ := newAccountPolicyAdminServer(t)
	account, err := exactAccountForProvider(ref.All(), accounts.ProviderCodex, "shared")
	if err != nil {
		t.Fatal(err)
	}
	server := Server{AccountRef: ref, v2IDs: newV2Identities(ref.store.StoreDir())}
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v2/admin/accounts/refresh", strings.NewReader(`{"account_id":"`+id+`"}`))
	response := httptest.NewRecorder()
	server.v2Policy(response, request)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), account.ID) || strings.Contains(response.Body.String(), "codex-secret") {
		t.Fatalf("refresh = %d %s", response.Code, response.Body.String())
	}
	var result struct {
		Accounts []v2RefreshResult `json:"accounts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Accounts) != 1 || result.Accounts[0].ID != id || result.Accounts[0].State != "not_checked" {
		t.Fatalf("refresh results = %+v, err = %v", result, err)
	}
}

func serveV2Policy(server *Server, method, path, id, revision, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.SetPathValue("id", id)
	if revision != "" {
		request.Header.Set("If-Match", revision)
	}
	response := httptest.NewRecorder()
	server.v2Policy(response, request)
	return response
}
