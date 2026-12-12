//go:build claudeintegration

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestClaudeCodeClientDiscoveryAndCompaction(t *testing.T) {
	binary := os.Getenv("CLAUDE_CODE_TEST_BINARY")
	if !filepath.IsAbs(binary) {
		t.Fatal("set CLAUDE_CODE_TEST_BINARY to the absolute path of the pinned Claude Code executable")
	}

	const model, label, window = "fixture-1", "Local Integration Model", 32768
	const alias = "claude-sr.deepseek." + model
	const gatewayCredential = "test-gateway"
	const upstreamCredential = "test-deepseek"

	var overflow, summaries, resumed atomic.Int32
	upstream := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[]}`),
		"/deepseek/v1/models": jsonHandler(fmt.Sprintf(`{"data":[{"id":%q,"display_name":%q,"context_window":%d}]}`, model, label, window)),
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+upstreamCredential {
				t.Error("translated request used the wrong credential")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != model {
				t.Errorf("translated request failed to select fixture model: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var history strings.Builder
			var latest string
			for _, message := range req.Messages {
				fmt.Fprintln(&history, message.Content)
				if message.Role == "user" {
					latest = fmt.Sprint(message.Content)
				}
			}
			text := history.String()
			original := strings.Contains(text, "fixture-original")
			summary := strings.Contains(text, "fixture-compacted")
			continuation := strings.Contains(latest, "fixture-continue")
			var reply string
			switch {
			case strings.Contains(latest, "CRITICAL: Respond with TEXT ONLY") && strings.Contains(latest, "<summary>") && strings.Contains(text, "fixture-ready"):
				summaries.Add(1)
				reply = "<summary>fixture-compacted remembers the word MAPLE</summary>"
			case continuation && summary && !original:
				resumed.Add(1)
				reply = "fixture-resumed"
			case continuation && original && !summary:
				overflow.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}`)
				return
			case strings.Contains(latest, "fixture-original"):
				reply = "fixture-ready MAPLE"
			default:
				t.Errorf("unexpected inference (original=%t, summary=%t, continuation=%t)", original, summary, continuation)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", reply)
		},
	})
	router := Server{
		LocalProxyToken: gatewayCredential,
		ClaudeUpstream:  upstream.url(t, "/claude"), DeepSeekUpstream: upstream.url(t, "/deepseek"),
		Accounts: []accounts.Account{
			{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "test-claude"},
			{ID: "fixture", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: upstreamCredential},
		},
		Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20,
	}.Handler()
	clientDir := t.TempDir()
	var catalogReady sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r)
		if r.Method == http.MethodGet && r.URL.Path == "/claude-code/v1/models" {
			catalogReady.Do(func() {
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("flush client catalog: %v", err)
					return
				}
				if err := os.WriteFile(filepath.Join(clientDir, "catalog-ready"), nil, 0o600); err != nil {
					t.Errorf("signal client catalog completion: %v", err)
				}
			})
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(claudeCodeBackground.Wait)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-B", "../../tools/claude-code-integration.py", binary, server.URL+"/claude-code", gatewayCredential, claudeCodeTestedClientVersion, alias, label, clientDir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("native client integration: %v\n%s", err, output)
	}
	if overflow.Load() != 1 || summaries.Load() != 1 || resumed.Load() != 1 {
		t.Fatalf("upstream calls: overflow=%d summary=%d resumed=%d, want one each", overflow.Load(), summaries.Load(), resumed.Load())
	}
	before := upstream.last("/deepseek/v1/chat/completions")
	body := fmt.Appendf(nil, `{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":%q}]}`, alias, strings.Repeat("word ", window))
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/claude-code/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+gatewayCredential)
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var failure struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&failure); err != nil {
		t.Fatal("decode context-limit error:", err)
	}
	var estimate, limit int
	_, err = fmt.Sscanf(failure.Error.Message, "prompt is too long: %d tokens > %d maximum", &estimate, &limit)
	if err != nil || response.StatusCode != http.StatusBadRequest || failure.Error.Type != "invalid_request_error" || estimate <= window || limit != window {
		t.Fatalf("catalog context window check returned %d %q (%v)", response.StatusCode, failure.Error.Message, err)
	}
	if upstream.last("/deepseek/v1/chat/completions") != before {
		t.Fatal("the gateway forwarded an over-window prompt")
	}
}
