package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

// These fixtures are independent of the production registry. A new backend
// must declare its real wire/auth/failure contract here before it passes.
type registryRecoveryFixture struct {
	family, path, upstreamPath string
	owner                      accounts.Provider
	modes                      []accounts.AuthMode
	bothAuth, anthropicVersion bool
}
type registryWireFixture struct {
	request, success string
	failureStatus    int
	failure          string
}

func TestRegisteredProviderRecoveryThroughHandler(t *testing.T) {
	resetConfiguredProviders(t)
	if err := ConfigureOpenAICompatibleProviders([]OpenAICompatibleProvider{{Name: "contract-declared", Aliases: []string{"contract-alias"}, BaseURL: "https://declared.invalid/custom/v1"}}); err != nil {
		t.Fatal(err)
	}
	api := []accounts.AuthMode{accounts.AuthModeAPIKey}
	both := []accounts.AuthMode{accounts.AuthModeAPIKey, accounts.AuthModeOAuth}
	fixtures := map[accounts.Provider]registryRecoveryFixture{
		accounts.ProviderGemini:                {family: "gemini", path: "/api/v2/c/google/v1beta/models/gemini-test:generateContent", upstreamPath: "/v1beta/models/gemini-test:generateContent", owner: accounts.ProviderGemini, modes: api},
		accounts.ProviderQwenOAuth:             {family: "chat-quota", path: "/qwen-oauth/chat/completions", upstreamPath: "/compatible-mode/v1/chat/completions", owner: accounts.ProviderQwenOAuth, modes: []accounts.AuthMode{accounts.AuthModeOAuth}},
		accounts.ProviderKimi:                  {family: "messages-quota", path: "/kimi/v1/messages", upstreamPath: "/coding/v1/messages", owner: accounts.ProviderKimi, modes: both, bothAuth: true, anthropicVersion: true},
		accounts.ProviderZAI:                   {family: "chat-credit", path: "/zai/chat/completions", upstreamPath: "/api/coding/paas/v4/chat/completions", owner: accounts.ProviderZAI, modes: api},
		accounts.ProviderOpenRouter:            {family: "chat-credit", path: "/openrouter/chat/completions", upstreamPath: "/api/v1/chat/completions", owner: accounts.ProviderOpenRouter, modes: api},
		accounts.ProviderDeepSeek:              {family: "chat-payment", path: "/deepseek/chat/completions", upstreamPath: "/chat/completions", owner: accounts.ProviderDeepSeek, modes: api},
		accounts.ProviderTogether:              {family: "chat-credit", path: "/together/chat/completions", upstreamPath: "/v1/chat/completions", owner: accounts.ProviderTogether, modes: api},
		accounts.ProviderFireworks:             {family: "chat-credit", path: "/fireworks/chat/completions", upstreamPath: "/inference/v1/chat/completions", owner: accounts.ProviderFireworks, modes: api},
		accounts.ProviderOpenCodeZen:           {family: "chat-credit", path: "/opencode-zen/chat/completions", upstreamPath: "/zen/v1/chat/completions", owner: accounts.ProviderOpenCodeZen, modes: api},
		accounts.ProviderGrok:                  {family: "chat-credit", path: "/grok/chat/completions", upstreamPath: "/v1/chat/completions", owner: accounts.ProviderGrok, modes: both},
		accounts.ProviderQwen:                  {family: "chat-plan-quota", path: "/qwen/chat/completions", upstreamPath: "/v1/chat/completions", owner: accounts.ProviderQwen, modes: api},
		accounts.ProviderQwenToken:             {family: "chat-plan-quota", path: "/qwen-token/chat/completions", upstreamPath: "/compatible-mode/v1/chat/completions", owner: accounts.ProviderQwenToken, modes: api},
		accounts.ProviderQwenAnthropic:         {family: "messages-plan-quota", path: "/qwen-anthropic/v1/messages", upstreamPath: "/apps/anthropic/v1/messages", owner: accounts.ProviderQwenToken, modes: api, anthropicVersion: true},
		accounts.Provider("contract-declared"): {family: "chat-credit", path: "/contract-declared/v1/chat/completions", upstreamPath: "/custom/v1/chat/completions", owner: accounts.Provider("contract-declared"), modes: api},
	}
	chatRequest := `{"model":"fixture-model","messages":[{"role":"user","content":"Reply OK."}]}`
	chatSuccess := `{"id":"chat_ok","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	messagesRequest := `{"model":"fixture-model","max_tokens":8,"messages":[{"role":"user","content":"Reply OK."}]}`
	messagesSuccess := `{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	families := map[string]registryWireFixture{
		"gemini":              {`{"contents":[{"role":"user","parts":[{"text":"Reply OK."}]}]}`, `{"candidates":[{"content":{"parts":[{"text":"OK"}]},"finishReason":"STOP"}]}`, 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`},
		"chat-credit":         {chatRequest, chatSuccess, 429, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`},
		"chat-payment":        {chatRequest, chatSuccess, 402, `{"error":{"message":"Insufficient balance."}}`},
		"chat-quota":          {chatRequest, chatSuccess, 402, `{"error":{"code":"insufficient_quota"}}`},
		"chat-plan-quota":     {chatRequest, chatSuccess, 429, `{"error":{"code":"Throttling.AllocationQuota","message":"month allocated quota exceeded"}}`},
		"messages-quota":      {messagesRequest, messagesSuccess, 403, `{"error":{"message":"You've reached your monthly usage limit for this billing cycle."}}`},
		"messages-plan-quota": {messagesRequest, messagesSuccess, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"month allocated quota exceeded"}}`},
	}
	upstreamFields := map[accounts.Provider]string{
		accounts.ProviderGemini:    "GeminiUpstream",
		accounts.ProviderQwenOAuth: "QwenOAuthUpstream", accounts.ProviderKimi: "KimiUpstream", accounts.ProviderZAI: "ZAIUpstream", accounts.ProviderOpenRouter: "OpenRouterUpstream", accounts.ProviderDeepSeek: "DeepSeekUpstream", accounts.ProviderTogether: "TogetherUpstream", accounts.ProviderFireworks: "FireworksUpstream", accounts.ProviderOpenCodeZen: "OpenCodeZenUpstream", accounts.ProviderGrok: "GrokUpstream", accounts.ProviderQwen: "QwenUpstream", accounts.ProviderQwenToken: "QwenTokenUpstream", accounts.ProviderQwenAnthropic: "QwenAnthropicUpstream",
	}
	for _, entry := range keyedProviders() {
		fixture, declared := fixtures[entry.Provider]
		if !declared {
			t.Fatalf("registered backend %s has no independently declared recovery fixture", entry.Provider)
		}
		wire, known := families[fixture.family]
		if !known {
			t.Fatalf("backend %s declares untested wire/failure family %s", entry.Provider, fixture.family)
		}
		for _, mode := range fixture.modes {
			t.Run(string(entry.Provider)+"/"+string(mode), func(t *testing.T) {
				primary := accounts.Account{ID: string(fixture.owner) + ":a-spent", Provider: fixture.owner, AuthMode: mode, Token: "fixture-spent"}
				secondary := primary
				secondary.ID = string(fixture.owner) + ":z-funded"
				secondary.Token = "fixture-funded"
				sessions := newSessionStore(t)
				if _, err := sessions.Put(string(entry.Provider), "registry-contract", primary.ID, ""); err != nil {
					t.Fatal(err)
				}
				scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
				var attempts []string
				transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
					if entry.Provider == accounts.ProviderGemini {
						if key != "" || req.Header.Get("X-Goog-Api-Key") == "" {
							t.Error("expected only a Google key")
						}
						key = req.Header.Get("X-Goog-Api-Key")
						if req.Method == http.MethodGet && req.URL.Path == "/v1beta/models" {
							return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"models":[{"name":"models/gemini-test","supportedGenerationMethods":["generateContent"]}]}`)), Request: req}, nil
						}
					}
					attempts = append(attempts, key)
					if req.URL.Path != fixture.upstreamPath {
						t.Errorf("upstream path=%s want%s", req.URL.Path, fixture.upstreamPath)
					}
					for _, header := range []string{"X-Subrouter-Session", "X-Subrouter-Account-ID", "X-Subrouter-Preferred-Account-ID"} {
						if req.Header.Get(header) != "" {
							t.Errorf("routing header %s leaked upstream", header)
						}
					}
					if req.Header.Get("X-Api-Key") != "" && !fixture.bothAuth {
						t.Error("client API key leaked to bearer-only backend")
					}
					if fixture.bothAuth && req.Header.Get("X-Api-Key") != key {
						t.Error("Messages key and bearer differ")
					}
					if fixture.anthropicVersion && req.Header.Get("Anthropic-Version") == "" {
						t.Error("Messages version missing")
					}
					if entry.Provider == accounts.ProviderGrok {
						want := ""
						if mode == accounts.AuthModeOAuth {
							want = "xai-grok-cli"
						}
						if req.Header.Get("X-XAI-Token-Auth") != want {
							t.Error("Grok credential mode headers disagree with selected credential")
						}
					}
					body, err := io.ReadAll(req.Body)
					if err != nil {
						t.Error(err)
					}
					_ = req.Body.Close()
					if !strings.Contains(string(body), "Reply OK.") {
						t.Error("replay lost caller message")
					}
					status, response := 200, wire.success
					if key == primary.Token {
						status, response = wire.failureStatus, wire.failure
					} else if key != secondary.Token {
						t.Errorf("unselected credential %q reached backend", key)
						status, response = 401, `{"error":{"code":"invalid_api_key"}}`
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}, "X-Request-ID": []string{fmt.Sprint("req_", key)}}, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
				})
				ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{primary, secondary}, &http.Client{Transport: transport})
				server := Server{Accounts: []accounts.Account{primary, secondary}, AccountRef: ref, Sessions: sessions, SchedulerRef: scheduler, Transport: transport, MaxBodyBytes: 4096}
				if fieldName, known := upstreamFields[entry.Provider]; known {
					if entry.Provider == accounts.ProviderGrok && mode == accounts.AuthModeOAuth {
						fieldName = "GrokSubscriptionUpstream"
					}
					upstream, err := url.Parse(entry.DefaultUpstream)
					if err != nil {
						t.Fatal(err)
					}
					field := reflect.ValueOf(&server).Elem().FieldByName(fieldName)
					if !field.IsValid() || field.Type() != reflect.TypeOf((*url.URL)(nil)) {
						t.Fatalf("fixture upstream field%s is missing", fieldName)
					}
					field.Set(reflect.ValueOf(upstream))
				} else if entry.Provider != accounts.Provider("contract-declared") {
					t.Fatalf("backend%s has no explicit upstream fixture wiring", entry.Provider)
				}
				handler := server.Handler()
				post := func() {
					req := httptest.NewRequest("POST", fixture.path, strings.NewReader(wire.request))
					req.Header.Set("X-Subrouter-Session", "registry-contract")
					req.Header.Set("X-Api-Key", "gateway-client-key")
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != 200 || rec.Body.String() != wire.success {
						t.Fatalf("status=%d body=%s attempts=%v", rec.Code, rec.Body.String(), attempts)
					}
				}
				post()
				if !reflect.DeepEqual(attempts, []string{primary.Token, secondary.Token}) {
					t.Fatalf("physical account sequence=%v", attempts)
				}
				assignment, found := sessions.Get(string(entry.Provider), "registry-contract")
				if !found || assignment.AccountID != secondary.ID {
					t.Fatalf("successful replacement assignment=%+v", assignment)
				}
				post()
				if !reflect.DeepEqual(attempts, []string{primary.Token, secondary.Token, secondary.Token}) {
					t.Fatalf("follow-up revisited spent key: %v", attempts)
				}
			})
		}
	}
}
