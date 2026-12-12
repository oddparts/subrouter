package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/session"
)

func TestParseClaudeCodeModel(t *testing.T) {
	for _, tc := range []struct{ in, route, id string }{
		{"claude-sonnet-5-5", "claude", "claude-sonnet-5-5"},
		{"claude-sr.qwen-token.qwen3.8-max", "qwen-token", "qwen3.8-max"},
		{"claude-sr.codex.gpt-6.1-sol[1m]", "codex", "gpt-6.1-sol"},
	} {
		route, id, _ := parseClaudeCodeModel(tc.in)
		if route != tc.route || id != tc.id {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.in, route, id, tc.route, tc.id)
		}
	}
}

func ccDecode(t *testing.T, raw string) ccRequest {
	t.Helper()
	var req ccRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestCCToChatMapsRolesToolsAndMedia(t *testing.T) {
	req := ccDecode(t, `{"model":"m","max_tokens":100,"system":[{"type":"text","text":"sys"}],"tool_choice":{"type":"any"},
		"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"Later","input_schema":{"type":"object"},"defer_loading":true},{"name":"DeferredToolPlaceholder","input_schema":{"type":"object"},"defer_loading":true}],
		"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"text","text":"env"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"s"},{"type":"tool_use","id":"t1","name":"Read","input":{"p":1}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"see"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}]}`)
	ccResolveDeferredTools(req)
	out := ccToChat(req, "qwen", claudeCodeFacts{})
	raw, _ := json.Marshal(out)
	got := string(raw)
	for _, want := range []string{`{"content":"sys","role":"system"}`, `{"content":"env","role":"system"}`, `"tool_calls":[{"function":{"arguments":"{\"p\":1}","name":"Read"}`, `"role":"tool"`, `"image_url":{"url":"data:image/png;base64,AA=="}`, `"tool_choice":"required"`} {
		if !strings.Contains(got, want) {
			t.Errorf("chat request missing %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Later") || strings.Contains(got, "DeferredToolPlaceholder") {
		t.Errorf("an unreferenced deferred tool was offered:\n%s", got)
	}
}

func TestCCDeferredToolLoadsOnReference(t *testing.T) {
	req := ccDecode(t, `{"tools":[{"name":"WebFetch","input_schema":{"type":"object"},"defer_loading":true}],
		"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"tool_reference","tool_name":"WebFetch"}]}]}]}`)
	ccResolveDeferredTools(req)
	raw, _ := json.Marshal(req)
	if !strings.Contains(string(raw), `"name":"WebFetch"`) || strings.Contains(string(raw), "defer_loading") || strings.Contains(string(raw), "tool_reference") {
		t.Fatalf("referenced tool not loaded as a plain tool: %s", raw)
	}
}

func TestCCToResponsesCarriesReasoningAndToolMedia(t *testing.T) {
	sig := ccEncodeReasoning(map[string]any{"id": "rs_1", "encrypted_content": "enc"})
	req := ccDecode(t, `{"max_tokens":500,"output_config":{"effort":"max"},"tool_choice":{"type":"tool","name":"Read"},"tools":[{"name":"Read","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+sig+`"},{"type":"tool_use","id":"c1","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBE"}}]}]}]}`)
	out := ccToResponses(req, "gpt", claudeCodeFacts{Efforts: []string{"low", "high", "max", "ultra"}}, "sess")
	raw, _ := json.Marshal(out)
	got := string(raw)
	for _, want := range []string{`"encrypted_content":"enc"`, `"call_id":"c1","name":"Read","type":"function_call"`, `"input_file"`, `"effort":"max"`, `"max_output_tokens":500`, `"prompt_cache_key":"sess"`, `"tool_choice":{"name":"Read","type":"function"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("responses request missing %s:\n%s", want, got)
		}
	}
}

func TestCCChatStreamBuffersParallelToolCalls(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"a\",\"function\":{\"name\":\"Read\",\"arguments\":\"{\\\"p\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"b\",\"function\":{\"name\":\"Glob\",\"arguments\":\"{}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\ndata: [DONE]\n\n"
	rec := httptest.NewRecorder()
	e := newCCEmitter(rec, "claude-sr.x.y", false)
	ccChatStream(strings.NewReader(stream), e)
	msg := e.message()
	raw, _ := json.Marshal(msg)
	got := string(raw)
	for _, want := range []string{`"thinking":"think"`, `"id":"a","input":{"p":1},"name":"Read"`, `"id":"b","input":{},"name":"Glob"`, `"stop_reason":"tool_use"`, `"cache_read_input_tokens":4`, `"input_tokens":6`} {
		if !strings.Contains(got, want) {
			t.Errorf("collected message missing %s:\n%s", want, got)
		}
	}
}

func TestCCResponsesStreamEmitsSignatureAndEvents(t *testing.T) {
	stream := "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"plan\"}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"id\":\"rs\",\"encrypted_content\":\"enc\"}}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n"
	rec := httptest.NewRecorder()
	emitter := newCCEmitter(rec, "claude-sr.codex.gpt", true)
	emitter.reasoningTag = "claude-sr.codex:"
	ccResponsesStream(strings.NewReader(stream), emitter)
	body := rec.Body.String()
	for _, want := range []string{"event: message_start", `"type":"thinking_delta"`, `"signature":"claude-sr.codex:rsn:`, `"text":"hi"`, `"stop_reason":"end_turn"`, "event: message_stop"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream missing %s:\n%s", want, body)
		}
	}
}

// ccFakeUpstream records requests per path and answers from handlers.
type ccFakeUpstream struct {
	mu       sync.Mutex
	bodies   map[string][]string
	headers  map[string]http.Header
	handlers map[string]http.HandlerFunc
	server   *httptest.Server
}

func newCCFakeUpstream(t *testing.T, handlers map[string]http.HandlerFunc) *ccFakeUpstream {
	f := &ccFakeUpstream{bodies: map[string][]string{}, headers: map[string]http.Header{}, handlers: handlers}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		f.mu.Lock()
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], string(raw))
		f.headers[r.URL.Path] = r.Header.Clone()
		f.mu.Unlock()
		if h, ok := f.handlers[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *ccFakeUpstream) last(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if list := f.bodies[path]; len(list) > 0 {
		return list[len(list)-1]
	}
	return ""
}

func (f *ccFakeUpstream) url(t *testing.T, path string) *url.URL {
	u, err := url.Parse(f.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func jsonHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func ccTestServer(t *testing.T, up *ccFakeUpstream) http.Handler {
	return ccTestServerWithClassifier(t, up, false)
}

func ccTestServerWithClassifier(t *testing.T, up *ccFakeUpstream, useSessionModel bool) http.Handler {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claudeCodeBackground.Wait) // runs before the temp dir is removed
	return Server{
		ClaudeCodeClassifyWithSessionModel: useSessionModel,
		ClaudeUpstream:                     up.url(t, "/claude"),
		KimiUpstream:                       up.url(t, "/kimi"),
		DeepSeekUpstream:                   up.url(t, "/deepseek"),
		Accounts: []accounts.Account{
			{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "c"},
			{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "k"},
			{ID: "deepseek", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "d"},
		},
		Sessions:     store,
		MaxBodyBytes: 1 << 20,
	}.Handler()
}

func ccPost(t *testing.T, h http.Handler, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://subrouter.local/claude-code/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("User-Agent", "claude-cli/2.1.332 (external, cli)")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestClaudeCodeModelListMergesRoutes(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5","display_name":"Claude Haiku 4.5"}]}`),
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"k3","display_name":"K3","context_length":262144,"supports_image_in":false}]}`),
		"/deepseek/v1/models": jsonHandler(`{"data":[{"id":"deepseek-v4","object":"model"},{"id":"wan2.7-image","object":"model"}]}`),
	})
	h := ccTestServer(t, up)
	req := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("X-Subrouter-Agent", "claude")
	// The agent Claude Code's own discovery request sends, which differs from its inference agent.
	req.Header.Set("User-Agent", "claude-code/2.1.332")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	ids := map[string]string{}
	for _, m := range list.Data {
		ids[stringField(m, "id")] = stringField(m, "description")
	}
	for _, want := range []string{"claude-haiku-4-5", "claude-sr.kimi.k3", "claude-sr.deepseek.deepseek-v4"} {
		if _, ok := ids[want]; !ok {
			t.Errorf("model list lacks %s: %v", want, ids)
		}
	}
	if _, ok := ids["claude-sr.deepseek.wan2.7-image"]; ok {
		t.Errorf("an image model was offered as a chat model")
	}
	if ids["claude-sr.kimi.k3"] != "subrouter kimi · 262k" {
		t.Errorf("kimi description = %q, want the window from its catalog", ids["claude-sr.kimi.k3"])
	}
}

func TestClaudeCodeChatRouteTranslatesBothWays(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"PONG\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		},
	})
	rec := ccPost(t, ccTestServer(t, up), `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":50,"stream":true,"messages":[{"role":"user","content":"ping"}]}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"PONG"`) || !strings.Contains(rec.Body.String(), "event: message_stop") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	sent := up.last("/deepseek/v1/chat/completions")
	if !strings.Contains(sent, `"model":"deepseek-v4"`) || !strings.Contains(sent, `"role":"user"`) {
		t.Fatalf("upstream got %s", sent)
	}
}

func TestClaudeCodeMessagesRouteTagsAndReturnsItsOwnThinking(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"kimi-sig"},{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`),
	})
	h := ccTestServer(t, up)
	rec := ccPost(t, h, `{"model":"claude-sr.kimi.k3","max_tokens":50,"safeguards":[{"type":"dangerous_tool_use"}],"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Anthropic-Beta": "dangerous-tool-use-2026-09-03,afk-mode-2026-01-31,interleaved-thinking-2025-05-14"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"signature":"claude-sr.kimi:kimi-sig"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	sent := up.last("/kimi/v1/messages")
	if !strings.Contains(sent, `"model":"k3"`) || strings.Contains(sent, "safeguards") {
		t.Fatalf("upstream got %s", sent)
	}
	if beta := up.headers["/kimi/v1/messages"].Get("Anthropic-Beta"); strings.Contains(beta, "dangerous-tool-use") || strings.Contains(beta, "afk-mode") {
		t.Fatalf("safeguard betas reached a non-Anthropic upstream: %q", beta)
	}
	history := `{"model":"claude-sr.kimi.k3","max_tokens":50,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"claude-sr.kimi:kimi-sig"},{"type":"thinking","thinking":"c","signature":"anthropic-sig"},{"type":"text","text":"ok"}]},{"role":"user","content":"more"}]}`
	ccPost(t, h, history, nil)
	sent = up.last("/kimi/v1/messages")
	if !strings.Contains(sent, `"signature":"kimi-sig"`) || strings.Contains(sent, "anthropic-sig") {
		t.Fatalf("kimi should get back only its own thinking, untagged: %s", sent)
	}
}

func TestClaudeCodeClaudeRequestDropsForeignThinking(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{"/claude/v1/messages": jsonHandler(`{"type":"message","content":[]}`)})
	body := `{"model":"claude-sonnet-5-5","max_tokens":50,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"g","signature":"rsn:abc"},{"type":"thinking","thinking":"c","signature":"real"},{"type":"text","text":"ok"}]},{"role":"user","content":"more"}]}`
	if rec := ccPost(t, ccTestServer(t, up), body, nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	sent := up.last("/claude/v1/messages")
	if strings.Contains(sent, "rsn:abc") || !strings.Contains(sent, `"signature":"real"`) {
		t.Fatalf("Claude got %s", sent)
	}
}

func TestClaudeCodeClassifierFollowsSessionModel(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"<block>yes</block><reason>x</reason>"}],"stop_reason":"end_turn"}`),
	})
	h := ccTestServerWithClassifier(t, up, true)
	session := map[string]string{"X-Claude-Code-Session-Id": "s1"}
	ccPost(t, h, `{"model":"claude-sr.kimi.k3","max_tokens":50,"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, session)
	classifier := `{"model":"claude-sonnet-5","max_tokens":64,"stop_sequences":["</block>"],"thinking":{"type":"disabled"},"system":[{"type":"text","text":"x-anthropic-billing-header: v"},{"type":"text","text":"` + classifierPreamble + `. Rules."}],"messages":[{"role":"user","content":"judge"}]}`
	rec := ccPost(t, h, classifier, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var msg map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &msg)
	content, _ := msg["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "<block>yes" || msg["stop_sequence"] != "</block>" {
		t.Fatalf("classifier reply not cut at its stop sequence: %s", rec.Body.String())
	}
	sent := up.last("/kimi/v1/messages")
	if !strings.Contains(sent, `"model":"k3"`) || !strings.Contains(sent, `"max_tokens":4096`) {
		t.Fatalf("classifier did not run on the session's model with room to reason: %s", sent)
	}
}

func TestClaudeCodeUpstreamErrorsSpeakClaudeCode(t *testing.T) {
	calls := 0
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.Header().Set("Retry-After", "7")
			http.Error(w, `{"error":{"message":"slow down"}}`, http.StatusTooManyRequests)
		},
		"/kimi/v1/messages": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`, http.StatusBadRequest)
		},
	})
	h := ccTestServer(t, up)
	rec := ccPost(t, h, `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "7" || !strings.Contains(rec.Body.String(), "rate_limit_error") {
		t.Fatalf("rate limit: status %d header %q body %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	rec = ccPost(t, h, `{"model":"claude-sr.kimi.k3","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "prompt is too long:") {
		t.Fatalf("overflow: status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestClaudeCodeRejectsUnsupportedImagesWithoutDroppingThem(t *testing.T) {
	calls := 0
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			calls++
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"type":"image"`) {
				http.Error(w, `{"message":"The current model only supports text modality"}`, http.StatusBadRequest)
				return
			}
			jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)(w, r)
		},
	})
	body := `{"model":"claude-sr.kimi.k3","max_tokens":50,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}},{"type":"text","text":"what?"}]}]}`
	rec := ccPost(t, ccTestServer(t, up), body, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "supports text") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if calls != 1 || !strings.Contains(up.last("/kimi/v1/messages"), `"type":"image"`) {
		t.Fatalf("image request was changed or retried after %d calls", calls)
	}
}

func TestClaudeCodeModelListKeepsARouteThatFailsToRefresh(t *testing.T) {
	ttl := claudeCodeListTTL
	claudeCodeListTTL = 0
	t.Cleanup(func() { claudeCodeListTTL = ttl })
	var kimiCalls atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models": func(w http.ResponseWriter, r *http.Request) {
			if kimiCalls.Add(1) > 1 {
				http.Error(w, "upstream connect error", http.StatusServiceUnavailable)
				return
			}
			jsonHandler(`{"data":[{"id":"k3"}]}`)(w, r)
		},
	})
	h := ccTestServer(t, up)
	list := func() string {
		req := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("X-Subrouter-Agent", "claude")
		req.Header.Set("User-Agent", "claude-code/2.1.332")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if !strings.Contains(list(), "claude-sr.kimi.k3") {
		t.Fatal("cold list lacks kimi")
	}
	list() // stale: served from cache while a refresh, in which kimi fails, runs behind it
	for deadline := time.Now().Add(5 * time.Second); kimiCalls.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := list(); !strings.Contains(got, "claude-sr.kimi.k3") {
		t.Fatalf("a failed refresh dropped kimi's models: %s", got)
	}
}

func TestClaudeCodeModeLivesOnlyUnderItsMount(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/claude/v1/messages": jsonHandler(`{"type":"message","content":[]}`),
	})
	h := ccTestServer(t, up)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://subrouter.local"+path, nil)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("X-Subrouter-Agent", "claude")
		req.Header.Set("User-Agent", "claude-code/2.1.332")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if body := get("/v1/models").Body.String(); strings.Contains(body, "claude-sr.") {
		t.Fatalf("the root list changed for Claude Code: %s", body)
	}
	if body := get("/claude-code/v1/models").Body.String(); !strings.Contains(body, "claude-sr.kimi.k3") {
		t.Fatalf("the mounted list lacks other routes: %s", body)
	}
	probe := httptest.NewRecorder()
	h.ServeHTTP(probe, httptest.NewRequest(http.MethodHead, "http://subrouter.local/claude-code", nil))
	if probe.Code != http.StatusNoContent {
		t.Fatalf("mount probe = %d, want the root probe's 204", probe.Code)
	}
	root := httptest.NewRequest(http.MethodPost, "http://subrouter.local/v1/messages", strings.NewReader(`{"model":"claude-sr.kimi.k3","max_tokens":5,"messages":[]}`))
	root.Header.Set("Anthropic-Version", "2023-06-01")
	root.Header.Set("X-Subrouter-Agent", "claude")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, root)
	if up.last("/kimi/v1/messages") != "" {
		t.Fatal("an alias sent to the root reached another provider")
	}
	if rec := ccPost(t, h, `{"model":"claude-haiku-4-5","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, nil); rec.Code != http.StatusOK || up.last("/claude/v1/messages") == "" {
		t.Fatalf("a mounted Claude request did not reach the Claude upstream: %d %s", rec.Code, rec.Body.String())
	}
	if ValidDeclaredProviderName("claude-code") {
		t.Fatal("a declared provider could claim the mount path")
	}
}

func TestClaudeCodeWindowUsesCalibratedTokens(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models":   jsonHandler(`{"data":[{"id":"k3","context_length":200}]}`),
		"/kimi/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":60,"cache_read_input_tokens":40}}`),
	})
	h := ccTestServer(t, up)
	small := `{"model":"claude-sr.kimi.k3","max_tokens":5,"messages":[{"role":"user","content":"` + strings.Repeat("a", 200) + `"}]}`
	if rec := ccPost(t, h, small, nil); rec.Code != http.StatusOK {
		t.Fatalf("first request: %d %s", rec.Code, rec.Body.String())
	}
	// The reply counted about twice the estimate, so three times the text now counts past the 200-token window.
	bigger := `{"model":"claude-sr.kimi.k3","max_tokens":5,"messages":[{"role":"user","content":"` + strings.Repeat("a", 600) + `"}]}`
	rec := ccPost(t, h, bigger, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "prompt is too long:") || !strings.Contains(rec.Body.String(), `\u003e 200 maximum`) {
		t.Fatalf("calibrated window check: %d %s", rec.Code, rec.Body.String())
	}
}

func TestClaudeCodeRejectsOversizedBodies(t *testing.T) {
	up := newCCFakeUpstream(t, nil)
	body := `{"model":"claude-sr.kimi.k3","messages":[{"role":"user","content":"` + strings.Repeat("a", claudeCodeMaxBody) + `"}]}`
	rec := ccPost(t, ccTestServer(t, up), body, nil)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "request_too_large") {
		t.Fatalf("status %d body %.200s", rec.Code, rec.Body.String())
	}
}

func TestClaudeCodeModelListKeepsTheClaudePageWhenClaudeFails(t *testing.T) {
	ttl := claudeCodeListTTL
	claudeCodeListTTL = 0
	t.Cleanup(func() { claudeCodeListTTL = ttl })
	var claudeCalls atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": func(w http.ResponseWriter, r *http.Request) {
			if claudeCalls.Add(1) > 1 {
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
				return
			}
			jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}],"has_more":false}`)(w, r)
		},
		"/kimi/v1/models": jsonHandler(`{"data":[{"id":"k3"}]}`),
	})
	h := ccTestServer(t, up)
	list := func() string {
		req := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("X-Subrouter-Agent", "claude")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	list()
	list() // stale: answered from cache while a refresh that Claude refuses runs behind it
	for deadline := time.Now().Add(5 * time.Second); claudeCalls.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := list(); !strings.Contains(got, "claude-haiku-4-5") || !strings.Contains(got, "claude-sr.kimi.k3") {
		t.Fatalf("a failed Claude refresh emptied discovery: %s", got)
	}
}

func TestClaudeCodeCurationOffersTheNewestOfEachFamily(t *testing.T) {
	rows := func(ids ...string) []json.RawMessage {
		var out []json.RawMessage
		for _, id := range ids {
			raw, _ := json.Marshal(map[string]string{"id": id})
			out = append(out, raw)
		}
		return out
	}
	ids := func(list []json.RawMessage) []string {
		var out []string
		for _, row := range list {
			out = append(out, modelRowID(row))
		}
		return out
	}
	claude := ccCurate(rows("claude-fable-5-2", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-1", "claude-opus-5",
		"claude-sonnet-5", "claude-opus-4-8", "claude-opus-4-5-20251101", "claude-haiku-4-5-20251001"), func(id string) string { return id })
	if got := strings.Join(ids(claude), " "); got != "claude-fable-5-2 claude-haiku-5-5 claude-sonnet-5-5 claude-opus-5-5" {
		t.Errorf("claude rows = %s", got)
	}
	shown, routesOf := ccCurateRoutes(rows(
		"claude-sr.codex.gpt-6.1-terra", "claude-sr.codex.gpt-6.1-sol", "claude-sr.codex.gpt-6-astra", "claude-sr.codex.gpt-6-sol", "claude-sr.codex.gpt-5.6-luna", "claude-sr.codex.gpt-6-luna",
		"claude-sr.kimi.kimi-for-coding", "claude-sr.kimi.kimi-for-coding-highspeed", "claude-sr.kimi.k3", "claude-sr.kimi.k3-256k", "claude-sr.kimi.k3.1-pro", "claude-sr.kimi.k3.1-pro-highspeed",
		"claude-sr.qwen-oauth.qwen4-max", "claude-sr.qwen-oauth.qwen3.8-max", "claude-sr.qwen-oauth.qwen3.8-flash",
		"claude-sr.qwen-token.qwen3.7-plus", "claude-sr.qwen-token.glm-5.2", "claude-sr.qwen-token.glm-5.3", "claude-sr.qwen-token.deepseek-v4-pro", "claude-sr.qwen-token.deepseek-v4-pro-0813",
		"claude-sr.qwen-token.deepseek-v4-flash-0731", "claude-sr.qwen-token.deepseek-v4.1-flash", "claude-sr.qwen-token.qwen4-max", "claude-sr.qwen-token.qwen3.8-flash",
	))
	want := "claude-sr.codex.gpt-6.1-terra claude-sr.codex.gpt-6.1-sol claude-sr.codex.gpt-6-astra claude-sr.codex.gpt-6-luna " +
		"claude-sr.kimi.kimi-for-coding claude-sr.kimi.k3 claude-sr.kimi.k3.1-pro claude-sr.qwen-oauth.qwen4-max claude-sr.qwen-oauth.qwen3.8-flash " +
		"claude-sr.qwen-token.qwen3.7-plus claude-sr.qwen-token.glm-5.3 claude-sr.qwen-token.deepseek-v4-pro claude-sr.qwen-token.deepseek-v4.1-flash"
	if got := strings.Join(ids(shown), " "); got != want {
		t.Errorf("offered rows:\n got %s\nwant %s", got, want)
	}
	if got := strings.Join(routesOf["qwen4-max"], " "); got != "claude-sr.qwen-oauth.qwen4-max claude-sr.qwen-token.qwen4-max" {
		t.Errorf("qwen4-max routes = %s", got)
	}
}

func TestClaudeCodeKeepsTheSelectedProviderForTheSameModel(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"shared-1"}]}`),
		"/deepseek/v1/models": jsonHandler(`{"data":[{"id":"shared-1","object":"model"}]}`),
		"/kimi/v1/messages": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":{"code":"invalid_api_key","message":"invalid authentication"}}`, http.StatusUnauthorized)
		},
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from deepseek\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		},
	})
	h := ccTestServer(t, up)
	req := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("X-Subrouter-Agent", "claude")
	list := httptest.NewRecorder()
	h.ServeHTTP(list, req)
	if strings.Count(list.Body.String(), `.shared-1"`) != 1 {
		t.Fatalf("a model on two routes should be offered once: %s", list.Body.String())
	}
	rec := ccPost(t, h, `{"model":"claude-sr.kimi.shared-1","max_tokens":20,"stream":false,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if up.last("/deepseek/v1/chat/completions") != "" {
		t.Fatal("Kimi alias reached DeepSeek")
	}
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "permission_error") {
		t.Fatalf("Kimi refusal: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func ccTestServerWith(t *testing.T, up *ccFakeUpstream, accts []accounts.Account) http.Handler {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claudeCodeBackground.Wait)
	return Server{
		ClaudeUpstream: up.url(t, "/claude"), KimiUpstream: up.url(t, "/kimi"), DeepSeekUpstream: up.url(t, "/deepseek"), CodexUpstream: up.url(t, "/codex"),
		Accounts: accts, Sessions: store, MaxBodyBytes: 1 << 20,
	}.Handler()
}

func TestClaudeCodeFailoverSkipsRoutesThatAreGone(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"shared-1"}]}`),
		"/deepseek/v1/models": jsonHandler(`{"data":[{"id":"shared-1","object":"model"}]}`),
		"/kimi/v1/messages": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"error":{"message":"quota exhausted"}}`, http.StatusTooManyRequests)
		},
	})
	accts := []accounts.Account{
		{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "c"},
		{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "k"},
		{ID: "deepseek", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "d"},
	}
	h := ccTestServerWith(t, up, accts)
	req := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("X-Subrouter-Agent", "claude")
	h.ServeHTTP(httptest.NewRecorder(), req)
	accts[2].Provider = "gone"
	rec := ccPost(t, h, `{"model":"claude-sr.kimi.shared-1","max_tokens":20,"stream":false,"messages":[{"role":"user","content":"hi"}]}`, nil)
	// The pipeline may pause the account after its 429 and answer 503, which reaches Claude Code as 529. Either way
	// Claude Code must be told to back off, not that the model is unknown.
	if (rec.Code != http.StatusTooManyRequests && rec.Code != 529) || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("the remaining route's refusal was lost: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

func TestClaudeCodeNeverForwardsTheClientAPIKey(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/responses": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		},
	})
	h := ccTestServerWith(t, up, []accounts.Account{{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-codex"}})
	rec := ccPost(t, h, `{"model":"claude-sr.codex.gpt-x","max_tokens":20,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": "sk-ant-api03-SECRET"})
	if !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	for path, hdr := range up.headers {
		if strings.Contains(hdr.Get("X-Api-Key")+hdr.Get("Authorization"), "SECRET") {
			t.Errorf("the client's API key reached upstream %s", path)
		}
	}
}

func TestClaudeCodeOverflowInsideAStreamTriggersCompaction(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/responses": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{}}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"Your input exceeds the context window of this model.\"}}}\n\n")
		},
	})
	h := ccTestServerWith(t, up, []accounts.Account{{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok-codex"}})
	rec := ccPost(t, h, `{"model":"claude-sr.codex.gpt-x","max_tokens":20,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "prompt is too long:") {
		t.Fatalf("want the compaction error as an HTTP 400: %d %s", rec.Code, rec.Body.String())
	}
}

func TestClaudeCodeCutMessagesStreamEndsWithAnError(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/messages": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"rm -rf\"}}\n\n")
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
		},
	})
	srv := httptest.NewServer(ccTestServerWith(t, up, []accounts.Account{{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "k"}}))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/claude-code/v1/messages", strings.NewReader(`{"model":"claude-sr.kimi.k3","max_tokens":20,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "event: error") || strings.Contains(string(body), "message_stop") {
		t.Fatalf("a cut stream must end with an error event, not look finished:\n%s", body)
	}
}

func TestClaudeCodeSmallFixes(t *testing.T) {
	calls := 0
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			calls++
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "enable_thinking") {
				http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: enable_thinking"}}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		},
	})
	h := ccTestServer(t, up)
	rec := ccPost(t, h, `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || calls != 2 {
		t.Fatalf("enable_thinking retry: %d after %d calls %s", rec.Code, calls, rec.Body.String())
	}
	req := ccDecode(t, `{"output_config":{"effort":"max","format":{"type":"json_schema"}},"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"rsn:abc"}]}]}`)
	cfg := req["output_config"].(map[string]any)
	cfg["effort"] = ccEffortFor(ccEffort(req), []string{"low", "high"})
	if cfg["format"] == nil || cfg["effort"] != "max" {
		t.Errorf("output_config lost fields: %v", cfg)
	}
	ccKeepThinking(req, func(map[string]any) bool { return false })
	if raw, _ := json.Marshal(req["messages"]); !strings.Contains(string(raw), "reasoning omitted") {
		t.Errorf("a thinking-only turn became empty: %s", raw)
	}
}

func TestClaudeCodeMountWorksUnderATenantPath(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("cc")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantClaudeAPIKeyAccount(t, registry, created.ID, "claude-key", "sk-ant-tenant-own")
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/v1/models":   jsonHandler(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`),
		"/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`),
	})
	t.Cleanup(claudeCodeBackground.Wait)
	base := Server{ClaudeUpstream: up.url(t, ""), Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20}
	handler := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://subrouter.local/t/"+key+path, strings.NewReader(body))
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(http.MethodGet, "/claude-code/v1/models", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "claude-haiku-4-5") {
		t.Fatalf("tenant discovery: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(http.MethodPost, "/claude-code/v1/messages", `{"model":"claude-haiku-4-5","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("tenant Claude request: %d %s", rec.Code, rec.Body.String())
	}
	rec := send(http.MethodPost, "/claude-code/v1/messages", `{"model":"claude-sr.kimi.k3","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`)
	var unavailable struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &unavailable); err != nil || rec.Code != http.StatusBadRequest || unavailable.Type != "error" || unavailable.Error.Type != "invalid_request_error" {
		t.Fatalf("a route the tenant lacks: %d %s", rec.Code, rec.Body.String())
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	for path, hdr := range up.headers {
		if strings.Contains(hdr.Get("Authorization")+hdr.Get("X-Api-Key"), key) {
			t.Errorf("the tenant key reached the upstream on %s", path)
		}
		if hdr.Get("X-Api-Key") != "sk-ant-tenant-own" && hdr.Get("Authorization") != "Bearer sk-ant-tenant-own" {
			t.Errorf("%s did not use the tenant's own Claude key", path)
		}
	}
}

func TestClaudeCodeDiscoverySeparatesKeysForOneTenant(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, firstKey, err := registry.Create("cc")
	if err != nil {
		t.Fatal(err)
	}
	_, secondKey, err := registry.CreateKey(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeTenantClaudeAPIKeyAccount(t, registry, created.ID, "claude-key", "sk-ant-fixture")
	var catalogs atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/v1/models": func(w http.ResponseWriter, r *http.Request) {
			id := fmt.Sprintf("claude-fixture-%d", catalogs.Add(1))
			jsonHandler(fmt.Sprintf(`{"data":[{"id":%q}]}`, id))(w, r)
		},
	})
	t.Cleanup(claudeCodeBackground.Wait)
	base := Server{ClaudeUpstream: up.url(t, ""), Sessions: newSessionStore(t)}
	h := (&MultiTenant{Base: base, Registry: registry}).Handler(base.Handler())
	callers := []string{firstKey, secondKey}
	for _, caller := range []int{0, 1, 0} {
		req := httptest.NewRequest(http.MethodGet, "/claude-code/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+callers[caller])
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := fmt.Sprintf("claude-fixture-%d", caller+1)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("tenant catalog status=%d, want %s", rec.Code, want)
		}
	}
	if got := catalogs.Load(); got != 2 {
		t.Fatalf("upstream catalog reads=%d, want 2", got)
	}
}

func TestClaudeCodeQwenBackendsKeepTheirCredentialsAndProtocols(t *testing.T) {
	checkKey := func(w http.ResponseWriter, r *http.Request, want string) {
		t.Helper()
		if r.Header.Get("Authorization") != "Bearer "+want {
			t.Error("Qwen request used the wrong backend credential")
			w.WriteHeader(http.StatusUnauthorized)
		}
	}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/qwen-ai/v1/models": func(w http.ResponseWriter, r *http.Request) {
			checkKey(w, r, "fake-qwen-oauth")
			jsonHandler(`{"data":[{"id":"qwen3.8-max"}]}`)(w, r)
		},
		"/qwen-ai/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			checkKey(w, r, "fake-qwen-oauth")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"qwen-ai\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		},
		"/token-plan/v1/models": func(w http.ResponseWriter, r *http.Request) {
			checkKey(w, r, "fake-model-studio")
			jsonHandler(`{"data":[{"id":"qwen4-plus"}]}`)(w, r)
		},
		"/model-studio/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			checkKey(w, r, "fake-model-studio")
			jsonHandler(`{"type":"message","content":[{"type":"text","text":"model-studio"}],"stop_reason":"end_turn"}`)(w, r)
		},
	})
	h := Server{
		QwenOAuthUpstream:     up.url(t, "/qwen-ai/v1"),
		QwenTokenUpstream:     up.url(t, "/token-plan/v1"),
		QwenAnthropicUpstream: up.url(t, "/model-studio"),
		Accounts: []accounts.Account{
			{ID: "qwen-ai", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, Token: "fake-qwen-oauth"},
			{ID: "model-studio", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "fake-model-studio"},
		},
		Sessions: newSessionStore(t),
	}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	// The initial response can omit a route while its catalog refresh is running.
	ccCatalogRequest(h)
	claudeCodeBackground.Wait()
	models := ccCatalogRequest(h)
	for _, tc := range []struct{ alias, text string }{
		{"claude-sr.qwen-oauth.qwen3.8-max", "qwen-ai"},
		{"claude-sr.qwen-token.qwen4-plus", "model-studio"},
	} {
		if models.Code != http.StatusOK || !strings.Contains(models.Body.String(), tc.alias) {
			t.Fatalf("discovery status=%d missing %s", models.Code, tc.alias)
		}
		body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, tc.alias)
		rec := ccPost(t, h, body, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"`+tc.text+`"`) {
			t.Fatalf("%s status=%d body=%s", tc.alias, rec.Code, rec.Body.String())
		}
	}
}
