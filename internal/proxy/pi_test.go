package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

var publicAccountPattern = regexp.MustCompile("^[0-9abcdefghjkmnpqrstvwxyz]{8}$")

func piRequest(h http.Handler, path, body string) *httptest.ResponseRecorder {
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, "/api/v2/"+path, strings.NewReader(body))
	r.Header.Set("X-Subrouter-Session", "pi-session")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPiCatalogAndNativeStreams(t *testing.T) {
	var lists, calls atomic.Int32
	chat := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/qwen/v1/chat/completions" && session.ExtractModel(r, 4096) != "qwen4-max" {
			t.Error("expected the stable Qwen wire ID")
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[]}\n\n")
		if n != 3 {
			io.WriteString(w, "data: [DONE]\n\n")
		}
	}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/models": func(w http.ResponseWriter, r *http.Request) {
			lists.Add(1)
			if r.URL.Query().Get("client_version") != "0.177.3" {
				t.Error("old client version")
			}
			if r.Header.Get("Authorization") == "Bearer first" {
				jsonHandler(`{"models":[{"slug":"gpt-6.3-astra","context_window":272000,"max_context_window":872000}]}`)(w, r)
			} else {
				jsonHandler(`{"models":[{"slug":"gpt-6.3-astra","context_window":272000,"max_context_window":600000},{"slug":"new-model"}]}`)(w, r)
			}
		},
		"/kimi/v1/models":           jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/qwen/v1/models":           jsonHandler(`{"data":[{"id":"qwen4-max-preview"},{"id":"qwen4.0-max-preview"},{"id":"qwen4-max"}]}`),
		"/qwen/v1/chat/completions": chat,
		"/kimi/v1/chat/completions": chat,
		"/codex/responses": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer second" {
				t.Error("account did not advertise model")
			}
			jsonHandler(`{"status":"completed"}`)(w, r)
		},
	})
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Sessions: store, MaxBodyBytes: 1 << 20, CodexUpstream: up.url(t, "/codex"), KimiUpstream: up.url(t, "/kimi"), QwenTokenUpstream: up.url(t, "/qwen"),
		Accounts: []accounts.Account{
			{ID: "one", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "first"},
			{ID: "two", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "second"},
			{ID: "ki", Label: "Kimi plan", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "k"},
			{ID: "qw", Label: "Qwen plan", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "q"},
		}}.Handler()
	w := piRequest(h, "models", "")
	var result struct {
		Data    []piModel
		Partial bool
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Partial || len(result.Data) != 4 || result.Data[0].ID != "gpt-6.3-astra" || result.Data[0].Context != 600000 {
		up.mu.Lock()
		defer up.mu.Unlock()
		for path := range up.bodies {
			t.Log(path)
		}
		t.Fatalf("catalog status %d %s", w.Code, w.Body.String())
	}
	qwen := slices.IndexFunc(result.Data, func(model piModel) bool { return model.ID == "qwen4-max" })
	if qwen < 0 || !slices.Contains(result.Data[qwen].Aliases, "qwen4-max-preview") || !slices.Contains(result.Data[qwen].Aliases, "qwen4.0-max-preview") {
		t.Fatalf("Qwen catalog aliases = %#v", result.Data)
	}
	if len(store.All()) != 0 {
		t.Error("discovery created a session")
	}
	for i, model := range []string{"qwen4-max-preview", "k3", "k3"} {
		w = piRequest(h, "c/openai/chat/completions", `{"model":"`+model+`","messages":[],"stream":true}`)
		if w.Code != 200 || !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) || w.Header().Get("X-Subrouter-Account-Label") != "" || !strings.Contains(w.Body.String(), `"subrouter"`) || strings.Contains(w.Body.String(), "interrupted") != (i == 2) {
			t.Fatalf("%s status %d account %q body %s", model, w.Code, w.Header().Get("X-Subrouter-Account-ID"), w.Body.String())
		}
	}
	w = piRequest(h, "c/openai/responses", `{"model":"new-model","input":[]}`)
	if w.Code != 200 || !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) || lists.Load() != 2 || calls.Load() != 3 {
		t.Fatalf("status %d lists %d calls %d", w.Code, lists.Load(), calls.Load())
	}
}

func TestPiAccountSwitch(t *testing.T) {
	var calls atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/models": jsonHandler(`{"models":[{"slug":"gpt-test"}]}`),
		"/codex/responses": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "encrypted_content") {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"code":"invalid_encrypted_content"}}`)
				return
			}
			if !strings.Contains(string(raw), "visible") {
				t.Error("lost visible turn")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
		},
	})
	accts := []accounts.Account{{ID: "a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "first"}}
	h := ccTestServerWith(t, up, accts)
	w := piRequest(h, "c/openai/responses", `{"model":"gpt-test","input":"visible","stream":true}`)
	firstID := w.Header().Get("X-Subrouter-Account-ID")
	if !publicAccountPattern.MatchString(firstID) {
		t.Fatalf("first turn %d %s", w.Code, w.Body.String())
	}
	accts[0] = accounts.Account{ID: "b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "second"}
	w = piRequest(h, "c/openai/responses", `{"model":"gpt-test","input":[{"type":"reasoning","encrypted_content":"sealed"},{"role":"user","content":"visible"}],"stream":true}`)
	if w.Code != 200 || w.Header().Get("X-Subrouter-Account-ID") == firstID || !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) || calls.Load() != 3 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("second turn %d %s calls %d", w.Code, w.Body.String(), calls.Load())
	}
}

func TestPiClaudeHistoryAndErrors(t *testing.T) {
	var calls atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": jsonHandler(`{"data":[{"id":"claude-opus-5","max_input_tokens":200000,"max_tokens":8192}]}`),
		"/claude/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			switch calls.Add(1) {
			case 1:
				http.Error(w, `{"error":{"type":"invalid_request_error","message":"Invalid signature in thinking block"}}`, 400)
			case 2:
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "signature") || !strings.Contains(string(raw), "tool_use") {
					t.Error("invalid replay")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			case 3:
				http.Error(w, `{"error":{"message":"prompt is too long"}}`, 400)
			default:
				http.Error(w, `{"error":{"message":"invalid parameter"}}`, 400)
			}
		},
	})
	h := ccTestServerWith(t, up, []accounts.Account{{ID: "claude", Source: filepath.Join(t.TempDir(), "profile"), Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "c"}})
	w := piRequest(h, "c/anthropic/v1/messages", `{"model":"claude-opus-5","stream":true,"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"sealed"},{"type":"tool_use","id":"t1"}]}]}`)
	if w.Code != 200 || calls.Load() != 2 || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("replay %d calls %d", w.Code, calls.Load())
	}
	var usage struct{ Accounts []piAccount }
	if err := json.Unmarshal(piRequest(h, "usage", "").Body.Bytes(), &usage); err != nil || len(usage.Accounts) != 1 || usage.Accounts[0].ID != w.Header().Get("X-Subrouter-Account-ID") {
		t.Fatal("stream and inventory identify different Claude accounts")
	}
	for _, code := range []string{"context_length_exceeded", "api_error", "model_not_found"} {
		id := "claude-opus-5"
		if code == "model_not_found" {
			id = "missing"
		}
		w = piRequest(h, "c/anthropic/v1/messages", `{"model":"`+id+`","messages":[]}`)
		if !strings.Contains(w.Body.String(), code) || !strings.Contains(w.Body.String(), `"type":"error"`) || code != "model_not_found" && !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) {
			t.Errorf("expected %s, got %d %s", code, w.Code, w.Body.String())
		}
	}
}

func TestPiErrors(t *testing.T) {
	for _, tc := range []struct {
		body, code string
		status     int
	}{
		{`{"error":{"type":"usage_limit_reached","resets_in_seconds":120}}`, "insufficient_quota", 429},
		{`{"error":{"code":"rate_limit_exceeded"}}`, "rate_limit_exceeded", 429},
		{`{"error":{"code":"context_length_exceeded"}}`, "context_length_exceeded", 400},
	} {
		w := httptest.NewRecorder()
		piReply(w, claudeCodeAPIResponses, &ccInnerResponse{status: tc.status, header: http.Header{}, body: io.NopCloser(strings.NewReader(tc.body))})
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || tc.code == "insufficient_quota" && w.Header().Get("Retry-After") != "120" {
			t.Errorf("expected %s, got %d %s retry %q", tc.code, w.Code, w.Body.String(), w.Header().Get("Retry-After"))
		}
	}
}

func TestV2RetiredLeaseKeepsAuthenticationErrorShape(t *testing.T) {
	h := (Server{}).Handler()
	r := httptest.NewRequest(http.MethodPost, "/api/v2/c/openai/responses", strings.NewReader(`{"model":"gpt-test","input":[]}`))
	r.Header.Set("X-Subrouter-Lease", "retired")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || w.Header().Get("X-Subrouter-Request-ID") == "" ||
		w.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(w.Body.String(), `"type":"authentication_error"`) {
		t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
	}
}

func TestV2RejectsUnknownPathsAndRoutingOverrides(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer up.Close()
	h := Server{Upstream: mustParseURL(t, up.URL), Sessions: newSessionStore(t), LocalProxyToken: "fixture"}.Handler()
	for _, tc := range []struct {
		path, header string
		status       int
	}{
		{"/api/v2/models", "", 401},
		{"/api/v2/admin/accounts", "Authorization", 404},
		{"/api/v2/c/openai/responses", "X-Subrouter-Account-ID", 400},
		{"/api/v2/c/openai/responses", "X-Model", 400},
		{"/api/v2/c/openai/responses?model=other", "Authorization", 400},
		{"/api/v2", "Authorization", 200},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		if strings.Contains(tc.path, "responses") {
			r.Method = "POST"
		}
		if tc.header != "" {
			r.Header.Set(tc.header, "fake")
			r.Header.Set("Authorization", "Bearer fixture")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || calls.Load() != 0 {
			t.Errorf("%s got %d, upstream calls %d", tc.path, w.Code, calls.Load())
		}
	}
}

func TestV2TenantScope(t *testing.T) {
	registry, h, _ := newMultiTenantFixture(t)
	useKey := "srt_" + strings.Repeat("1", 32)
	manageKey := "srt_" + strings.Repeat("2", 32)
	for key, capability := range map[string]tenant.Capability{useKey: tenant.CapabilityUse, manageKey: tenant.CapabilityManageAccounts} {
		if _, err := registry.EnsureExternalRestricted("test-v2", "test", key, []tenant.Capability{capability}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key, path, method string
		want              int
	}{
		{useKey, "/models", "GET", 200},
		{useKey, "/usage", "GET", 200},
		{useKey, "/admin/accounts", "POST", 403},
		{useKey, "/diagnostics/errors", "GET", 403},
		{manageKey, "/usage", "GET", 200},
		{manageKey, "/c/openai/responses", "POST", 403},
	} {
		req := httptest.NewRequest(tc.method, v2Base+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "legacy@example.com") {
			t.Errorf("%s %s got %d, want %d with tenant-only data", tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestV2PublishedOperations(t *testing.T) {
	h := Server{}.Handler()
	w := piRequest(h, "openapi.json", "")
	var schema struct {
		Paths map[string]map[string]json.RawMessage
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &schema) != nil || len(schema.Paths) == 0 {
		t.Fatal("missing public schema")
	}
	for path, methods := range schema.Paths {
		for method := range methods {
			if v2Match(httptest.NewRequest(strings.ToUpper(method), v2Base+path, nil)).path == "" {
				t.Fatalf("unimplemented %s %s", method, path)
			}
		}
	}
	for _, op := range v2Routes {
		if schema.Paths[op.path][strings.ToLower(op.method)] == nil {
			t.Errorf("missing %s", op.path)
		}
	}
	w = piRequest(h, "models", "")
	tag := w.Header().Get("ETag")
	if w.Code != 200 || tag == "" {
		t.Fatal("missing model cache validator")
	}
	req := httptest.NewRequest("GET", v2Base+"/models", nil)
	req.Header.Set("If-None-Match", tag)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 304 || w.Body.Len() != 0 {
		t.Fatalf("unchanged models: %d", w.Code)
	}
}

func TestV2QwenUsesUnifiedSchedulerForAliases(t *testing.T) {
	var oauth, plan atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/oauth/v1/models": jsonHandler(`{"data":[{"id":"qwen4.0-max-preview"}]}`),
		"/plan/v1/models":  jsonHandler(`{"data":[{"id":"qwen4-max-preview"}]}`),
		"/oauth/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			if model := session.ExtractModel(r, 4096); model != "qwen4.0-max-preview" {
				t.Errorf("wrong OAuth model %q", model)
			}
			oauth.Add(1)
			http.Error(w, `{"error":{"code":"insufficient_quota","message":"insufficient credits"}}`, 402)
		},
		"/plan/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			if model := session.ExtractModel(r, 4096); model != "qwen4-max-preview" {
				t.Errorf("wrong Token Plan model %q", model)
			}
			plan.Add(1)
			jsonHandler(`{"choices":[{"message":{"content":"ok"}}]}`)(w, r)
		},
	})
	h := Server{Sessions: newSessionStore(t), MaxBodyBytes: 4096, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), QwenOAuthUpstream: up.url(t, "/oauth/v1"), QwenTokenUpstream: up.url(t, "/plan/v1"), Accounts: []accounts.Account{
		{ID: "qwen-subscription:a", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, Token: "first"},
		{ID: "qwen-token:b", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "second"},
	}}.Handler()
	for _, id := range []string{"qwen4-max-preview", "qwen4.0-max-preview"} {
		w := piRequest(h, "c/openai/chat/completions", `{"model":"`+id+`","messages":[]}`)
		if w.Code != 200 || !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) {
			t.Fatalf("alias %s status %d", id, w.Code)
		}
	}
	if oauth.Load() != 1 || plan.Load() != 2 {
		t.Fatalf("sent %d subscription, %d plan", oauth.Load(), plan.Load())
	}
}

func TestV2PreservesAnthropicOptions(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": jsonHandler(`{"data":[{"id":"claude-test"}]}`),
		"/claude/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("beta") != "true" || !strings.Contains(r.Header.Get("Anthropic-Beta"), "afk-mode-test") {
				t.Error("lost native beta options")
			}
			jsonHandler(`{"type":"message"}`)(w, r)
		},
	})
	h := ccTestServerWith(t, up, []accounts.Account{{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "fixture"}})
	req := httptest.NewRequest("POST", v2Base+"/c/anthropic/v1/messages?beta=true", strings.NewReader(`{"model":"claude-test","messages":[]}`))
	req.Header.Set("Anthropic-Beta", "afk-mode-test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("Messages status %d", w.Code)
	}
}

func TestV2NeverDropsCompactedHistory(t *testing.T) {
	var sends atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/models": jsonHandler(`{"models":[{"slug":"gpt-test"}]}`),
		"/codex/responses": func(w http.ResponseWriter, r *http.Request) {
			sends.Add(1)
			http.Error(w, `{"error":{"code":"invalid_encrypted_content"}}`, 400)
		},
	})
	h := ccTestServerWith(t, up, []accounts.Account{{ID: "a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}})
	w := piRequest(h, "c/openai/responses", `{"model":"gpt-test","input":[{"type":"compaction","encrypted_content":"history"}]}`)
	if w.Code != 400 || sends.Load() != 1 {
		t.Fatalf("compacted history rejected, status %d sends %d", w.Code, sends.Load())
	}
}

func TestV2ChecksCredentialAtSend(t *testing.T) {
	a := accounts.Account{ID: "shared", Provider: accounts.ProviderKimi, Token: "original"}
	allowed := piEligibility{piAccountIdentity(a): {credential: usageStatusCredentialKey(a)}}
	req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	if _, err := allowed.prepare(req, a); err != nil {
		t.Fatal(err)
	}
	a.Token = "replacement"
	if _, err := allowed.prepare(req, a); err == nil {
		t.Fatal("new credential inherited old credential's catalog")
	}
}

func TestV2InPlaceRefreshAndReload(t *testing.T) {
	a := accounts.Account{Provider: accounts.ProviderCodex, ID: "one", AuthMode: accounts.AuthModeOAuth, Token: "before"}
	ref := &AccountRef{accounts: []accounts.Account{a}, accountGeneration: 5}
	allowed := piEligibility{piAccountIdentity(a): {credential: usageStatusCredentialKey(a), owner: ref, generation: 5}}
	next := a
	next.Token = "after"
	ref.replace(next)
	if !allowed.accepts(next) || allowed.accepts(a) {
		t.Fatal("refresh must admit only the current grant")
	}
	ref.mu.Lock()
	ref.accountGeneration++
	ref.mu.Unlock()
	if allowed.accepts(next) {
		t.Fatal("reload did not invalidate prior discovery")
	}
}

func TestV2ExhaustedQwenPoolBeforeSend(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/v1/models":           jsonHandler(`{"data":[{"id":"qwen4-max"}]}`),
		"/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) { t.Error("exhausted subscription received inference") },
	})
	a := accounts.Account{ID: "qwen-subscription:member", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	h := Server{Sessions: newSessionStore(t), MaxBodyBytes: 4096, SchedulerRef: scheduler, QwenOAuthUpstream: up.url(t, "/v1"), Accounts: []accounts.Account{a}}.Handler()
	if w := piRequest(h, "models", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "qwen4-max") {
		t.Fatal("model discovery failed")
	}
	scheduler.MarkExhaustedUntil(a.Provider, a.ID, "", time.Now().Add(time.Hour))
	w := piRequest(h, "c/openai/chat/completions", `{"model":"qwen4-max","messages":[],"stream":true}`)
	var reply struct {
		Error     piAPIError
		Subrouter piAccounting
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if w.Code != 429 || reply.Error.Code != "insufficient_quota" || w.Header().Get("Retry-After") == "" || w.Header().Get("X-Subrouter-Account-ID") != "" || reply.Subrouter.AccountID != nil || reply.Subrouter.Cost.Kind != "no_charge" {
		t.Fatalf("status %d code %q retry %q attributed %t cost %q", w.Code, reply.Error.Code, w.Header().Get("Retry-After"), reply.Subrouter.AccountID != nil, reply.Subrouter.Cost.Kind)
	}
}
