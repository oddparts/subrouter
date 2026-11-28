package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

const claudeCodeIdentityBody = `{"model":"claude-sonnet-5-5","max_tokens":20,"system":"You are Claude Code, Anthropic's official CLI for Claude.","messages":[{"role":"user","content":"Say ok"}]}`

func claudeCreditRefusalRequest(t *testing.T, apiKey, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	return req
}

// An explicit request-policy refusal is final and cannot prove a key's balance.
func TestClaudeRequestPolicyRefusalDoesNotPoisonCredentials(t *testing.T) {
	server := Server{Accounts: []accounts.Account{{ID: "claude:a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "tok-a"}, {ID: "claude:b", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "tok-b"}}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
	calls := 0
	const refusal = `{"error":{"type":"invalid_request_error","code":"request_policy_violation","message":"This request is not supported."}}`
	stub := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		calls++
		return &http.Response{StatusCode: 400, Header: http.Header{"Request-Id": []string{"req_policy"}}, Body: io.NopCloser(strings.NewReader(refusal))}
	}}
	transport := usageLimitRetryTransport{base: stub, server: &server, provider: accounts.ProviderClaude, agent: "claude", session: "policy", account: "claude:a", method: "POST", path: "/v1/messages", maxAttempts: 6, budget: newAttemptBudget(5)}
	response, err := transport.RoundTrip(claudeCreditRefusalRequest(t, "tok-a", claudeCodeIdentityBody))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if calls != 1 || response.StatusCode != 400 || string(body) != refusal || response.Header.Get("Request-Id") != "req_policy" {
		t.Fatalf("calls=%d response=%d %s", calls, response.StatusCode, body)
	}
	for _, id := range []string{"claude:a", "claude:b"} {
		if _, held := server.SchedulerRef.CreditExhaustedUntil(accounts.ProviderClaude, id, time.Now()); held {
			t.Errorf("request policy refusal poisoned %s", id)
		}
	}
}

func TestClaudeSystemIdentifiedMatchesOnlyAnExactFirstBlock(t *testing.T) {
	for _, tc := range []struct {
		system string
		want   bool
	}{
		{`"You are Claude Code, Anthropic's official CLI for Claude."`, true},
		{`[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Review."}]`, true},
		{`"You are a Claude agent, built on Anthropic's Claude Agent SDK."`, true},
		{`"You are Claude Code, Anthropic's official CLI for Claude.\n\nReview carefully."`, false},
		{`[{"type":"text","text":"Review."},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}]`, false},
		{`"You are a careful reviewer."`, false},
	} {
		if got := claudeSystemIdentified([]byte(`{"system":` + tc.system + `}`)); got != tc.want {
			t.Fatalf("system %s identified = %v, want %v", tc.system, got, tc.want)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Anthropic-Beta", "interleaved-thinking-2025-05-14, claude-code-20250219")
	if !claudeCodeIdentified(req) {
		t.Fatal("the claude-code beta header did not identify the request")
	}
}
