package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/manaflow-ai/subrouter/internal/accounts"
)

func TestClaudeUpstreamAuthenticationFailureNamesGatewayAccountAction(t *testing.T) {
	for _, noRetry := range []bool{false, true} {
		t.Run(map[bool]string{false: "pooled", true: "no_retry"}[noRetry], func(t *testing.T) {
			calls := 0
			account := accounts.Account{ID: "private-account@example.test", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture-provider-token"}
			server := Server{Accounts: []accounts.Account{account}, Sessions: newSessionStore(t), ClaudeUpstream: mustParseURL(t, "https://claude.fixture.invalid"), LocalProxyToken: "fixture-gateway-key", Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 401, Header: http.Header{"Content-Type": []string{"application/json"}, "Request-Id": []string{"req_fixture_revoked"}}, Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."},"request_id":"req_fixture_revoked"}`)), Request: r}, nil
			})}
			request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":8,"messages":[{"role":"user","content":"ping"}]}`))
			request.Header.Set("Authorization", "Bearer fixture-gateway-key")
			if noRetry {
				request.Header.Set("X-Subrouter-No-Retry", "1")
			}
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
					Code    string `json:"code"`
				} `json:"error"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v: %s", err, response.Body.String())
			}
			if response.Code != http.StatusServiceUnavailable || body.Error.Type != "api_error" || body.Error.Code != "upstream_account_unavailable" {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			for _, text := range []string{"Subrouter", "subscription", "reauthorize"} {
				if !strings.Contains(body.Error.Message, text) {
					t.Errorf("missing %q: %s", text, body.Error.Message)
				}
			}
			if strings.Contains(response.Body.String(), account.ID) || strings.Contains(response.Body.String(), account.Token) {
				t.Fatal("inference response exposed private account metadata")
			}
			if body.RequestID != "req_fixture_revoked" || response.Header().Get("X-Subrouter-Upstream-Status") != "401" {
				t.Fatalf("missing original diagnosis: %s %v", response.Body.String(), response.Header())
			}
			if response.Header().Get("X-Should-Retry") != "false" || calls != 1 {
				t.Fatalf("unbounded retry: calls=%d headers=%v", calls, response.Header())
			}
		})
	}
}

func TestClaudeGatewayAuthenticationFailureRemains401(t *testing.T) {
	calls := 0
	server := Server{LocalProxyToken: "fixture-gateway-key", Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		t.Fatal("invalid gateway client reached provider")
		return nil, nil
	})}
	request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5","messages":[]}`))
	request.Header.Set("Authorization", "Bearer wrong-client-key")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != 401 || calls != 0 || response.Header().Get("X-Subrouter-Upstream-Status") != "" {
		t.Fatalf("status=%d calls=%d headers=%v", response.Code, calls, response.Header())
	}
}

func TestClaudeAccountAttentionKeepsUnprovenFailuresAndAPIKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		mode accounts.AuthMode
		body string
	}{
		{"unknown_401", 401, accounts.AuthModeOAuth, `{"error":{"type":"authentication_error","message":"request was not authorized"}}`},
		{"model_permission", 403, accounts.AuthModeOAuth, `{"error":{"type":"permission_error","message":"this model is unavailable"}}`},
		{"api_key", 401, accounts.AuthModeAPIKey, `{"error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: tc.code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			clarifyClaudeAccountFailure(response, accounts.Account{ID: "private", Provider: accounts.ProviderClaude, AuthMode: tc.mode})
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != tc.code || string(body) != tc.body || response.Header.Get("X-Subrouter-Upstream-Status") != "" {
				t.Fatalf("changed unproven failure: code=%d body=%s err=%v", response.StatusCode, body, err)
			}
		})
	}
}

func TestClaudeAccountAttentionDecodesAndReplacesCompressedErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		message string
	}{
		{"revoked", 401, `{"error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`, "subscription renewal"},
		{"organization", 403, `{"error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."}}`, "organization permission"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			_, _ = writer.Write([]byte(tc.body))
			_ = writer.Close()
			response := &http.Response{StatusCode: tc.code, Header: http.Header{"Content-Type": []string{"application/json"}, "Content-Encoding": []string{"gzip"}, "Request-Id": []string{"req_header_only"}, "Retry-After": []string{"600"}, "Www-Authenticate": []string{"Bearer fixture"}}, Body: io.NopCloser(bytes.NewReader(compressed.Bytes()))}
			clarifyClaudeAccountFailure(response, accounts.Account{ID: "private", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
			body, err := io.ReadAll(response.Body)
			if err != nil || !json.Valid(body) || response.StatusCode != 503 || !strings.Contains(string(body), tc.message) || !strings.Contains(string(body), "req_header_only") {
				t.Fatalf("code=%d body=%s err=%v", response.StatusCode, body, err)
			}
			for _, key := range []string{"Content-Encoding", "Retry-After", "WWW-Authenticate"} {
				if response.Header.Get(key) != "" {
					t.Errorf("stale error header %s", key)
				}
			}
		})
	}
}

func TestPhysicalResponseAttentionRetainsSentCredentialMode(t *testing.T) {
	old := accounts.Account{ID: "same", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture-old", CredentialVersion: "old-version"}
	server := &Server{Accounts: []accounts.Account{old}}
	request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader("{}"))
	attempt := standaloneUpstreamAttempt(request, server, old, nil)
	response, err := attempt.send(proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		server.Accounts[0] = accounts.Account{ID: old.ID, Provider: old.Provider, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-new", CredentialVersion: "new-version"}
		return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`))}, nil
	}), request, old)
	if err != nil {
		t.Fatal(err)
	}
	response = tagRoutedResponseAccount(response, accounts.Account{ID: old.ID, Provider: old.Provider, CredentialVersion: old.CredentialVersion})
	sent, ok := routedResponseAccount(response)
	if !ok || sent.AuthMode != accounts.AuthModeOAuth {
		t.Fatalf("lost actual credential mode: %+v", sent)
	}
	clarifyClaudeAccountFailure(response, sent)
	if response.StatusCode != 503 {
		t.Fatalf("late replacement hid upstream account action: %d", response.StatusCode)
	}
	if _, ok := attemptAccount(response.Request.Context()); !ok {
		t.Fatal("missing physical request provenance")
	}
}

func TestClaudeAccountAttentionWaitsForAllowedFailover(t *testing.T) {
	for _, mode := range []accounts.AuthMode{accounts.AuthModeOAuth, accounts.AuthModeAPIKey} {
		t.Run(string(mode), func(t *testing.T) {
			pool := []accounts.Account{{ID: "first", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture-first"}, {ID: "second", Provider: accounts.ProviderClaude, AuthMode: mode, Token: "fixture-second"}}
			sessions := newSessionStore(t)
			if _, err := sessions.Put("claude", "attention-failover", pool[0].ID, ""); err != nil {
				t.Fatal(err)
			}
			calls := 0
			server := Server{Accounts: pool, Sessions: sessions, ClaudeUpstream: mustParseURL(t, "https://claude.fixture.invalid"), Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				status, body := 401, `{"error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`
				second := r.Header.Get("Authorization") == "Bearer fixture-second" || r.Header.Get("X-Api-Key") == "fixture-second"
				if second && mode == accounts.AuthModeOAuth {
					status = 200
					body = `{"type":"message","role":"assistant","content":[],"stop_reason":"end_turn"}`
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":8,"messages":[{"role":"user","content":"ping"}]}`))
			request.Header.Set("X-Subrouter-Session", "attention-failover")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			want := 200
			if mode == accounts.AuthModeAPIKey {
				want = 401
			}
			if response.Code != want || calls != 2 || response.Header().Get("X-Subrouter-Upstream-Status") != "" {
				t.Fatalf("mode=%s status=%d calls=%d body=%s", mode, response.Code, calls, response.Body.String())
			}
		})
	}
}
