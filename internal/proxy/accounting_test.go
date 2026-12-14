package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestAccountingPermissions(t *testing.T) {
	j, err := accounting.OpenJournal(t.TempDir(), accounting.JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec := accounting.NewRecorder(j)
	t.Cleanup(func() {
		if err := rec.Close(); err != nil {
			t.Error(err)
		}
	})
	registry := tenant.NewRegistry(t.TempDir())
	pool, _, err := registry.Create("pool")
	if err != nil {
		t.Fatal(err)
	}
	s := Server{AdminToken: "operator", MetricsToken: "scrape", AccountingExportToken: "export", LocalProxyToken: "pool", Accounting: rec, AccountingTenants: registry}
	const feed = "/api/v2/usage/events"
	const metrics = "/api/v2/diagnostics/metrics"
	get := func(handler http.Handler, path, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
		return w
	}
	h := s.Handler()
	get(h, feed, "", 401)
	get(h, feed, "pool", 403)
	get(h, feed, "scrape", 403)
	get(h, metrics, "export", 403)
	get(h, "/api/v2/models", "scrape", 403)
	get(h, "/_subrouter/accounts", "export", 403)
	get(h, feed+"?pool_id=tenant/"+pool.ID, "export", 403)
	get(h, feed+"?pool_id=tenant/"+pool.ID, "operator", 200)
	get(h, feed, "export", 200)
	var page accountingFeedPage
	if err := json.Unmarshal(get(h, feed, "operator", 200).Body.Bytes(), &page); err != nil || page.NextCursor == nil {
		t.Fatal("operator tail unavailable")
	}
	get(h, feed+"?cursor="+*page.NextCursor, "export", 403)
	body := get(h, metrics, "scrape", 200).Body.String()
	if !strings.Contains(body, "subrouter_accounting_queued") || strings.Contains(body, "subrouter_placements_total") {
		t.Fatal("unexpected scrape scope")
	}
	if !strings.Contains(get(h, metrics, "operator", 200).Body.String(), "subrouter_placements_total") {
		t.Fatal("operator placement counters unavailable")
	}
	s.Accounting = nil
	get(s.Handler(), feed, "export", 503)
	get(s.Handler(), metrics, "scrape", 503)
}

func TestAccountingNativeReplyJoinsCountsAndDrainingWorker(t *testing.T) {
	dir := t.TempDir()
	open := func() *accounting.Recorder {
		j, err := accounting.OpenJournal(dir, accounting.JournalOptions{})
		if err != nil {
			t.Fatal(err)
		}
		rec := accounting.NewRecorder(j)
		t.Cleanup(func() {
			if err := rec.Close(); err != nil {
				t.Error(err)
			}
		})
		return rec
	}
	old, active := open(), open()
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models":           jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/kimi/v1/chat/completions": jsonHandler(`{"id":"chat-fixture","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`),
	})
	s := Server{Accounting: old, TokenUsage: NewTokenUsageRecorder(""), Sessions: newSessionStore(t), KimiUpstream: up.url(t, "/kimi"), MaxBodyBytes: 4096, Accounts: []accounts.Account{{ID: "private-name", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fixture"}}}
	req := httptest.NewRequest("POST", "/api/v2/c/openai/chat/completions", strings.NewReader(`{"model":"k3","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Session", "one:31")
	req.Header.Set("Traceparent", "00-0123456789abcdef0123456789abcdef-0102030405060708-01")
	req.Header.Set("X-Client-Request-ID", "client-raw-id")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("chat returned %d", w.Code)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	page, err := active.Journal.Replay(t.Context(), accounting.ReplayQuery{PoolID: "default"})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, e := range page.Data {
		counts[e.Type]++
		if e.RequestID == "" || e.RequestID != w.Header().Get("X-Subrouter-Request-ID") ||
			e.SessionRef != active.Reference("default", "session", "one:31") || e.ClientRequestRef != active.Reference("default", "client_request", "client-raw-id") ||
			e.ParentSpanID != "0102030405060708" || e.RequestedModel != "k3" {
			t.Fatalf("correlation failed for %s", e.Type)
		}
		if e.Type == "attempt.finished" && e.ProviderResponseRef != active.Reference("default", "provider_response", "chat-fixture") {
			t.Fatal("missing response ID correlation")
		}
		if e.Type == "call.counted" && (e.AccountID != w.Header().Get("X-Subrouter-Account-ID") || e.AttemptID == "" || e.MissingUsage) {
			t.Fatal("call does not match final receipt")
		}
	}
	for _, kind := range []string{"request.started", "request.finished", "attempt.started", "attempt.finished", "call.counted"} {
		if counts[kind] != 1 {
			t.Errorf("%s = %d", kind, counts[kind])
		}
	}
	rows, err := s.TokenUsage.Rows(time.Time{})
	if err != nil || len(rows) != 1 || rows[0].Requests != int64(counts["call.counted"]) {
		t.Fatal("count differs from ledger")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var out strings.Builder
		active.WritePrometheus(&out)
		if strings.Contains(out.String(), `subrouter_accounting_counted_calls_total{provider="kimi"} 1`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("draining worker count missing from metrics")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type brokenAccountingFlush struct{ *httptest.ResponseRecorder }

func (brokenAccountingFlush) FlushError() error { return errors.New("disconnected") }

func TestAccountingFlushFailureMarksInterrupted(t *testing.T) {
	j, err := accounting.OpenJournal(t.TempDir(), accounting.JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rec := accounting.NewRecorder(j)
	s := Server{Accounting: rec}
	w, _, end := s.beginAccountingHTTP(brokenAccountingFlush{httptest.NewRecorder()}, httptest.NewRequest("POST", "/v1/messages", nil), "")
	if http.NewResponseController(w).Flush() == nil {
		t.Fatal("missing flush failure")
	}
	end()
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	page, err := j.Replay(t.Context(), accounting.ReplayQuery{PoolID: "default"})
	if err != nil || len(page.Data) != 2 || page.Data[1].Outcome != "interrupted" {
		t.Fatal("client disconnect was not reported")
	}
}
