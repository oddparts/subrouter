package proxy

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
)

func TestAccountingHTTPAttemptDebitFollowsRetry(t *testing.T) {
	const first, second = "claude:first", "claude:second"
	now := time.Now()
	server, sessions := claudeCreditServer(t, nil, map[string]claudeCreditKeyState{
		first: creditState(now.AddDate(0, 0, -1), 0), second: creditState(now.AddDate(0, 0, -1), 0),
	})
	if _, err := sessions.Put("claude", "test-session", first, ""); err != nil {
		t.Fatal(err)
	}
	journal, err := accounting.OpenJournal(t.TempDir(), accounting.JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	server.Accounting = accounting.NewRecorder(journal)
	t.Cleanup(func() { _ = server.Accounting.Close() })
	server.TokenUsage = NewTokenUsageRecorder("")
	server.v2IDs = newV2Identities("")
	server.ClaudeUpstream = mustParseURL(t, "https://upstream.test")
	successStream := "data: " + `{"type":"message_start","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":1000}}}` + "\n\n" +
		"data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":200}}` + "\n\n" +
		"data: " + `{"type":"message_stop"}` + "\n\n"
	hits := 0
	server.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits++
		defer req.Body.Close()
		if req.Header.Get("X-Api-Key") == "key-"+first {
			return &http.Response{
				StatusCode: 429,
				Header: http.Header{
					"Content-Type": {"application/json"}, "Request-Id": {"provider-first"},
					"Anthropic-Ratelimit-Unified-Status": {"rejected"},
				},
				Body: io.NopCloser(strings.NewReader(`{"type":"error","usage":{"input_tokens":1000,"output_tokens":100}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}, "Request-Id": {"provider-second"}},
			Body:       io.NopCloser(strings.NewReader(successStream)),
		}, nil
	})
	handler := server.Handler()
	send := func(account string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(claudeTestModelBody))
		req = req.WithContext(withRecoveryBudget(req.Context(), 2))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Subrouter-Agent", "claude")
		req.Header.Set("X-Subrouter-Session", "test-session")
		if account != "" {
			req.Header.Set("X-Subrouter-Account", account)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	rejected := send("missing-account")
	if rejected.Code < 400 || hits != 0 {
		t.Fatalf("pre-send rejection returned %d and sent %d attempts", rejected.Code, hits)
	}
	response := send("")
	if response.Code != 200 || hits != 2 || response.Body.String() != successStream {
		t.Fatalf("inference returned %d after %d sends", response.Code, hits)
	}
	if err := server.Accounting.Close(); err != nil {
		t.Fatal(err)
	}
	page, err := journal.Replay(context.Background(), accounting.ReplayQuery{PoolID: "default"})
	if err != nil {
		t.Fatal(err)
	}
	var starts, finishes []accounting.Event
	var counted, terminal accounting.Event
	for _, event := range page.Data {
		switch event.Type {
		case "attempt.started":
			starts = append(starts, event)
		case "attempt.finished":
			finishes = append(finishes, event)
		case "call.counted":
			counted = event
		case "request.finished":
			if event.RequestID == response.Header().Get("X-Subrouter-Request-ID") {
				terminal = event
			}
		}
	}
	if len(starts) != 2 || len(finishes) != 2 {
		t.Fatalf("attempts started %d, finished %d", len(starts), len(finishes))
	}
	for i, want := range []struct{ account, outcome, cost, providerRequest string }{
		{first, "error", "0.0045", "provider-first"},
		{second, "success", "0.006", "provider-second"},
	} {
		start, finish := starts[i], finishes[i]
		if start.AttemptID == "" || start.AttemptID != finish.AttemptID ||
			start.Attempt != i+1 || finish.RequestID != terminal.RequestID || finish.Outcome != want.outcome ||
			finish.Complete == nil || !*finish.Complete {
			t.Fatalf("attempt %d: start %#v, finish %#v", i, start, finish)
		}
		ref := server.Accounting.Reference("default", "provider_request", want.providerRequest)
		if finish.AccountID == "" || finish.AccountID == want.account || finish.ProviderRequestRef == "" || finish.ProviderRequestRef != ref ||
			finish.Cost == nil || len(finish.Cost.Debits) != 1 || finish.Cost.Debits[0].Amount != want.cost {
			t.Fatalf("attempt %d debit attribution: %#v", i, finish)
		}
	}
	if finishes[0].AccountID == finishes[1].AccountID || counted.AttemptID != finishes[1].AttemptID ||
		terminal.AttemptID != finishes[1].AttemptID || terminal.Counts != 1 {
		t.Fatalf("counted %#v, terminal %#v after two accounts", counted, terminal)
	}
	if err := server.claudeCosts.mutate(nil); err != nil {
		t.Fatal(err)
	}
	spend := server.claudeCosts.views(now)
	if spend[first].SpentUSD != 0 || math.Abs(spend[second].SpentUSD-0.006) > 1e-9 {
		t.Fatal("attempt estimates changed the legacy Claude grant meter")
	}
}

func TestAccountingAttemptStreamUsagePreservesPartialEvidence(t *testing.T) {
	var evidence accountingUsageEvidence
	scanner := newTokenUsageScanner("text/event-stream")
	scanner.acc.accounting = &evidence
	scanner.acc.trackCompletion = true
	scanner.Write([]byte("data: " + `{"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":20,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":10},"output_tokens":1}}}` + "\n\n"))
	scanner.Write([]byte("data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation_input_tokens":10,"output_tokens":5}}` + "\n\n"))
	scanner.Finish()
	usage := evidence.usage()
	if usage == nil || usage.Input == nil || *usage.Input != 130 ||
		usage.CacheWrite5m == nil || *usage.CacheWrite5m != 0 || usage.CacheWrite1h == nil || *usage.CacheWrite1h != 10 ||
		usage.Output == nil || *usage.Output != 5 || usage.Reasoning != nil {
		t.Fatalf("usage evidence = %+v", usage)
	}
	if scanner.terminal || evidence.terminal || evidence.failed {
		t.Fatal("partial stream reported a terminal event")
	}
	if debit := accountingClaudeListDebit("claude-sonnet-4-6", usage); debit == nil || debit.Amount != "0.000441" || debit.Confidence != "" {
		t.Fatalf("split lifetime debit = %#v", debit)
	}
	usage.CacheWrite5m, usage.CacheWrite1h = nil, nil
	if debit := accountingClaudeListDebit("claude-sonnet-4-6", usage); debit == nil || debit.Amount != "0.0004185" || debit.Confidence != "lower_bound" {
		t.Fatalf("debit with unknown cache lifetime = %#v", debit)
	}
	prefix := `{"object":"response","output":[{"arguments":{"model":"tool-value","text":"` +
		strings.Repeat("x", 2*tokenUsageLineKeepBytes) + `","usage":{"input_tokens":7}}}]`
	for _, suffix := range []string{`}`, `,"usage":{"input_tokens":3,"output_tokens":5}}`} {
		var long accountingUsageEvidence
		scan := newTokenUsageScannerWithLimit("application/json", tokenUsageLineKeepBytes)
		scan.acc.accounting = &long
		scan.Write([]byte(prefix + suffix))
		if _, _, ok := scan.Finish(); !ok {
			t.Fatal("fixture did not exercise truncated usage extraction")
		}
		if suffix == "}" && long.usage() != nil || suffix != "}" && int64Value(long.tokens.Input) != 3 || long.model != "" {
			t.Fatal("accounting picked up tool arguments or missed real usage")
		}
	}
}
