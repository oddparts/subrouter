package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReconcileExact72KFixture(t *testing.T) {
	events := make([]event, 0, 72000)
	links := clientLinks{Synthetic: true, Links: make([]clientLink, 0, 69000)}
	for i := 0; i < 72000; i++ {
		requestID := fmt.Sprintf("req-%d", i)
		event := fixtureCall(fmt.Sprintf("evt-%d", i), requestID, "pool-a", "key-a")
		if i < 1200 {
			event.MissingUsage = true
			event.Usage = nil
		}
		events = append(events, event)
		if i < 38000 {
			runID, parent := "main", ""
			if i < 8000 {
				runID = "main"
			} else if i < 28000 {
				runID, parent = "reviewer", "main"
			} else if i < 33000 {
				runID, parent = "search", "reviewer"
			} else if i < 38000 {
				runID, parent = "tests", "main"
			}
			links.Links = append(links.Links, clientLink{"src-a", "pool-a", "key-a", requestID, "ses-a", runID, parent})
		} else if i < 42000 {
			links.Links = append(links.Links, clientLink{"src-a", "pool-a", "key-a", requestID, "ses-a", "", ""})
		} else if i < 58000 {
			runID := "other-run"
			links.Links = append(links.Links, clientLink{"src-a", "pool-a", "key-a", requestID, "ses-other", runID, ""})
		} else if i < 69000 {
			links.Links = append(links.Links, clientLink{"src-a", "pool-a", "key-a", requestID, "ses-other", "", ""})
		}
	}
	r, err := reconcile(events, links, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 72000 || r.LinkedSessions != 69000 || r.NamedRun != 54000 || r.SessionOnly != 15000 || r.NoSession != 3000 || r.AggregateOnly != 0 || r.MissingUsage != 1200 {
		t.Fatalf("fixture did not reconcile: %+v", r)
	}
	find := func(id string) runReport {
		for _, row := range r.Runs {
			if row.RunID == id && row.Session == "ses-a" {
				return row
			}
		}
		t.Fatalf("missing run %q", id)
		return runReport{}
	}
	if got := find("main"); got.OwnCalls != 8000 || got.TreeCalls != 38000 {
		t.Fatalf("main totals = %+v", got)
	}
	if got := find("reviewer"); got.OwnCalls != 20000 || got.TreeCalls != 25000 {
		t.Fatalf("reviewer totals = %+v", got)
	}
	if got := find("search"); got.OwnCalls != 5000 || got.TreeCalls != 5000 {
		t.Fatalf("search totals = %+v", got)
	}
	if got := find("tests"); got.OwnCalls != 5000 || got.TreeCalls != 5000 {
		t.Fatalf("tests totals = %+v", got)
	}
}

func TestReconcileDeduplicatesScopedEventsAndRejectsUnmatchedLinks(t *testing.T) {
	e := fixtureCall("evt-1", "req-1", "pool-a", "key-a")
	duplicate := e
	otherPool := fixtureCall("evt-1", "req-1", "pool-b", "key-a")
	links := clientLinks{Synthetic: true, Links: []clientLink{
		{"src-a", "pool-a", "key-other", "req-1", "wrong-key-session", "run-a", ""},
		{"src-a", "pool-b", "key-a", "req-1", "pool-b-session", "run-b", ""},
	}}
	r, err := reconcile([]event{e, duplicate, otherPool}, links, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 2 || r.DuplicateEvents != 1 || r.NoSession != 1 || r.NamedRun != 1 || r.CrossPoolLinks != 1 {
		t.Fatalf("scoped dedup or links wrong: %+v", r)
	}
	if len(r.Runs) != 1 || r.Runs[0].PoolID != "pool-b" {
		t.Fatalf("cross-pool link applied: %+v", r.Runs)
	}
}

func TestDecodePageAndConflictingDuplicateAndGaps(t *testing.T) {
	e := fixtureCall("evt-1", "req-1", "pool-a", "key-a")
	changed := e
	changed.KeyID = "different"
	started := event{SchemaVersion: 1, ID: "evt-2", Type: "request.started", SourceID: "src-a", PoolID: "pool-a", RequestID: "req-open"}
	attempt := event{SchemaVersion: 1, ID: "evt-3", Type: "attempt.started", SourceID: "src-a", PoolID: "pool-a", AttemptID: "att-open"}
	unknown := event{SchemaVersion: 1, ID: "evt-4", Type: "future.event", SourceID: "src-a", PoolID: "pool-a"}
	page, err := json.Marshal(map[string]any{"data": []event{e, changed, started, attempt, unknown}, "complete": false, "gaps": []any{map[string]any{"reason": "retention"}}})
	if err != nil {
		t.Fatal(err)
	}
	events, gaps, complete, _, err := decodeEvents(page, 10)
	if err != nil {
		t.Fatal(err)
	}
	r, err := reconcile(events, clientLinks{Synthetic: true}, gaps, complete)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 1 || r.ConflictingEventIDs != 1 || len(r.Gaps) != 1 || r.Complete == nil || *r.Complete || r.UnfinishedRequests != 1 || r.UnfinishedAttempts != 1 || r.UnknownEvents["future.event"] != 1 {
		t.Fatalf("page metadata or conflict lost: %+v", r)
	}
}

func TestDecodeRejectsEventLimitAndUnmarkedLinks(t *testing.T) {
	line := `{"type":"request.started"}`
	if _, _, _, _, err := decodeEvents([]byte(strings.Join([]string{line, line}, "\n")), 1); err == nil {
		t.Fatal("accepted event input over limit")
	}
	if err := validateSyntheticLinks(clientLinks{Links: []clientLink{{RequestID: "fixture"}}}, 1); err == nil {
		t.Fatal("accepted links without synthetic marker")
	}
	if err := validateSyntheticLinks(clientLinks{Synthetic: true, Links: []clientLink{{RequestID: "fixture"}}}, 0); err == nil {
		t.Fatal("accepted too many synthetic links")
	}
}

func TestLedgerComparisonMatchesAndLabelsCountMismatches(t *testing.T) {
	hour := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	e := fixtureCall("evt-ledger", "req-ledger", "pool-a", "key-a")
	e.BucketStart, e.Provider, e.Model, e.AccountID = hour, "claude", "Claude-Sonnet", "acct_opaque"
	e.CountRule, e.MissingUsage, e.Usage = "token_usage.requests.v1", true, nil
	eventData, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var eventFields map[string]any
	if err := json.Unmarshal(eventData, &eventFields); err != nil {
		t.Fatal(err)
	}
	eventFields["future_event_field"] = "ignored-but-preserved"
	feedPage, err := json.Marshal(map[string]any{
		"data": []any{eventFields, eventFields}, "next_cursor": nil, "through": 44,
		"earliest_available_at": "2026-12-01T00:00:00Z", "as_of": "2026-12-14T12:00:00Z",
		"complete": true, "gaps": []any{}, "future_page_field": map[string]any{"v": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	ledger := makeLedgerPage(hour.Format(time.RFC3339), 1, 1, false, nil)
	result, err := analyze(strings.NewReader(string(feedPage)), clientLinks{Synthetic: true}, ledger, 1<<20, 10)
	if err != nil {
		t.Fatal(err)
	}
	if result.LedgerComparison == nil || result.LedgerComparison.Status != "matched" || result.LedgerComparison.BucketsCompared != 1 {
		t.Fatalf("expected matched closed-hour comparison: %+v", result.LedgerComparison)
	}
	if result.CountedCalls != 1 || result.DuplicateEvents != 1 {
		t.Fatalf("replayed event was counted more than once: %+v", result)
	}
	ledger = makeLedgerPage(hour.Format(time.RFC3339), 2, 0, false, nil)
	result, err = analyze(strings.NewReader(string(feedPage)), clientLinks{Synthetic: true}, ledger, 1<<20, 10)
	if err != nil {
		t.Fatal(err)
	}
	if result.LedgerComparison.Status != "mismatch" || result.LedgerComparison.MismatchCount != 1 || len(result.LedgerComparison.Mismatches) != 1 {
		t.Fatalf("count mismatch was not labeled: %+v", result.LedgerComparison)
	}
}

func TestLedgerComparisonIsInconclusiveForPartialCoverage(t *testing.T) {
	hour := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	e := fixtureCall("evt-ledger", "req-ledger", "pool-a", "key-a")
	e.BucketStart, e.Provider, e.Model, e.AccountID, e.CountRule = hour, "claude", "claude-sonnet", "acct_opaque", "token_usage.requests.v1"
	feedPage, _ := json.Marshal(map[string]any{"data": []event{e}, "next_cursor": "more", "complete": true, "gaps": []any{}})
	ledger := makeLedgerPage(hour.Format(time.RFC3339), 1, 0, true, nil)
	result, err := analyze(strings.NewReader(string(feedPage)), clientLinks{Synthetic: true}, ledger, 1<<20, 10)
	if err != nil {
		t.Fatal(err)
	}
	if result.LedgerComparison.Status != "inconclusive" || result.LedgerComparison.Reason == "" {
		t.Fatalf("partial/truncated inputs implied parity: %+v", result.LedgerComparison)
	}
}

func TestCountedEventUsesMissingUsageFlagWithoutUsageObject(t *testing.T) {
	e := event{SchemaVersion: 1, ID: "evt-no-usage-object", Type: "call.counted", SourceID: "src-a", PoolID: "pool-a", RequestID: "req-a", KeyID: "key-a", Provider: "claude", AccountID: "acct_opaque", Model: "claude-sonnet", CountRule: "token_usage.requests.v1", BucketStart: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	r, err := reconcile([]event{e}, clientLinks{Synthetic: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 1 || r.MissingUsage != 0 {
		t.Fatalf("missing usage inferred from absent payload: %+v", r)
	}
	e.MissingUsage = true
	r, err = reconcile([]event{e}, clientLinks{Synthetic: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 1 || r.MissingUsage != 1 {
		t.Fatalf("missing_usage flag was ignored: %+v", r)
	}
}

func TestServerSessionEvidenceWorksWithoutClientLinks(t *testing.T) {
	e := fixtureCall("evt-session", "req-session", "pool-a", "key-a")
	e.SessionRef, e.SessionSource = "ses_opaque", "explicit_header"
	r, err := reconcile([]event{e}, clientLinks{Synthetic: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.CountedCalls != 1 || r.SessionOnly != 1 || r.NoSession != 0 || len(r.Sessions) != 1 || r.Sessions[0].SessionRef != "ses_opaque" {
		t.Fatalf("server session evidence was ignored: %+v", r)
	}
}

func makeLedgerPage(hour string, requests, missing int64, partial bool, omitted []string) []byte {
	return mustJSON(map[string]any{
		"from": "2026-12-12T10:00:00Z", "to": "2026-12-12T11:00:00Z", "partial": partial,
		"coverage":    []any{map[string]any{"source": "token_ledger", "unit": "token", "resolution": "hour", "available": true, "omitted_dimensions": omitted}},
		"data":        []any{map[string]any{"hour": hour, "provider": "claude", "account_id": "acct_opaque", "model": "claude-sonnet", "requests": requests, "requests_without_usage": missing}},
		"next_cursor": nil, "future_ledger_page_field": "accepted",
	})
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func fixtureCall(id, request, pool, key string) event {
	zero := int64(0)
	return event{SchemaVersion: 1, ID: id, Type: "call.counted", SourceID: "src-a", PoolID: pool, KeyID: key, RequestID: request, Usage: &usage{Input: &zero}}
}
