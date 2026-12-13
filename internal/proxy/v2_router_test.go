package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestV2RouteContract(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Permission string `json:"x-permission"`
		}
	}
	if err := json.Unmarshal(v2Spec, &spec); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for path, row := range spec.Paths {
		for method, op := range row {
			if op.Permission == "" {
				continue
			}
			seen++
			r := httptest.NewRequest(strings.ToUpper(method), v2Base+path, nil)
			if route := v2Match(r); route.path != path || route.permission != op.Permission {
				t.Errorf("%s %s: registered %+v want permission %s", method, path, route, op.Permission)
			}
		}
	}
	const expectedOperations = 66
	if seen != len(v2Routes) || seen != expectedOperations {
		t.Errorf("registered %d, documented %d, want %d", len(v2Routes), seen, expectedOperations)
	}
}

func TestV2Authorization(t *testing.T) {
	h := Server{AdminToken: "admin", LocalProxyToken: "pool"}.Handler()
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/health", "pool", 200}, {"/health", "bad", 401}, {"/diagnostics/errors", "pool", 403},
		{"/admin/tenants", "pool", 403}, {"/sessions/example/id", "pool", 403},
		{"/models/", "pool", 404}, {"/sessions/codex/", "admin", 404},
		{"/admin/unknown", "pool", 404}, {"/capabilities", "admin", 200},
	} {
		req := httptest.NewRequest("GET", v2Base+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s got %d want %d", tc.path, w.Code, tc.want)
		}
	}
	key := tenant.Key{Restricted: true, Capabilities: []tenant.Capability{tenant.CapabilityUse}}
	for _, route := range v2Routes {
		got := tenantCredentialAllows(key, v2Base+route.path, route.method)
		if got != (route.permission == "read" || route.permission == "pool") {
			t.Errorf("tenant %s %s allowed=%v", route.method, route.path, got)
		}
	}
}

func TestV2PageCursor(t *testing.T) {
	rows := []int{1, 2}
	page := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/v2/sessions?limit=1&"+query, nil)
		v2Page(w, r, rows)
		return w
	}
	var a struct {
		Data []int
		Next string `json:"next_cursor"`
	}
	if err := json.Unmarshal(page("").Body.Bytes(), &a); err != nil || a.Next == "" || len(a.Data) != 1 || a.Data[0] != 1 {
		t.Fatal("missing first page")
	}
	next := page("cursor=" + a.Next)
	if next.Code != 200 || !strings.Contains(next.Body.String(), "2") {
		t.Errorf("bad next page: %d", next.Code)
	}
	if page("cursor="+a.Next+"&model=changed").Code != 400 || page("cursor=bad").Code != 400 {
		t.Fatal("invalid cursor accepted")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v2/usage/tokens", nil)
	from, to, err := v2Range(req)
	if err != nil || to.Sub(from) != time.Hour {
		t.Fatal("bad default range")
	}
}

func TestV2ScopeIsolation(t *testing.T) {
	var catalog, oauth, plan atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/oauth/v1/models": func(w http.ResponseWriter, r *http.Request) {
			catalog.Add(1)
			jsonHandler(`{"data":[{"id":"qwen4-max","context_length":2000}]}`)(w, r)
		},
		"/token/v1/models": func(w http.ResponseWriter, r *http.Request) {
			catalog.Add(1)
			jsonHandler(`{"data":[{"id":"qwen4-max","context_length":4000}]}`)(w, r)
		},
		"/oauth/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) { oauth.Add(1); jsonHandler(`{"choices":[]}`)(w, r) },
		"/token/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) { plan.Add(1); jsonHandler(`{"choices":[]}`)(w, r) },
	})
	sessions := newSessionStore(t)
	h := Server{Sessions: sessions, QwenOAuthUpstream: up.url(t, "/oauth/v1"), QwenTokenUpstream: up.url(t, "/token/v1"), Accounts: []accounts.Account{
		{ID: "qwen-subscription:a", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, Token: "first"},
		{ID: "qwen-token:b", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "second"},
	}}.Handler()
	for _, tc := range []struct {
		path, base string
		window     int
	}{
		{"models", "/c/openai", 2000}, {"p/qwen-token/models", "/p/qwen-token", 4000}, {"p/qwen-oauth/models", "/p/qwen-oauth", 2000}, {"models", "/c/openai", 2000},
	} {
		w := piRequest(h, tc.path, "")
		var reply struct{ Data []piModel }
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Data) != 1 || reply.Data[0].Context != tc.window || reply.Data[0].BasePath != tc.base {
			t.Fatalf("bad scope %s status %d", tc.path, w.Code)
		}
	}
	if catalog.Load() != 4 {
		t.Errorf("provider catalog evicted another scope: %d calls", catalog.Load())
	}
	for _, path := range []string{"p/qwen-oauth/chat/completions", "p/qwen-token/chat/completions", "c/openai/chat/completions"} {
		w := piRequest(h, path, `{"model":"qwen4-max","messages":[]}`)
		if w.Code != 200 {
			t.Fatalf("%s status %d", path, w.Code)
		}
	}
	if plan.Load() != 1 || oauth.Load() != 2 || len(sessions.All()) != 3 {
		t.Fatalf("oauth=%d plan=%d sessions=%d", oauth.Load(), plan.Load(), len(sessions.All()))
	}
}

func TestV2OptionalOperations(t *testing.T) {
	var count, compact atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":                jsonHandler(`{"data":[{"id":"claude-test"}]}`),
		"/codex/models":                    jsonHandler(`{"models":[{"slug":"gpt-test"}]}`),
		"/claude/v1/messages/count_tokens": func(w http.ResponseWriter, r *http.Request) { count.Add(1); jsonHandler(`{"input_tokens":5}`)(w, r) },
		"/codex/responses/compact":         func(w http.ResponseWriter, r *http.Request) { compact.Add(1); jsonHandler(`{"output":[]}`)(w, r) },
	})
	h := ccTestServerWith(t, up, []accounts.Account{
		{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "a"},
		{ID: "b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "b"},
	})
	for _, tc := range []struct{ path, model string }{
		{"c/anthropic/v1/messages/count_tokens", "claude-test"}, {"p/claude/v1/messages/count_tokens", "claude-test"},
		{"c/openai/responses/compact", "gpt-test"}, {"p/codex/responses/compact", "gpt-test"},
	} {
		w := piRequest(h, tc.path, `{"model":"`+tc.model+`","input":[],"messages":[]}`)
		if w.Code != 200 {
			t.Errorf("%s status %d", tc.path, w.Code)
		}
	}
	if count.Load() != 2 || compact.Load() != 2 {
		t.Fatalf("count=%d compact=%d", count.Load(), compact.Load())
	}
}

func TestV2TokenPlanBothInterfacesUseOneAccount(t *testing.T) {
	var chat, messages atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/chat/v1/models":           jsonHandler(`{"data":[{"id":"qwen4-max"}]}`),
		"/anthropic/v1/models":      jsonHandler(`{"data":[{"id":"qwen4-max"}]}`),
		"/chat/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) { chat.Add(1); jsonHandler(`{"choices":[]}`)(w, r) },
		"/anthropic/v1/messages": func(w http.ResponseWriter, r *http.Request) {
			messages.Add(1)
			jsonHandler(`{"type":"message","content":[]}`)(w, r)
		},
	})
	a := accounts.Account{ID: "qwen-token:example", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "fixture"}
	h := Server{Sessions: newSessionStore(t), MaxBodyBytes: 4096, Accounts: []accounts.Account{a}, QwenTokenUpstream: up.url(t, "/chat/v1"), QwenAnthropicUpstream: up.url(t, "/anthropic")}.Handler()
	var usage struct{ Accounts []piAccount }
	if err := json.Unmarshal(piRequest(h, "usage", "").Body.Bytes(), &usage); err != nil || len(usage.Accounts) != 1 {
		t.Fatal("missing test account")
	}
	for _, path := range []string{"p/qwen-token/chat/completions", "p/qwen-token/v1/messages"} {
		w := piRequest(h, path, `{"model":"qwen4-max","messages":[]}`)
		if w.Code != 200 || w.Header().Get("X-Subrouter-Account-ID") != usage.Accounts[0].ID {
			t.Errorf("%s status %d, identity matched %t", path, w.Code, w.Header().Get("X-Subrouter-Account-ID") == usage.Accounts[0].ID)
		}
	}
	if chat.Load() != 1 || messages.Load() != 1 {
		t.Fatalf("chat=%d messages=%d", chat.Load(), messages.Load())
	}
}

func TestV2TenantErrorsUseNativeEnvelope(t *testing.T) {
	_, h, _ := newMultiTenantFixture(t)
	for _, prefix := range []string{"", "/t/srt_11111111111111111111111111111111"} {
		r := httptest.NewRequest("POST", prefix+"/api/v2/c/anthropic/v1/messages", nil)
		if prefix == "" {
			r.Header.Set("Authorization", "Bearer srt_11111111111111111111111111111111")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var body struct {
			Type  string
			Error piAPIError
		}
		if w.Code != 401 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Type != "error" || body.Error.Type != "authentication_error" {
			t.Fatalf("authentication refusal: %d", w.Code)
		}
	}
}

func TestV2WorksWithoutLegacyPublicRoutes(t *testing.T) {
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models":           jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/kimi/v1/chat/completions": jsonHandler(`{"choices":[{"message":{"content":"ok"}}]}`),
	})
	s := Server{LocalProxyToken: "fixture", Sessions: newSessionStore(t), MaxBodyBytes: 4096, KimiUpstream: up.url(t, "/kimi"),
		Accounts: []accounts.Account{{ID: "private", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-key"}}}
	s = s.initHandler()
	mux := http.NewServeMux()
	s.registerV2(mux)
	call := func(path, body string) *httptest.ResponseRecorder {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/_subrouter/usage-status", "/v1/models", "/kimi/v1/models", "/claude-code/v1/models"} {
		if w := call(path, ""); w.Code != 404 {
			t.Fatalf("%s still registered", path)
		}
	}
	for _, path := range []string{"/api/v2", "/api/v2/models", "/api/v2/p/kimi/models", "/api/v2/usage", "/api/v2/accounts"} {
		if w := call(path, ""); w.Code != 200 {
			t.Fatalf("%s returned %d", path, w.Code)
		}
	}
	for _, path := range []string{"/api/v2/c/openai/chat/completions", "/api/v2/p/kimi/chat/completions"} {
		w := call(path, `{"model":"k3","messages":[]}`)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"ok"`) || !publicAccountPattern.MatchString(w.Header().Get("X-Subrouter-Account-ID")) {
			t.Fatalf("%s failed: %d", path, w.Code)
		}
	}
}

func TestV2RejectsAmbiguousPathsWithoutRedirectOrForwarding(t *testing.T) {
	registry, handler, upstream := newMultiTenantFixture(t)
	_, key, err := registry.Create("routing")
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "/t/" + key} {
		for _, path := range []string{"/api/v2//admin/imports", "/api/v2/./admin/imports", "/api/v2/x/../admin/imports", "/api%2Fv2/admin/imports", "/api/v2%2Fadmin/imports"} {
			req := httptest.NewRequest(http.MethodPost, prefix+path, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != 404 && w.Code != 403 || w.Header().Get("Location") != "" || upstream() != "" {
				t.Errorf("ambiguous path %s returned %d, redirect=%t, forwarded=%t", path, w.Code, w.Header().Get("Location") != "", upstream() != "")
			}
		}
	}
}
