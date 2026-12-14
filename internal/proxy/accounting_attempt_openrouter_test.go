package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
)

func TestAccountingOpenRouterReportedCredits(t *testing.T) {
	const chat = "https://openrouter.ai/api/v1/chat/completions"
	const responses = "https://openrouter.ai/api/v1/responses"
	chatBody := func(cost string) string {
		return `{"object":"chat.completion","usage":{"prompt_tokens":5,"completion_tokens":2,"cost":` + cost + `}}`
	}
	for _, tc := range []struct {
		name, upstream, replyURL, contentType, body, amount string
	}{
		{name: "exact decimal", upstream: chat, body: chatBody("0.000000001234567890123456789"), amount: "0.000000001234567890123456789"},
		{name: "zero without tokens", upstream: chat, body: `{"usage":{"cost":0}}`, amount: "0"},
		{
			name: "stream terminal", upstream: responses, contentType: "text/event-stream",
			body:   "data: " + `{"type":"response.incomplete","response":{"usage":{"input_tokens":5,"output_tokens":2,"cost":1.20e-6}}}` + "\n\n",
			amount: "0.00000120",
		},
		{name: "custom host", upstream: "https://openrouter.ai.example/api/v1/chat/completions", body: chatBody("1")},
		{name: "unconfirmed response origin", upstream: chat, replyURL: "https://other.example/api/v1/chat/completions", body: chatBody("1")},
		{name: "insecure origin", upstream: "http://openrouter.ai/api/v1/chat/completions", body: chatBody("1")},
		{name: "negative", upstream: chat, body: chatBody("-1")},
		{name: "string", upstream: chat, body: chatBody(`"1"`)},
		{name: "object", upstream: chat, body: chatBody(`{"value":1}`)},
		{name: "unbounded exponent", upstream: chat, body: chatBody("1e99999999")},
		{
			name: "nested tool data", upstream: chat,
			body: `{"choices":[{"message":{"tool_calls":[{"usage":{"cost":1}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		},
		{
			name: "truncated nested echo", upstream: responses,
			body: `{"response":{"usage":{"input_tokens":5,"output_tokens":2,"cost":1},"echo":"` +
				strings.Repeat("x", tokenUsageWholeLineBytes) + `"},"usage":{"input_tokens":5,"output_tokens":2}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal, err := accounting.OpenJournal(t.TempDir(), accounting.JournalOptions{})
			if err != nil {
				t.Fatal(err)
			}
			account := accounts.Account{ID: "fixture", Provider: accounts.ProviderOpenRouter, AuthMode: accounts.AuthModeAPIKey}
			server := Server{Accounting: accounting.NewRecorder(journal), v2IDs: newV2Identities("")}
			t.Cleanup(func() { _ = server.Accounting.Close() })
			req := httptest.NewRequest(http.MethodPost, tc.upstream, http.NoBody)
			ctx := withAccountingRequest(req.Context(), server.newAccountingRequest(req, "fixture-request", "openai-completions", "vendor/test"))
			req = req.WithContext(ctx)
			response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header)}
			contentType := tc.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			response.Header.Set("Content-Type", contentType)
			if tc.replyURL != "" {
				response.Request = httptest.NewRequest(http.MethodPost, tc.replyURL, http.NoBody)
			}
			attempt := upstreamAttempt{server: &server}
			started := time.Now()
			event := startAccountingAttempt(ctx, account, "vendor/test")
			attempt.observeAccountingResponse(req, account, event, started, response, nil)
			body, err := io.ReadAll(response.Body)
			if err != nil || string(body) != tc.body {
				t.Fatal("accounting changed the upstream response")
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if err := server.Accounting.Close(); err != nil {
				t.Fatal(err)
			}
			page, err := journal.Replay(t.Context(), accounting.ReplayQuery{PoolID: "default"})
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Data) != 3 || page.Data[2].Type != "attempt.finished" {
				t.Fatalf("expected one attempt to finish, got %d records", len(page.Data))
			}
			finish := page.Data[2]
			if tc.name != "zero without tokens" && (finish.Usage == nil || int64Value(finish.Usage.Input) != 5 || int64Value(finish.Usage.Output) != 2) {
				t.Fatal("cost capture changed token interpretation")
			}
			cost := finish.Cost
			if tc.amount == "" {
				if cost == nil || cost.Kind != "unknown" || len(cost.Debits) != 0 {
					t.Fatal("unverified credit amount was exported")
				}
				return
			}
			debit := accounting.Debit{WindowID: "credits", Unit: "credit", Source: "openrouter_usage", Amount: tc.amount}
			if cost == nil || cost.Kind != "measured" || len(cost.Debits) != 1 || cost.Debits[0] != debit {
				t.Fatalf("reported credit debit = %#v, want %#v", cost, debit)
			}
		})
	}
}
