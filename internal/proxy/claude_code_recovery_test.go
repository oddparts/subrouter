package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestClaudeCodeRecoverySharesOnePhysicalBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		max     int
		want    int
	}{
		{name: "route and repair loops", max: replayablePostMaxAttempts, want: 429},
		{name: "no retry", headers: map[string]string{"X-Subrouter-No-Retry": "1"}, max: 1, want: 400},
		{name: "exact account", headers: map[string]string{"X-Subrouter-Account": "deepseek"}, max: 2, want: 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					jsonHandler(`{"data":[{"id":"shared-1"}]}`)(w, r)
					return
				}
				if tc.name == "exact account" && r.Header.Get("Authorization") != "Bearer fake-d" {
					t.Error("translated request changed pinned credential")
				}
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				if strings.Contains(string(raw), "enable_thinking") {
					http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: enable_thinking"}}`, 400)
					return
				}
				w.Header().Set("Retry-After", "60")
				http.Error(w, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"rate limit"}}`, 429)
			}))
			defer upstream.Close()
			s := Server{DeepSeekUpstream: mustParseURL(t, upstream.URL+"/deepseek"), TogetherUpstream: mustParseURL(t, upstream.URL+"/together"), FireworksUpstream: mustParseURL(t, upstream.URL+"/fireworks"), OpenRouterUpstream: mustParseURL(t, upstream.URL+"/openrouter"), Accounts: []accounts.Account{
				{ID: "deepseek", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "fake-d"},
				{ID: "together", Provider: accounts.ProviderTogether, AuthMode: accounts.AuthModeAPIKey, Token: "fake-t"},
				{ID: "fireworks", Provider: accounts.ProviderFireworks, AuthMode: accounts.AuthModeAPIKey, Token: "fake-f"},
				{ID: "openrouter", Provider: accounts.ProviderOpenRouter, AuthMode: accounts.AuthModeAPIKey, Token: "fake-o"},
			}, Sessions: newSessionStore(t)}
			if tc.name == "exact account" {
				s.Accounts = append(s.Accounts, accounts.Account{ID: "a-other-deepseek", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "fake-other-d"})
			}
			h := s.Handler()
			t.Cleanup(claudeCodeBackground.Wait)
			list := httptest.NewRequest("GET", "http://subrouter.local/claude-code/v1/models", nil)
			for k, v := range tc.headers {
				list.Header.Set(k, v)
			}
			h.ServeHTTP(httptest.NewRecorder(), list)
			rec := ccPost(t, h, `{"model":"claude-sr.deepseek.shared-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, tc.headers)
			mu.Lock()
			defer mu.Unlock()
			if rec.Code != tc.want || len(paths) != tc.max {
				t.Fatalf("status=%d sends=%d paths=%v body=%s", rec.Code, len(paths), paths, rec.Body.String())
			}
			if tc.name == "exact account" {
				for _, path := range paths {
					if !strings.HasPrefix(path, "/deepseek/") {
						t.Fatalf("pinned request changed backend: %v", paths)
					}
				}
			}
		})
	}
}

func TestClaudeCodeLeasedChatUsesRegisteredProtocolPath(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderDeepSeek, accounts.ProviderQwenToken} {
		t.Run(string(provider), func(t *testing.T) {
			var gotPath string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					jsonHandler(`{"data":[{"id":"shared-1"}]}`)(w, r)
					return
				}
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer upstream.Close()
			leases := newSessionLeaseStore()
			lease, err := leases.put(sessionLease{ScopeKey: "scope", Provider: provider, AuthMode: accounts.AuthModeAPIKey, AccountID: "key", Model: "shared-1", Agent: string(provider), SessionKey: "bound"})
			if err != nil {
				t.Fatal(err)
			}
			s := Server{RequireSessionLease: true, sessionLeases: leases, DeepSeekUpstream: mustParseURL(t, upstream.URL+"/deepseek"), QwenTokenUpstream: mustParseURL(t, upstream.URL+"/qwen-token"), QwenAnthropicUpstream: mustParseURL(t, upstream.URL+"/qwen-anthropic"), Accounts: []accounts.Account{{ID: "key", Provider: provider, AuthMode: accounts.AuthModeAPIKey, Token: "fake-key"}}, Sessions: newSessionStore(t)}
			h := s.Handler()
			t.Cleanup(claudeCodeBackground.Wait)
			rec := ccPost(t, h, `{"model":"claude-sr.`+string(provider)+`.shared-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Subrouter-Lease": lease.Token})
			if rec.Code != 200 || !strings.HasSuffix(gotPath, "/chat/completions") || strings.Contains(gotPath, "/v1/") {
				t.Fatalf("status=%d path=%s body=%s", rec.Code, gotPath, rec.Body.String())
			}
		})
	}
}

func TestClaudeCodeRecoveryDoesNotTreatRequest403AsPoolFailure(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"shared-1"}]}`),
		"/deepseek/v1/models": jsonHandler(`{"data":[{"id":"shared-1"}]}`),
		"/kimi/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"type":"permission_error","message":"request policy rejected"}}`, 403)
		},
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			t.Error("request-level 403 changed backend")
			jsonHandler(`{}`)(w, r)
		},
	})
	h := ccTestServer(t, up)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://subrouter.local/claude-code/v1/models", nil))
	rec := ccPost(t, h, `{"model":"claude-sr.kimi.shared-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 403 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := up.last("/deepseek/v1/chat/completions"); got != "" {
		t.Fatalf("alternate request=%s", got)
	}
}
