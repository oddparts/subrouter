package proxy

import (
	"encoding/json"
	"fmt"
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
		{name: "account and repair loops", max: replayablePostMaxAttempts, want: 429},
		{name: "no retry", headers: map[string]string{"X-Subrouter-No-Retry": "1"}, max: 1, want: 400},
		{name: "exact account", headers: map[string]string{"X-Subrouter-Account": "deepseek"}, max: 2, want: 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			credentials := map[string]bool{}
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
				credentials[r.Header.Get("Authorization")] = true
				mu.Unlock()
				if strings.Contains(string(raw), "enable_thinking") {
					http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: enable_thinking"}}`, 400)
					return
				}
				w.Header().Set("Retry-After", "60")
				http.Error(w, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"rate limit"}}`, 429)
			}))
			defer upstream.Close()
			s := Server{
				DeepSeekUpstream: mustParseURL(t, upstream.URL+"/deepseek"),
				Accounts: []accounts.Account{
					{ID: "deepseek", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "fake-d"},
				},
				Sessions: newSessionStore(t),
			}
			if tc.name == "account and repair loops" {
				for i := range replayablePostMaxAttempts {
					id := fmt.Sprintf("deepseek-%d", i)
					s.Accounts = append(s.Accounts, accounts.Account{ID: id, Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "fake-" + id})
				}
			}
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
			if tc.name == "account and repair loops" && len(credentials) < 2 {
				t.Fatal("account recovery did not try another DeepSeek credential")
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

func TestClaudeCodeChatUsesRegisteredProtocolPath(t *testing.T) {
	for _, tc := range []struct {
		provider accounts.Provider
		path     string
		stream   string
	}{
		{accounts.ProviderDeepSeek, "/deepseek/v1/chat/completions", `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"},
		{accounts.ProviderQwenToken, "/qwen-anthropic/v1/messages", `data: {"type":"message_start","message":{"usage":{}}}` + "\n\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}` + "\n\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n" +
			`data: {"type":"message_stop"}` + "\n\n"},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			var gotPath string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					jsonHandler(`{"data":[{"id":"shared-1"}]}`)(w, r)
					return
				}
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.stream)
			}))
			defer upstream.Close()
			s := Server{
				DeepSeekUpstream:      mustParseURL(t, upstream.URL+"/deepseek"),
				QwenTokenUpstream:     mustParseURL(t, upstream.URL+"/qwen-token"),
				QwenAnthropicUpstream: mustParseURL(t, upstream.URL+"/qwen-anthropic"),
				Accounts:              []accounts.Account{{ID: "key", Provider: tc.provider, AuthMode: accounts.AuthModeAPIKey, Token: "fake-key"}},
				Sessions:              newSessionStore(t),
			}
			t.Cleanup(claudeCodeBackground.Wait)
			rec := ccPost(t, s.Handler(), `{"model":"claude-sr.`+string(tc.provider)+`.shared-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if rec.Code != http.StatusOK || gotPath != tc.path || !strings.Contains(rec.Body.String(), `"text":"ok"`) {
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

func TestClaudeCodeQwenAliasKeepsItsBillingPool(t *testing.T) {
	catalog := jsonHandler(`{"data":[{"id":"shared-1"}]}`)
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/qwen-ai/v1/models":    catalog,
		"/token-plan/v1/models": catalog,
		"/qwen-ai/v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"subscription limit"}}`)
		},
		"/model-studio/v1/messages": jsonHandler(`{"type":"message","content":[{"type":"text","text":"from Model Studio"}],"stop_reason":"end_turn"}`),
	})
	h := Server{
		QwenOAuthUpstream:     up.url(t, "/qwen-ai/v1"),
		QwenTokenUpstream:     up.url(t, "/token-plan/v1"),
		QwenAnthropicUpstream: up.url(t, "/model-studio"),
		Accounts: []accounts.Account{
			{ID: "qwen-ai", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, Token: "fixture-qwen"},
			{ID: "model-studio", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-model-studio"},
		},
		Sessions: newSessionStore(t),
	}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	list := ccCatalogRequest(h)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "claude-sr.qwen-oauth.shared-1") {
		t.Fatalf("discovery status=%d body=%s", list.Code, list.Body.String())
	}
	up.mu.Lock()
	oauthCatalogCalls := len(up.bodies["/qwen-ai/v1/models"])
	tokenCatalogCalls := len(up.bodies["/token-plan/v1/models"])
	up.mu.Unlock()
	if oauthCatalogCalls == 0 || tokenCatalogCalls == 0 {
		t.Fatalf("catalog calls: Qwen.ai=%d Model Studio=%d", oauthCatalogCalls, tokenCatalogCalls)
	}
	const request = `{"model":"claude-sr.%s.shared-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	rec := ccPost(t, h, fmt.Sprintf(request, "qwen-oauth"), nil)
	if up.last("/qwen-ai/v1/chat/completions") == "" {
		t.Fatal("Qwen.ai alias did not reach Qwen.ai")
	}
	if up.last("/model-studio/v1/messages") != "" {
		t.Fatalf("Qwen.ai alias reached Model Studio after a 429: status=%d", rec.Code)
	}
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("Qwen.ai refusal: status=%d Retry-After=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}

	rec = ccPost(t, h, fmt.Sprintf(request, "qwen-token"), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from Model Studio") {
		t.Fatalf("explicit Model Studio alias: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
