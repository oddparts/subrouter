package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestV2ImportsEnrollAndUpdateQwenConsole(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	ref := NewAccountRef(store, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	h := Server{AccountRef: ref, AccountImportToken: "fixture-import-token"}.Handler()
	const token = "fixture-import-token"
	const endpoint = "/api/v2/admin/imports"
	availability := v2ImportRequestForTest(h, http.MethodGet, endpoint, token, "", "")
	if availability.Code != http.StatusOK || !strings.Contains(availability.Body.String(), `"qwen-token"`) {
		t.Fatalf("Qwen import preflight status = %d", availability.Code)
	}
	const payload = `{"provider":"qwen-token","codex":{"email":"qwen-token:private-fixture","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"fixture-model-secret"}}}`
	result := v2ImportRequestForTest(h, http.MethodPost, endpoint, token, "enroll-qwen", payload)
	id := v2ImportResultID(t, result, "private-fixture", "fixture-model-secret")
	if replay := v2ImportRequestForTest(h, http.MethodPost, endpoint, token, "enroll-qwen", payload); replay.Code != http.StatusConflict {
		t.Fatalf("repeated import status = %d", replay.Code)
	}
	const console = `{"credential":{"access_token":"fixture-console-secret","account":"private@example.invalid"}}`
	updated := v2ImportRequestForTest(h, http.MethodPost, "/api/v2/admin/accounts/"+id+"/qwen-console", token, "", console)
	if got := v2ImportResultID(t, updated, "fixture-console-secret", "private@example.invalid"); got != id {
		t.Fatal("console update selected a different account")
	}
	denied := v2ImportRequestForTest(h, http.MethodPost, "/api/v2/admin/accounts/qwen-token:private-fixture/qwen-console", token, "", console)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("private ID accepted, status = %d", denied.Code)
	}
}

func TestV2TenantImportScopesRepair(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	_, one, err := registry.Create("one")
	if err != nil {
		t.Fatal(err)
	}
	_, two, err := registry.Create("two")
	if err != nil {
		t.Fatal(err)
	}
	h := (&MultiTenant{Registry: registry}).Handler(http.NotFoundHandler())
	const path = "/api/v2/admin/imports"
	const upload = `{"upload":{"provider":"openai-apikey","label":"private-fixture","apiKey":"sk-fixture-key"}}`
	result := v2ImportRequestForTest(h, http.MethodPost, path, one, "tenant-enroll", upload)
	id := v2ImportResultID(t, result, "private-fixture", "sk-fixture-key")
	repair := fmt.Sprintf(`{"target_account_id":%q,"upload":{"provider":"openai-apikey","label":"private-fixture","apiKey":"sk-fixture-replacement"}}`, id)
	if denied := v2ImportRequestForTest(h, http.MethodPost, path, two, "tenant-repair", repair); denied.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant repair status = %d", denied.Code)
	}
	updated := v2ImportRequestForTest(h, http.MethodPost, path, one, "tenant-repair", repair)
	if got := v2ImportResultID(t, updated, "private-fixture", "sk-fixture-replacement"); got != id {
		t.Fatal("repair changed the public account ID")
	}
}

func TestV2ClaudeWebBalanceUsesObservationTime(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	balances := newClaudeWebBalanceStore(filepath.Join(t.TempDir(), "balance.json"))
	balances.now = func() time.Time { return now }
	account := accounts.Account{Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, ID: "private-label", Email: "private@example.invalid"}
	server := Server{Accounts: []accounts.Account{account}, AdminToken: "fixture-admin-token", claudeWebBalances: balances, v2IDs: newV2Identities("")}
	id, err := server.v2IDs.id(account)
	if err != nil {
		t.Fatal(err)
	}
	h := server.Handler()
	path := "/api/v2/admin/accounts/" + id + "/claude-web-balance"
	const token = "fixture-admin-token"
	observed := now.Add(-time.Minute)
	body := fmt.Sprintf(`{"balance_cents":0,"observed_at":%q}`, observed.Format(time.RFC3339))
	result := v2ImportRequestForTest(h, http.MethodPost, path, token, "", body)
	if got := v2ImportResultID(t, result, account.ID, account.Email); got != id {
		t.Fatal("balance observation selected a different account")
	}
	withCookie := strings.Replace(body, "{", `{"sessionKey":"fixture-private-cookie",`, 1)
	denied := v2ImportRequestForTest(h, http.MethodPost, path, token, "", withCookie)
	if denied.Code != http.StatusBadRequest || strings.Contains(denied.Body.String(), "fixture-private-cookie") {
		t.Fatalf("cookie submission rejected safely, status = %d", denied.Code)
	}
	older := fmt.Sprintf(`{"balance_cents":900,"observed_at":%q}`, observed.Add(-time.Minute).Format(time.RFC3339))
	conflict := v2ImportRequestForTest(h, http.MethodPost, path, token, "", older)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("older balance status = %d", conflict.Code)
	}
	if record, ok := balances.record(account.Email); !ok || record.BalanceCents != 0 || !record.FetchedAt.Equal(observed) {
		t.Fatalf("stored balance = %+v, present = %v", record, ok)
	}
}

func v2ImportRequestForTest(h http.Handler, method, path, token, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func v2ImportResultID(t *testing.T, response *httptest.ResponseRecorder, privateValues ...string) string {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("import status = %d, want 200", response.Code)
	}
	for _, value := range privateValues {
		if strings.Contains(response.Body.String(), value) {
			t.Fatal("import response contained private account information")
		}
	}
	var result struct {
		OK        bool   `json:"ok"`
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !result.OK || !v2IdentityIDValid(result.AccountID) {
		t.Fatal("import response did not include an opaque account ID")
	}
	return result.AccountID
}
