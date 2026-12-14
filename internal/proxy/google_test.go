package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/session"
)

func TestGoogleGateway(t *testing.T) {
	var oauth, paid atomic.Int32
	var reject, throttle atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(ClientNameHeader) != "" {
			t.Error("client name leaked upstream")
		}
		api := strings.HasPrefix(r.URL.Path, "/v1beta/")
		if api {
			if r.Header.Get("X-Goog-Api-Key") != "fixture-api" || r.Header.Get("Authorization") != "" {
				t.Error("API key isolation failed")
			}
		} else if r.Header.Get("Authorization") != "Bearer fixture-sub" || r.Header.Get("X-Goog-Api-Key") != "" {
			t.Error("OAuth isolation failed")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1internal:fetchAvailableModels":
			io.WriteString(w, `{"models":{"gemini-test":{"displayName":"Test","maxTokens":1048576,"maxOutputTokens":65536}}}`)
			return
		case "/v1beta/models":
			io.WriteString(w, `{"models":[{"name":"models/gemini-test","supportedGenerationMethods":["generateContent"],"inputTokenLimit":1048576,"outputTokenLimit":65536}]}`)
			return
		case "/v1internal:generateContent", "/v1internal:streamGenerateContent":
			oauth.Add(1)
			if reject.Load() {
				w.WriteHeader(429)
				if throttle.Load() {
					io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Temporary rate limit"}}`)
					return
				}
				io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted"}}`)
				return
			}
		case "/v1beta/models/gemini-test:generateContent", "/v1beta/models/gemini-test:streamGenerateContent":
			paid.Add(1)
		default:
			t.Errorf("unexpected upstream operation %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		var request map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("missing Google request")
		}
		if !api {
			if string(request["model"]) != `"gemini-test"` || request["project"] != nil {
				t.Error("wrong subscription envelope")
			}
			var inner map[string]json.RawMessage
			if json.Unmarshal(request["request"], &inner) != nil {
				t.Error("missing envelope")
			}
			request = inner
		}
		if len(request["contents"]) == 0 {
			t.Error("missing contents")
		}
		data := `{"candidates":[{"content":{"role":"model","parts":[{"text":"test-answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"thoughtsTokenCount":1,"cachedContentTokenCount":2,"totalTokenCount":8}}`
		if !api {
			data = `{"response":` + data + "}"
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			if r.URL.Query().Get("alt") != "sse" {
				t.Error("missing SSE format")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"first\"}]}}]}\n\n")
			fmt.Fprintf(w, "data: %s\n\n", data)
		} else {
			io.WriteString(w, data)
		}
	}))
	defer upstream.Close()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := Server{
		Sessions: store, MaxBodyBytes: 1 << 20, LocalProxyToken: "fixture",
		TokenUsage:          NewTokenUsageRecorder("", WithTokenUsageClock(fixedClock(time.Now()))),
		AntigravityUpstream: mustParseURL(t, upstream.URL), GeminiUpstream: mustParseURL(t, upstream.URL),
		Accounts: []accounts.Account{
			{ID: "first", Provider: accounts.ProviderAntigravity, AuthMode: accounts.AuthModeOAuth, Token: "fixture-sub"},
			{ID: "second", Provider: accounts.ProviderGemini, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-api"},
		},
	}
	h := s.Handler()
	call := func(path, body string) *httptest.ResponseRecorder {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subrouter-Session", "fixture")
		r.Header.Set(ClientNameHeader, "test-device")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	for _, tc := range []struct{ path, body, want string }{
		{"/api/v2/models", "", "gemini-test-api"},
		{"/api/v2/providers/antigravity", "", "anthropic-messages"},
		{"/api/v2/providers/gemini", "", "openai-responses"},
		{"/api/v2/p/antigravity/models?api=anthropic-messages", "", "gemini-test"},
		{"/api/v2/p/gemini/models?api=openai-responses", "", "gemini-test"},
		{"/api/v2/p/antigravity/v1/messages", `{"model":"gemini-test","messages":[{"role":"user","content":"hi"}]}`, "test-answer"},
		{"/api/v2/p/gemini/responses", `{"model":"gemini-test","input":"hi"}`, "test-answer"},
		{"/api/v2/c/claude-code/v1/models", "", "claude-sr.google.gemini-test"},
		{"/api/v2/c/google/v1beta/models", "", "models/gemini-test"},
		{"/api/v2/c/openai/models", "", "gemini-test"},
		{"/claude-code/v1/models", "", "claude-sr.google.gemini-test"},
		{"/api/v2/c/google/v1beta/models/gemini-test:streamGenerateContent", `{"contents":[{"parts":[{"text":"hi"}]}]}`, "test-answer"},
		{"/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test","messages":[{"role":"user","content":"hi"}],"max_tokens":80}`, "test-answer"},
		{"/claude-code/v1/messages", `{"model":"claude-sr.google.gemini-test","messages":[{"role":"user","content":"hi"}],"max_tokens":80}`, "test-answer"},
		{"/api/v2/c/openai/responses", `{"model":"gemini-test","input":"hi","stream":true}`, "response.completed"},
		{"/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test-api","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":80}`, "message_stop"},
	} {
		rec := call(tc.path, tc.body)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s status=%d missing %q", tc.path, rec.Code, tc.want)
		}
		if tc.body != "" && strings.HasPrefix(tc.path, "/api/v2/") {
			req := httptest.NewRequest("GET", "/api/v2/requests/"+rec.Header().Get("X-Subrouter-Request-ID"), nil)
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set(v2ReceiptProofHeader, rec.Header().Get(v2ReceiptProofHeader))
			receipt := httptest.NewRecorder()
			h.ServeHTTP(receipt, req)
			var got v2ReceiptData
			if receipt.Code != 200 || json.Unmarshal(receipt.Body.Bytes(), &got) != nil || got.State != "completed" || got.AccountID == nil || *got.AccountID == "" || *got.AccountID != rec.Header().Get("X-Subrouter-Account-ID") {
				t.Errorf("%s missing or misattributed receipt, status %d", tc.path, receipt.Code)
			}
			if got.Tokens == nil || int64Value(got.Tokens.Input) != 4 || int64Value(got.Tokens.Output) != 4 || int64Value(got.Tokens.CachedInput) != 2 {
				t.Errorf("%s receipt status=%d state=%s, want complete Google usage", tc.path, receipt.Code, got.State)
			}
		}
	}
	if oauth.Load() != 5 || paid.Load() != 2 {
		t.Errorf("subscription=%d paid=%d", oauth.Load(), paid.Load())
	}
	reject.Store(true)
	rec := call("/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code < 400 || paid.Load() != 2 {
		t.Errorf("subscription rejection status=%d paid=%d", rec.Code, paid.Load())
	}

	s.GeminiPaidFallback = true
	h = s.Handler()
	throttle.Store(true)
	rec = call("/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 429 || paid.Load() != 2 {
		t.Errorf("temporary throttle status=%d paid=%d", rec.Code, paid.Load())
	}
	throttle.Store(false)
	rec = call("/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || paid.Load() != 3 {
		t.Errorf("authorized fallback status=%d paid=%d", rec.Code, paid.Load())
	}
	rec = call("/api/v2/c/anthropic/v1/messages", `{"model":"gemini-test-subscription","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code < 400 || paid.Load() != 3 {
		t.Errorf("pinned fallback status=%d paid=%d", rec.Code, paid.Load())
	}
	rows, err := s.TokenUsage.Rows(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d ledger rows, want one per Google source", len(rows))
	}
	for _, row := range rows {
		want, failures := int64(5), int64(4)
		provider, account := "antigravity", "first"
		if row.Provider == "gemini" {
			want, failures, provider, account = 3, 0, "gemini", "second"
		}
		if row.Model != "gemini-test" || row.Provider != provider || row.AccountID != account || row.Client != "test-device" {
			t.Errorf("unexpected attribution for %s", row.Provider)
		}
		if row.Requests != want || row.RequestsWithoutUsage != 0 || row.UpstreamErrors["429"] != failures {
			t.Errorf("%s model=%q requests=%d missing=%d refusals=%d", row.Provider, row.Model, row.Requests, row.RequestsWithoutUsage, row.UpstreamErrors["429"])
		}
		if row.InputTokens != 4*want || row.CachedInputTokens != 2*want || row.OutputTokens != 4*want || row.ReasoningOutputTokens != want || row.StopReasons["stop"] != want || row.TTFBCount != want || row.DurationCount != want {
			t.Errorf("%s in=%d cached=%d out=%d thoughts=%d stops=%d first bytes=%d durations=%d", row.Provider, row.InputTokens, row.CachedInputTokens, row.OutputTokens, row.ReasoningOutputTokens, row.StopReasons["stop"], row.TTFBCount, row.DurationCount)
		}
	}
}

func TestGeminiTenantEnrollmentAndInference(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Goog-Api-Key") != "fixture-google" || r.Header.Get("Authorization") != "" {
			t.Error("expected only the enrolled Google credential")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1beta/models":
			io.WriteString(w, `{"models":[{"name":"models/gemini-test","supportedGenerationMethods":["generateContent"]}]}`)
		case "/v1beta/models/gemini-test:generateContent":
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"OK"}]},"finishReason":"STOP"}]}`)
		default:
			t.Error("unexpected Google operation")
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	registry := tenant.NewRegistry(t.TempDir())
	row, manage, err := registry.Create("google-test")
	if err != nil {
		t.Fatal(err)
	}
	use := "srt_" + strings.Repeat("7", 32)
	if _, err := registry.EnsureExternalRestricted(row.ID, row.Name, use, []tenant.Capability{tenant.CapabilityUse}); err != nil {
		t.Fatal(err)
	}
	h := (&MultiTenant{Registry: registry, Base: Server{GeminiUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 1 << 20}}).Handler(http.NotFoundHandler())
	const path = "/api/v2/admin/imports"
	const enrollment = `{"provider":"gemini","codex":{"email":"gemini:personal","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"fixture-google"}}}`
	if denied := v2ImportRequestForTest(h, "POST", path, use, "denied", enrollment); denied.Code != 403 {
		t.Fatalf("inference-only enrollment status %d", denied.Code)
	}
	id := v2ImportResultID(t, v2ImportRequestForTest(h, "POST", path, manage, "add-gemini", enrollment), "personal", "fixture-google")
	rec := v2ImportRequestForTest(h, "POST", "/api/v2/c/google/v1beta/models/gemini-test:generateContent", use, "", `{"contents":[{"parts":[{"text":"hi"}]}]}`)
	if rec.Code != 200 || rec.Header().Get("X-Subrouter-Account-ID") != id || !strings.Contains(rec.Body.String(), `"text":"OK"`) {
		t.Fatalf("tenant generation status %d, expected enrolled account and response", rec.Code)
	}
}
