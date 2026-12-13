package proxy

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestStripClaudeUnsupportedFields(t *testing.T) {
	in := []byte(`{"model":"claude-fable-5","context_management":{"edits":[]},"max_tokens":8,"messages":[]}`)
	out := stripClaudeUnsupportedFields(in)
	if strings.Contains(string(out), "context_management") {
		t.Fatalf("context_management not stripped: %s", out)
	}
	if !strings.Contains(string(out), "claude-fable-5") || !strings.Contains(string(out), "max_tokens") {
		t.Fatalf("other fields lost: %s", out)
	}
	// No context_management => unchanged.
	clean := []byte(`{"model":"claude-fable-5"}`)
	if string(stripClaudeUnsupportedFields(clean)) != string(clean) {
		t.Fatalf("clean body altered")
	}
}

func TestClaudeFableRequestDetection(t *testing.T) {
	s := Server{MaxBodyBytes: 1 << 20, ClaudeFableAPIKey: "sk-ant-fable-key"}
	fable := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-fable-5","messages":[]}`))
	fable.Header.Set("Content-Type", "application/json")
	if !s.claudeFableRequest(fable) {
		t.Fatal("fable messages POST should be detected")
	}
	// The body must survive the probe for the normal proxy path.
	b, _ := io.ReadAll(fable.Body)
	if !strings.Contains(string(b), "claude-fable-5") {
		t.Fatalf("request body not restored after probe: %q", b)
	}
	opus := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`))
	opus.Header.Set("Content-Type", "application/json")
	if s.claudeFableRequest(opus) {
		t.Fatal("opus must NOT be detected as fable")
	}
	b, _ = io.ReadAll(opus.Body)
	if !strings.Contains(string(b), "claude-opus-4-8") {
		t.Fatalf("request body not restored for non-fable: %q", b)
	}
	get := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
	if s.claudeFableRequest(get) {
		t.Fatal("GET must not be detected as fable")
	}
}

func TestServeClaudeFableFallbackViaAPIKey(t *testing.T) {
	var captured *http.Request
	var capturedBody string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		captured = req
		b, _ := io.ReadAll(req.Body)
		capturedBody = string(b)
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"output_tokens":3}}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	s := Server{ClaudeFableAPIKey: "sk-ant-fable-key", Transport: rt}

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-fable-5","context_management":{"edits":[]},"max_tokens":8,"messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer oauth-should-be-dropped")
	rec := httptest.NewRecorder()

	if !s.serveClaudeFableFallback(rec, req) {
		t.Fatal("expected fable request to be handled")
	}
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if captured == nil {
		t.Fatal("no upstream request captured")
	}
	if captured.URL.String() != "https://api.anthropic.com/v1/messages" {
		t.Fatalf("upstream URL = %q", captured.URL.String())
	}
	if captured.Header.Get("X-Api-Key") != "sk-ant-fable-key" {
		t.Fatalf("x-api-key = %q, want the fable key", captured.Header.Get("X-Api-Key"))
	}
	if captured.Header.Get("Authorization") != "" {
		t.Fatalf("Authorization should be dropped, got %q", captured.Header.Get("Authorization"))
	}
	if strings.Contains(capturedBody, "context_management") {
		t.Fatalf("context_management not stripped from forwarded body: %s", capturedBody)
	}
}

func TestUsageLimitRetryTransportClaudeFableFallsBackAfterPoolExhausted(t *testing.T) {
	server, store := claudeFailoverServer(t)
	if _, err := store.Put("claude", "session-fable", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	// Every OAuth account is genuinely out of quota.
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)),
			Header:     h,
		}
	}}
	server.ClaudeFableAPIKey = "fixture-fable"
	server.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Api-Key") != "fixture-fable" {
			t.Error("fallback did not select the dedicated Anthropic key")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"output_tokens":3}}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	fableBody := []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(fableBody))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fableBody)), nil }
	req.Header.Set("Authorization", "Bearer tok-cooked")
	transport := usageLimitRetryTransport{
		base:        stub,
		server:      &server,
		provider:    accounts.ProviderClaude,
		agent:       "claude",
		session:     "session-fable",
		account:     "cooked@example.com",
		method:      http.MethodPost,
		path:        "/v1/messages",
		maxAttempts: 4,
		fableFallback: func() (*http.Response, bool) {
			return server.claudeFableFallbackResponse(req, fableBody)
		},
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from Fable fallback after pool exhausted", response.StatusCode)
	}
	if stub.calls != 2 {
		t.Fatalf("pool attempts = %d, want 2 (both OAuth accounts tried before fallback)", stub.calls)
	}
	body, _ := io.ReadAll(response.Body)
	if !strings.Contains(string(body), `"type":"message"`) {
		t.Fatalf("fallback body = %q, want Anthropic message", body)
	}
}

func TestUsageLimitRetryTransportClaudeFableFallbackSuppressesExhaustedLog(t *testing.T) {
	server, store := claudeFailoverServer(t)
	if _, err := store.Put("claude", "session-fable", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)),
			Header:     h,
		}
	}}
	server.ClaudeFableAPIKey = "fixture-fable"
	server.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"output_tokens":3}}`)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	fableBody := []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(fableBody))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fableBody)), nil }
	req.Header.Set("Authorization", "Bearer tok-cooked")
	transport := usageLimitRetryTransport{
		base:        stub,
		server:      &server,
		logger:      logger,
		provider:    accounts.ProviderClaude,
		agent:       "claude",
		session:     "session-fable",
		account:     "cooked@example.com",
		method:      http.MethodPost,
		path:        "/v1/messages",
		maxAttempts: 4,
		fableFallback: func() (*http.Response, bool) {
			return server.claudeFableFallbackResponse(req, fableBody)
		},
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from Fable fallback after pool exhausted", response.StatusCode)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "serving claude fable via fallback chain") {
		t.Fatalf("expected fable fallback save log; logs=\n%s", logs)
	}
	if strings.Contains(logs, "returned to client after failover exhausted") {
		t.Fatalf("did not expect client-facing failover-exhaustion signal on fallback save; logs=\n%s", logs)
	}
}

func TestUsageLimitRetryTransportClaudeFableFallbackFailureLogsExhausted(t *testing.T) {
	server, store := claudeFailoverServer(t)
	if _, err := store.Put("claude", "session-fable", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Error"}}`)),
			Header:     h,
		}
	}}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	fableBody := []byte(`{"model":"claude-fable-5","max_tokens":8,"messages":[]}`)
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(fableBody))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(fableBody)), nil }
	req.Header.Set("Authorization", "Bearer tok-cooked")
	transport := usageLimitRetryTransport{
		base:        stub,
		server:      &server,
		logger:      logger,
		provider:    accounts.ProviderClaude,
		agent:       "claude",
		session:     "session-fable",
		account:     "cooked@example.com",
		method:      http.MethodPost,
		path:        "/v1/messages",
		maxAttempts: 4,
		fableFallback: func() (*http.Response, bool) {
			return nil, false
		},
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want pool 429", response.StatusCode)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "claude rate-limit returned to client after failover exhausted") {
		t.Fatalf("expected client-facing failover-exhaustion signal; logs=\n%s", logs)
	}
}

func TestOauthRetryCandidateSkipsAPIKeyAccountsWhenOAuthOnly(t *testing.T) {
	server, _ := claudeFailoverServer(t)
	server.Accounts = append(server.Accounts, accounts.Account{
		ID: "apikey-fallback", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "sk-ant-pool-key",
	})
	tried := map[string]struct{}{
		"cooked@example.com": {},
		"fresh@example.com":  {},
	}
	if _, err := server.oauthRetryCandidate(t.Context(), accounts.ProviderClaude, "claude", "s", "", "", tried, true, false); err == nil {
		t.Fatal("oauthOnly must not hand out the API-key pool account")
	}
	account, err := server.oauthRetryCandidate(t.Context(), accounts.ProviderClaude, "claude", "s", "", "", tried, false, false)
	if err != nil {
		t.Fatalf("non-oauthOnly retry should use the API-key account: %v", err)
	}
	if account.AuthMode != accounts.AuthModeAPIKey {
		t.Fatalf("account = %+v, want the API-key fallback", account)
	}
}

func TestUpgradeEphemeralCacheTTL(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],` +
		`"tools":[{"name":"Bash","input_schema":{},"cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"escaped literal: \"cache_control\":{\"type\":\"ephemeral\"}","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`)
	got := string(upgradeEphemeralCacheTTL(body))
	if n := strings.Count(got, `"cache_control":{"type":"ephemeral","ttl":"1h"}`); n != 2 {
		t.Fatalf("upgraded blocks = %d, want 2 (system and tools): %s", n, got)
	}
	if !strings.Contains(got, `"ttl":"5m"`) {
		t.Fatalf("explicit 5m ttl must be respected: %s", got)
	}
	if !strings.Contains(got, `escaped literal: \"cache_control\"`) {
		t.Fatalf("string content must be untouched: %s", got)
	}
}
