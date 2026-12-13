package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestV2LeaseInferenceUsesVerifiedNativeOperationAndAccounting(t *testing.T) {
	var path, authorization string
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path, authorization = req.URL.Path, req.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"resp-1","status":"completed"}`))}, nil
	})
	account := accounts.Account{ID: "codex:work", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "account-token", AccountID: "chatgpt-account"}
	leases := newSessionLeaseStore()
	lease, err := leases.put(sessionLease{Provider: account.Provider, AuthMode: account.AuthMode, AccountID: account.ID, Agent: "codex", SessionKey: "session-1", Model: "gpt-5.4"})
	if err != nil {
		t.Fatal(err)
	}
	h := Server{
		Accounts:        []accounts.Account{account},
		CodexUpstream:   mustParseURL(t, "https://codex.invalid"),
		Transport:       transport,
		sessionLeases:   leases,
		LocalProxyToken: "local-only",
		Sessions:        newSessionStore(t),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
	}.Handler()
	r := httptest.NewRequest(http.MethodPost, v2Base+"/c/openai/responses", strings.NewReader(`{"model":"gpt-5.4","input":[]}`))
	r.Header.Set("Authorization", "Bearer local-only")
	r.Header.Set("X-Subrouter-Lease", lease.Token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if path != "/responses" || authorization != "Bearer account-token" {
		t.Fatalf("upstream path=%q auth=%q", path, authorization)
	}
	if !strings.Contains(w.Body.String(), `"subrouter"`) || !strings.Contains(w.Body.String(), `"account_id"`) {
		t.Fatalf("response lacks native v2 accounting: %s", w.Body.String())
	}

	for _, endpoint := range []string{
		"/c/openai/responses/compact",
		"/c/anthropic/v1/messages/count_tokens",
		"/p/codex/responses",
	} {
		bad := httptest.NewRequest(http.MethodPost, v2Base+endpoint, strings.NewReader(`{"model":"gpt-5.4"}`))
		bad.Header.Set("Authorization", "Bearer local-only")
		bad.Header.Set("X-Subrouter-Lease", lease.Token)
		bad.Header.Set("Content-Type", "application/json")
		denied := httptest.NewRecorder()
		h.ServeHTTP(denied, bad)
		if denied.Code != http.StatusForbidden {
			t.Errorf("%s status=%d, want 403", endpoint, denied.Code)
		}
	}
}

func TestV2LeaseModelBoundCatalogOnlyReturnsLeasedModel(t *testing.T) {
	var requests int
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Path != "/models" || req.URL.Query().Get("client_version") != piCodexVersion {
			t.Errorf("catalog request=%s", req.URL.String())
		}
		body := `{"models":[{"slug":"gpt-5.4","display_name":"GPT 5.4","visibility":"list","context_window":100000},{"slug":"gpt-5.3","display_name":"GPT 5.3","visibility":"list","context_window":100000}]}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	account := accounts.Account{ID: "codex:work", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "account-token", AccountID: "chatgpt-account"}
	leases := newSessionLeaseStore()
	lease, err := leases.put(sessionLease{Provider: account.Provider, AuthMode: account.AuthMode, AccountID: account.ID, Agent: "codex", SessionKey: "session-1", Model: "gpt-5.4"})
	if err != nil {
		t.Fatal(err)
	}
	h := Server{
		Accounts:        []accounts.Account{account},
		CodexUpstream:   mustParseURL(t, "https://codex.invalid"),
		Transport:       transport,
		sessionLeases:   leases,
		LocalProxyToken: "local-only",
		Sessions:        newSessionStore(t),
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
	}.Handler()
	r := httptest.NewRequest(http.MethodGet, v2Base+"/models", nil)
	r.Header.Set("Authorization", "Bearer local-only")
	r.Header.Set("X-Subrouter-Lease", lease.Token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	var catalog struct {
		Data     []piModel         `json:"data"`
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Data) != 1 || catalog.Data[0].ID != "gpt-5.4" || len(catalog.Accounts) != 0 {
		t.Fatalf("catalog escaped the lease scope: %+v", catalog)
	}
	if requests != 1 {
		t.Fatalf("catalog requests=%d, want one bound account read", requests)
	}

	other := httptest.NewRequest(http.MethodGet, v2Base+"/models/gpt-5.3", nil)
	other.Header.Set("Authorization", "Bearer local-only")
	other.Header.Set("X-Subrouter-Lease", lease.Token)
	denied := httptest.NewRecorder()
	h.ServeHTTP(denied, other)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("other model status=%d, want 404", denied.Code)
	}
}
