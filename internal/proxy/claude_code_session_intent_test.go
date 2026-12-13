package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func ccSessionIntentTestServer(t *testing.T) (http.Handler, *AccountRef, accounts.Account, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	coded, claude := &atomic.Int32{}, &atomic.Int32{}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			jsonHandler(`{"data":[{"id":"gpt-test"}]}`)(w, r)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses") {
			coded.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages") {
			claude.Add(1)
			jsonHandler(`{"type":"message","content":[{"type":"text","text":"default Claude"}],"stop_reason":"end_turn"}`)(w, r)
			return
		}
		t.Errorf("unexpected fake endpoint %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(up.Close)

	account := accounts.Account{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-oauth-old", CredentialVersion: "grant-old", AccountID: "chatgpt-fake"}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, accounts: []accounts.Account{account, {ID: "claude-key", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "fake-claude-key"}}}
	joinCCFixtureHealthWrites(t, ref)
	s := Server{ClaudeCodeClassifyWithSessionModel: true, AccountRef: ref, CodexUpstream: mustParseURL(t, up.URL+"/coded"), ClaudeUpstream: mustParseURL(t, up.URL+"/claude"), Sessions: newSessionStore(t), RefreshAccountFn: func(_ context.Context, a accounts.Account) (accounts.Account, error) { return a, nil }}
	h := s.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	return h, ref, account, coded, claude
}

func TestClaudeCodeClassifierKeepsIntentAcrossCredentialRotation(t *testing.T) {
	h, ref, account, coded, claude := ccSessionIntentTestServer(t)
	headers := map[string]string{"X-Claude-Code-Session-Id": "review-session"}
	first := ccPost(t, h, `{"model":"claude-sr.codex.gpt-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, headers)
	if first.Code != 200 {
		t.Fatalf("main request=%d", first.Code)
	}
	account.Token, account.CredentialVersion = "fake-oauth-new", "grant-new"
	ref.replace(account)
	classifier := `{"model":"claude-haiku-5-5","max_tokens":64,"system":[{"type":"text","text":"` + classifierPreamble + `. Rules."}],"messages":[{"role":"user","content":"judge"}]}`
	second := ccPost(t, h, classifier, headers)
	if second.Code != 200 || coded.Load() != 2 || claude.Load() != 0 {
		t.Fatalf("credential rotation changed classifier backend: status=%d coded=%d defaultClaude=%d", second.Code, coded.Load(), claude.Load())
	}
}

func TestClaudeCodeRememberedIntentCannotBypassAccountRemoval(t *testing.T) {
	h, ref, _, coded, claude := ccSessionIntentTestServer(t)
	headers := map[string]string{"X-Claude-Code-Session-Id": "review-session"}
	first := ccPost(t, h, `{"model":"claude-sr.codex.gpt-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, headers)
	if first.Code != 200 {
		t.Fatalf("main request=%d", first.Code)
	}
	ref.mu.Lock()
	remaining := ref.accounts[:0]
	for _, account := range ref.accounts {
		if account.Provider != accounts.ProviderCodex {
			remaining = append(remaining, account)
		}
	}
	ref.accounts = remaining
	ref.accountGeneration++
	ref.mu.Unlock()
	classifier := `{"model":"claude-haiku-5-5","max_tokens":64,"system":[{"type":"text","text":"` + classifierPreamble + `. Rules."}],"messages":[{"role":"user","content":"judge"}]}`
	second := ccPost(t, h, classifier, headers)
	if second.Code < 400 || coded.Load() != 1 || claude.Load() != 0 {
		t.Fatalf("removed backend silently changed classifier model: status=%d coded=%d defaultClaude=%d", second.Code, coded.Load(), claude.Load())
	}
}

func TestClaudeCodeClassifierIntentDoesNotCrossCallerAuthority(t *testing.T) {
	h, _, _, coded, claude := ccSessionIntentTestServer(t)
	headers := map[string]string{"X-Claude-Code-Session-Id": "same-session", "Authorization": "Bearer fake-caller-one"}
	first := ccPost(t, h, `{"model":"claude-sr.codex.gpt-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, headers)
	if first.Code != 200 {
		t.Fatalf("main=%d", first.Code)
	}
	headers["Authorization"] = "Bearer fake-caller-two"
	second := ccPost(t, h, `{"model":"claude-haiku-5-5","max_tokens":64,"system":[{"type":"text","text":"`+classifierPreamble+`. Rules."}],"messages":[{"role":"user","content":"judge"}]}`, headers)
	if second.Code != 200 || coded.Load() != 1 || claude.Load() != 1 {
		t.Fatalf("caller authority shared intent: status=%d codex=%d claude=%d", second.Code, coded.Load(), claude.Load())
	}
}

func TestClaudeCodeClassifierIntentDoesNotChangeBackendMode(t *testing.T) {
	h, ref, account, coded, claude := ccSessionIntentTestServer(t)
	headers := map[string]string{"X-Claude-Code-Session-Id": "same-session"}
	first := ccPost(t, h, `{"model":"claude-sr.codex.gpt-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, headers)
	if first.Code != 200 {
		t.Fatalf("main=%d", first.Code)
	}
	account.AuthMode = accounts.AuthModeAPIKey
	account.Token = "fake-api-key"
	ref.replace(account)
	second := ccPost(t, h, `{"model":"claude-haiku-5-5","max_tokens":64,"system":[{"type":"text","text":"`+classifierPreamble+`. Rules."}],"messages":[{"role":"user","content":"judge"}]}`, headers)
	if second.Code < 400 || coded.Load() != 1 || claude.Load() != 0 {
		t.Fatalf("removed OAuth backend changed intent: status=%d codex=%d claude=%d", second.Code, coded.Load(), claude.Load())
	}
}

func joinCCFixtureHealthWrites(t *testing.T, ref *AccountRef) {
	t.Helper()
	t.Cleanup(func() {
		health := ref.claudeHealthTracker.Load()
		if health == nil {
			return
		}
		deadline := time.After(5 * time.Second)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			health.mu.Lock()
			flushing := health.flushing
			health.mu.Unlock()
			if !flushing {
				return
			}
			select {
			case <-ticker.C:
			case <-deadline:
				t.Fatal("Claude health write did not finish before cleanup")
			}
		}
	})
}
