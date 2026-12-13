package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestCodexExplicitProviderUsesPlatformKeys(t *testing.T) {
	for _, tc := range []struct {
		name, header, path string
		apiKey             bool
		wantStatus         int
		wantCalls          int
	}{
		{"existing OpenAI selector", "X-Subrouter-OpenAI", "/responses", true, http.StatusOK, 1},
		{"legacy Responses URL", "X-Subrouter-OpenAI", "/backend-api/codex/responses", true, http.StatusOK, 1},
		{"unconfigured Platform pool", "X-Subrouter-OpenAI", "/responses", false, http.StatusServiceUnavailable, 0},
		{"Platform compact unsupported", "X-Subrouter-OpenAI", "/responses/compact", true, http.StatusBadRequest, 0},
		{"retired Azure selector", "X-Subrouter-Azure", "/responses", true, http.StatusGone, 0},
		{"retired Bedrock gateway", "", "/bedrock/model/fixture/invoke", true, http.StatusNotFound, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-platform" {
					t.Error("explicit Platform request reached the wrong route or account")
				}
				if r.Header.Get(tc.header) != "" {
					t.Error("provider selector leaked upstream")
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode upstream body: %v", err)
				}
				for _, key := range []string{"session_id", "conversation_id", "thread_id"} {
					if _, exists := body[key]; exists {
						t.Errorf("ChatGPT-only field %s leaked upstream", key)
					}
				}
				if string(body["input"]) != `"hi"` {
					t.Error("Platform request lost its original input")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"platform-response"}`)
			}))
			defer upstream.Close()
			s := Server{
				Accounts: []accounts.Account{{ID: "subscription", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-subscription"}},
				Sessions: newSessionStore(t), APIUpstream: mustParseURL(t, upstream.URL), CodexUpstream: mustParseURL(t, upstream.URL),
			}
			if tc.apiKey {
				s.Accounts = append(s.Accounts, accounts.Account{ID: "apikey:platform", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-platform"})
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"test","input":"hi","session_id":"session","conversation_id":"conversation","thread_id":"thread"}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.header != "" {
				req.Header.Set(tc.header, "force")
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || calls != tc.wantCalls {
				t.Fatalf("HTTP %d, upstream calls %d; want HTTP %d and %d calls", rec.Code, calls, tc.wantStatus, tc.wantCalls)
			}
		})
	}
}
