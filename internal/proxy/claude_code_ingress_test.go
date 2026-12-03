package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

type ccObservedBody struct{ reads atomic.Int32 }

func (b *ccObservedBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.EOF }
func (*ccObservedBody) Close() error               { return nil }

func TestClaudeCodePreflightRejectsBeforeReadingBody(t *testing.T) {
	for _, tc := range []struct {
		name, lease             string
		require, drain, quiesce bool
		status                  int
	}{
		{name: "missing lease", require: true, status: 401},
		{name: "invalid lease", lease: "bad-token", status: 401},
		{name: "draining", drain: true, status: 503},
		{name: "quiesced", quiesce: true, status: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			life := NewLifecycle()
			if tc.drain {
				life.Drain()
			}
			if tc.quiesce {
				life.Quiesce()
			}
			h := Server{Lifecycle: life, RequireSessionLease: tc.require}.Handler()
			body := &ccObservedBody{}
			r := httptest.NewRequest("POST", "http://subrouter.local/claude-code/v1/messages/count_tokens", nil)
			r.Body = body
			r.Header.Set("Content-Type", "application/json")
			if tc.lease != "" {
				r.Header.Set("X-Subrouter-Lease", tc.lease)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || body.reads.Load() != 0 || life.ActiveProxyRequests() != 0 {
				t.Fatalf("status=%d reads=%d active=%d", w.Code, body.reads.Load(), life.ActiveProxyRequests())
			}
		})
	}
}

type ccGatedBody struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *ccGatedBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started); <-b.release })
	return b.reader.Read(p)
}
func (*ccGatedBody) Close() error { return nil }

func TestClaudeCodeLifetimeOwnsSlowUpload(t *testing.T) {
	life := NewLifecycle()
	h := Server{Lifecycle: life, Sessions: newSessionStore(t)}.Handler()
	body := &ccGatedBody{reader: strings.NewReader(`{}`), started: make(chan struct{}), release: make(chan struct{})}
	r := httptest.NewRequest("POST", "http://subrouter.local/claude-code/v1/messages", nil)
	r.Body = body
	r.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() { h.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
	select {
	case <-body.started:
	case <-time.After(time.Second):
		t.Fatal("upload did not start")
	}
	if got := life.ActiveProxyRequests(); got != 1 {
		t.Fatalf("upload active=%d", got)
	}
	life.Quiesce()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := life.WaitIdle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait idle during upload=%v", err)
	}
	close(body.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("upload did not finish")
	}
	if got := life.ActiveProxyRequests(); got != 0 {
		t.Fatalf("finished upload active=%d", got)
	}
}

type ccBlockedWriter struct {
	header  http.Header
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *ccBlockedWriter) Header() http.Header { return w.header }
func (*ccBlockedWriter) WriteHeader(int)       {}
func (w *ccBlockedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.blocked); <-w.release })
	return len(p), nil
}

func TestClaudeCodeLifetimeOwnsFinalClientWrite(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models":   jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/kimi/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`),
	})
	life := NewLifecycle()
	h := Server{Lifecycle: life, KimiUpstream: up.url(t, "/kimi"), Accounts: []accounts.Account{{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fake-k"}}, Sessions: newSessionStore(t)}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	r := httptest.NewRequest("POST", "http://subrouter.local/claude-code/v1/messages", strings.NewReader(`{"model":"claude-sr.kimi.k3","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Content-Type", "application/json")
	w := &ccBlockedWriter{header: http.Header{}, blocked: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, r); close(done) }()
	select {
	case <-w.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("client write did not block")
	}
	if got := life.ActiveProxyRequests(); got != 1 {
		t.Fatalf("final write active=%d, want logical owner only", got)
	}
	life.Quiesce()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := life.WaitIdle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait idle during client write=%v", err)
	}
	close(w.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("client write did not finish")
	}
	if got := life.ActiveProxyRequests(); got != 0 {
		t.Fatalf("finished write active=%d", got)
	}
}

func TestClaudeCodeLeaseValidatesCanonicalModelBeforeLocalState(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{"/kimi/v1/models": jsonHandler(`{"data":[{"id":"k3"}]}`)})
	store := newSessionLeaseStore()
	lease, err := store.put(sessionLease{ScopeKey: "scope", AccountID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Model: "k3", Agent: "kimi", SessionKey: "bound"})
	if err != nil {
		t.Fatal(err)
	}
	h := Server{RequireSessionLease: true, sessionLeases: store, KimiUpstream: up.url(t, "/kimi"), Accounts: []accounts.Account{{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fake-k"}}, Sessions: newSessionStore(t)}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	for _, tc := range []struct {
		model  string
		status int
	}{{"claude-sr.kimi.k3", 200}, {"claude-sr.kimi.other", 403}, {"claude-sonnet-5-5", 403}} {
		r := httptest.NewRequest("POST", "http://subrouter.local/claude-code/v1/messages/count_tokens", strings.NewReader(`{"model":"`+tc.model+`","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subrouter-Lease", lease.Token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("model=%s status=%d body=%s", tc.model, w.Code, w.Body.String())
		}
	}
}

func TestClaudeCodeInnerKeepsNoRetry(t *testing.T) {
	r := httptest.NewRequest("POST", "http://subrouter.local/", nil)
	r.Header.Set("X-Subrouter-No-Retry", "1")
	if got := claudeCodeInnerHeader(r, claudeCodeRoute{}).Get("X-Subrouter-No-Retry"); got != "1" {
		t.Fatalf("no retry=%q", got)
	}
}

func TestClaudeCodeMessagesRequireTerminal(t *testing.T) {
	for _, raw := range []string{"", `data: {"type":"message_stop"}` + "\n\n", `data: {"type":"message_start","message":{"usage":{"input_tokens":3}}}` + "\n\n"} {
		w := httptest.NewRecorder()
		input := ccPipeMessages(w, &ccInnerResponse{status: 200, header: http.Header{"Content-Type": []string{"text/event-stream"}}, body: io.NopCloser(strings.NewReader(raw))}, "tag:")
		if input != 0 || !strings.Contains(w.Body.String(), "event: error") || strings.Contains(w.Body.String(), "event: message_stop") {
			t.Fatalf("input=%d body=%s", input, w.Body.String())
		}
	}
}

func TestClaudeCodeRequestedThinkingIsNotSilentlyDropped(t *testing.T) {
	calls := atomic.Int32{}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"enable_thinking":true`) {
				t.Errorf("explicit thinking changed: %s", raw)
			}
			http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: enable_thinking"}}`, 400)
		},
	})
	rec := ccPost(t, ccTestServer(t, up), `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":20,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 400 || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, calls.Load(), rec.Body.String())
	}
	if got := ccEffortFor("max", []string{"low", "high"}); got != "max" {
		t.Fatalf("explicit effort silently lowered to %s", got)
	}
}

func TestClaudeCodeInnerCancellationUnblocksHeaderWait(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
			close(canceled)
		},
	})
	s := Server{KimiUpstream: up.url(t, "/kimi"), Accounts: []accounts.Account{{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fake-k"}}, Sessions: newSessionStore(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("POST", "http://subrouter.local/", nil).WithContext(ctx)
	done := make(chan *ccInnerResponse, 1)
	go func() {
		done <- s.claudeCodeInner(r, "POST", "/kimi/v1/messages", http.Header{"Content-Type": []string{"application/json"}}, []byte(`{"model":"k3","messages":[]}`))
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("upstream did not start")
	}
	cancel()
	select {
	case resp := <-done:
		resp.close()
	case <-time.After(time.Second):
		t.Fatal("cancel did not unblock header wait")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("inner upstream was not canceled")
	}
}

func TestClaudeCodeInferenceKeepsBackendCredentialMode(t *testing.T) {
	var mu sync.Mutex
	var inference []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			jsonHandler(`{"data":[{"id":"gpt-test"}]}`)(w, r)
			return
		}
		mu.Lock()
		inference = append(inference, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
	}))
	defer upstream.Close()
	h := Server{APIUpstream: mustParseURL(t, upstream.URL+"/api"), CodexUpstream: mustParseURL(t, upstream.URL+"/codex"), Accounts: []accounts.Account{
		{ID: "api", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fake-api"},
		{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-oauth", AccountID: "chatgpt-fake"},
	}, Sessions: newSessionStore(t)}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	for _, route := range []string{"openai", "codex"} {
		rec := ccPost(t, h, `{"model":"claude-sr.`+route+`.gpt-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Claude-Code-Session-Id": "same-session"})
		if rec.Code != 200 {
			t.Fatalf("route=%s status=%d body=%s", route, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(inference) != 2 || !strings.HasPrefix(inference[0], "/api/") || !strings.HasSuffix(inference[0], "Bearer fake-api") || !strings.HasPrefix(inference[1], "/codex/") || !strings.HasSuffix(inference[1], "Bearer fake-oauth") {
		t.Fatalf("inference backend selection=%v", inference)
	}
}

func TestClaudeCodeBoundOAuthLeaseCanDiscoverOwnModels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") || r.URL.Query().Get("client_version") == "" {
			t.Errorf("catalog request=%s", r.URL.String())
		}
		jsonHandler(`{"data":[{"id":"gpt-test"},{"id":"gpt-other"}]}`)(w, r)
	}))
	defer upstream.Close()
	leases := newSessionLeaseStore()
	lease, err := leases.put(sessionLease{ScopeKey: "scope", AccountID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Model: "gpt-test", Agent: "pi", SessionKey: "bound"})
	if err != nil {
		t.Fatal(err)
	}
	h := Server{RequireSessionLease: true, sessionLeases: leases, CodexUpstream: mustParseURL(t, upstream.URL+"/codex"), Accounts: []accounts.Account{{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-oauth", AccountID: "fake-account"}}, Sessions: newSessionStore(t)}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	r := httptest.NewRequest("GET", "http://subrouter.local/claude-code/v1/models", nil)
	r.Header.Set("X-Subrouter-Lease", lease.Token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "claude-sr.codex.gpt-test") || strings.Contains(w.Body.String(), "gpt-other") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestClaudeCodeMessagesDoNotCompleteInvalidTools(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		close      bool
	}{
		{name: "truncated object", args: `{"path":`, close: true},
		{name: "scalar input", args: `null`, close: true},
		{name: "missing block end", args: `{}`, close: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := `data: {"type":"message_start","message":{"usage":{"input_tokens":1}}}` + "\n\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call","name":"Read","input":{}}}` + "\n\n"
			delta, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": tc.args}})
			stream += "data: " + string(delta) + "\n\n"
			if tc.close {
				stream += `data: {"type":"content_block_stop","index":0}` + "\n\n"
			}
			stream += `data: {"type":"message_stop"}` + "\n\n"
			w := httptest.NewRecorder()
			ccPipeMessages(w, &ccInnerResponse{status: 200, header: http.Header{"Content-Type": []string{"text/event-stream"}}, body: io.NopCloser(strings.NewReader(stream))}, "tag:")
			if !strings.Contains(w.Body.String(), "event: error") || strings.Contains(w.Body.String(), "event: content_block_stop") || strings.Contains(w.Body.String(), "event: message_stop") {
				t.Fatalf("invalid tool completed: %s", w.Body.String())
			}
		})
	}
}

func TestClaudeCodeClassifierDefaultsToCallerClaudeModel(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{"/claude/v1/messages": jsonHandler(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)})
	h := ccTestServer(t, up)
	headers := map[string]string{"X-Claude-Code-Session-Id": "plain-session"}
	first := ccPost(t, h, `{"model":"claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, headers)
	if first.Code != 200 {
		t.Fatalf("main status=%d body=%s", first.Code, first.Body.String())
	}
	classifier := ccPost(t, h, `{"model":"claude-haiku-5-5","max_tokens":16,"system":[{"type":"text","text":"You are a security monitor for autonomous AI coding agents"}],"messages":[{"role":"user","content":"synthetic decision"}]}`, headers)
	if classifier.Code != 200 || !strings.Contains(up.last("/claude/v1/messages"), `"model":"claude-haiku-5-5"`) {
		t.Fatalf("classifier did not use the requested Claude model: status=%d request=%s", classifier.Code, up.last("/claude/v1/messages"))
	}
}

func TestClaudeCodeClassifierRejectsIncompleteMessages(t *testing.T) {
	for _, raw := range []string{`{}`, `invalid-json`, `{"type":"message","content":[],"stop_reason":null}`} {
		up := newCCFakeUpstream(t, map[string]http.HandlerFunc{"/kimi/v1/messages": jsonHandler(raw)})
		h := ccTestServerWithClassifier(t, up, true)
		rec := ccPost(t, h, `{"model":"claude-sr.kimi.k3","max_tokens":16,"system":[{"type":"text","text":"You are a security monitor for autonomous AI coding agents"}],"messages":[{"role":"user","content":"synthetic decision"}]}`, nil)
		if rec.Code != 502 {
			t.Fatalf("incomplete classifier status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func TestClaudeCodeTranslatedUsageCalibratesInputEstimate(t *testing.T) {
	for _, tc := range []struct {
		route    string
		provider accounts.Provider
		wire     string
	}{
		{route: "deepseek", provider: accounts.ProviderDeepSeek, wire: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\ndata: [DONE]\n\n"},
		{route: "openai", provider: accounts.ProviderCodex, wire: "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					jsonHandler(`{"data":[{"id":"model-1"}]}`)(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.wire)
			}))
			defer upstream.Close()
			state := newClaudeCodeState()
			h := Server{claudeCode: state, DeepSeekUpstream: mustParseURL(t, upstream.URL+"/deepseek"), APIUpstream: mustParseURL(t, upstream.URL+"/api"), Accounts: []accounts.Account{{ID: "key", Provider: tc.provider, AuthMode: accounts.AuthModeAPIKey, Token: "fake-key"}}, Sessions: newSessionStore(t)}.Handler()
			t.Cleanup(claudeCodeBackground.Wait)
			alias := claudeCodeAlias(tc.route, "model-1")
			rec := ccPost(t, h, `{"model":"`+alias+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if rec.Code != 200 {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			state.mu.Lock()
			scopes := make([]*claudeCodeState, 0, len(state.scopes))
			for _, scope := range state.scopes {
				scopes = append(scopes, scope)
			}
			state.mu.Unlock()
			calibrated := false
			for _, scope := range scopes {
				if scope.factsFor(alias).Ratio > 0 {
					calibrated = true
				}
			}
			if !calibrated {
				t.Fatal("successful translated usage did not calibrate input estimate")
			}
		})
	}
}

func TestClaudeCodeCachedOptionalRepairDoesNotDropExplicitThinking(t *testing.T) {
	calls := atomic.Int32{}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/deepseek/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "enable_thinking") {
				http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: enable_thinking"}}`, 400)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		},
	})
	h := ccTestServer(t, up)
	first := ccPost(t, h, `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if first.Code != 200 || calls.Load() != 2 {
		t.Fatalf("optional repair status=%d calls=%d body=%s", first.Code, calls.Load(), first.Body.String())
	}
	explicit := ccPost(t, h, `{"model":"claude-sr.deepseek.deepseek-v4","max_tokens":16,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if explicit.Code != 400 || calls.Load() != 2 {
		t.Fatalf("explicit thinking was omitted: status=%d calls=%d body=%s", explicit.Code, calls.Load(), explicit.Body.String())
	}
}

func TestCCToChatPreservesExplicitEffort(t *testing.T) {
	req := ccDecode(t, `{"max_tokens":16,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`)
	payload := ccToChat(req, "model", claudeCodeFacts{Efforts: []string{"high"}})
	if payload["reasoning_effort"] != "high" {
		t.Fatalf("explicit effort disappeared: %v", payload)
	}
	req["thinking"] = map[string]any{"type": "disabled"}
	response := ccToResponses(req, "model", claudeCodeFacts{Efforts: []string{"none", "high"}}, "")
	if response["reasoning"].(map[string]any)["effort"] != "none" {
		t.Fatalf("disabled thinking became enabled: %v", response)
	}
}
