//go:build claudeintegration && linux

package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/testutil/claudecode"
)

func TestClaudeCodeClientDiscoveryAndCompaction(t *testing.T) {
	const model, label, window = "fixture-1", "Local Integration Model", 32768
	const alias = "claude-sr.deepseek." + model
	const pickerPrompt, pickerReply = "fixture-picker-prompt", "fixture-picker-reply"
	const gatewayCredential = "test-gateway"
	const upstreamCredential = "test-deepseek"

	var inference, overflow, summaries, resumed atomic.Int32
	upstream := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[]}`),
		"/deepseek/v1/models": jsonHandler(fmt.Sprintf(`{"data":[{"id":%q,"display_name":%q,"context_window":%d}]}`, model, label, window)),
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			inference.Add(1)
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
			case strings.Contains(latest, pickerPrompt):
				reply = pickerReply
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
	catalogDelivered := make(chan struct{})
	var catalogOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r)
		if r.Method == http.MethodGet && r.URL.Path == "/claude-code/v1/models" {
			catalogOnce.Do(func() {
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("flush client catalog: %v", err)
					return
				}
				close(catalogDelivered)
			})
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(claudeCodeBackground.Wait)

	client := claudecode.New(t, server.URL+"/claude-code", gatewayCredential, claudeCodeTestedClientVersion)
	t.Run("picker", func(t *testing.T) {
		picker := client.StartTerminal(t)
		picker.WaitFor("❯")
		openPicker := func() {
			picker.Send("/model")
			picker.WaitFor("/model")
			picker.Send("\r")
		}
		openPicker()
		picker.WaitFor("Select model")
		select {
		case <-catalogDelivered:
		case <-time.After(12 * time.Second):
			t.Fatal("Claude Code did not fetch the gateway catalog")
		}

		const row = label + " · deepseek"
		entryPattern := regexp.MustCompile(`(?:^|[^0-9])([1-9])\.` +
			regexp.QuoteMeta(claudecode.VisibleText(row)) + `subrouter[a-z]+·33k\b`)
		var entry []string
		// The picker snapshots the catalog, including while the client processes a response.
		for range 3 {
			picker.Send("\x1b")
			picker.WaitFor("❯")
			openPicker()
			if visible, ok := picker.WaitForWithin(4*time.Second, "Select model", row, "· 33k"); ok {
				entry = entryPattern.FindStringSubmatch(visible)
				if entry != nil {
					break
				}
			}
		}
		if entry == nil {
			t.Fatalf("reopened model picker did not show a selectable %q with a 33k context window", row)
		}
		picker.Send(entry[1])
		picker.WaitFor("Set model to " + label)
		picker.Send(pickerPrompt)
		picker.WaitFor(pickerPrompt)
		picker.Send("\r")
		picker.WaitFor(pickerReply)
	})
	t.Run("compaction", func(t *testing.T) {
		stream := client.StartJSON(t, "--model", alias, "--system-prompt", "Fixture instructions")
		if claudeCodeTurn(t, stream, "fixture-original remembers the word MAPLE", "fixture-ready MAPLE") {
			t.Fatal("Claude Code compacted the first turn")
		}
		if !claudeCodeTurn(t, stream, "fixture-continue", "fixture-resumed") {
			t.Fatal("Claude Code did not report an automatic compaction boundary")
		}
		stream.CloseAndWait()
		if overflow.Load() != 1 || summaries.Load() != 1 || resumed.Load() != 1 {
			t.Fatalf("upstream calls: overflow=%d summary=%d resumed=%d, want one each", overflow.Load(), summaries.Load(), resumed.Load())
		}
	})
	t.Run("context limit", func(t *testing.T) {
		before := inference.Load()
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
		if inference.Load() != before {
			t.Fatal("the gateway forwarded an over-window prompt")
		}
	})
}

func claudeCodeTurn(t *testing.T, client *claudecode.JSONStream, prompt, want string) bool {
	t.Helper()
	client.Send(map[string]any{
		"type": "user", "message": map[string]string{"role": "user", "content": prompt},
		"session_id": "", "parent_tool_use_id": nil,
	})
	deadline := time.Now().Add(20 * time.Second)
	autoCompacted := false
	for {
		var event struct {
			Type            string `json:"type"`
			Subtype         string `json:"subtype"`
			Result          string `json:"result"`
			CompactMetadata struct {
				Trigger string `json:"trigger"`
			} `json:"compact_metadata"`
		}
		client.Read(deadline, &event)
		switch {
		case event.Type == "system" && event.Subtype == "compact_boundary":
			autoCompacted = autoCompacted || event.CompactMetadata.Trigger == "auto"
		case event.Type == "result":
			if event.Subtype != "success" || event.Result != want {
				t.Fatalf("Claude Code did not return %q (result subtype %q)", want, event.Subtype)
			}
			return autoCompacted
		}
	}
}
