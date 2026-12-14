package accounting

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMetricsPrometheus(t *testing.T) {
	m := NewMetrics()
	var observations sync.WaitGroup
	for range 10 {
		observations.Go(func() {
			m.Observe(Event{Type: "request.started", Protocol: "anthropic-messages"})
			m.Observe(Event{Type: "request.finished", Protocol: "anthropic-messages", Outcome: "success", DurationMS: new(int64(250)), TTFBMS: new(int64(20))})
		})
	}
	m.Observe(Event{Type: "attempt.started", Provider: "claude", Attempt: 2, Reason: "capacity"})
	m.Observe(Event{Type: "attempt.started", Provider: "unlisted-private-provider", Attempt: 2, Reason: "unlisted-private-reason"})
	m.Observe(Event{Type: "request.finished", Protocol: "unlisted-private-protocol", Outcome: "unlisted-private-outcome"})
	m.Observe(Event{Type: "attempt.finished", Provider: "claude", Outcome: "error", DurationMS: new(int64(5)),
		Usage: &Usage{Input: new(int64(120)), Cached: new(int64(70)), CacheWrite: new(int64(30)), Output: new(int64(20)), Reasoning: new(int64(5))},
		Cost:  &Cost{Kind: "measured", Debits: []Debit{{Unit: "usd", Amount: "0.3"}}}})
	m.Observe(Event{Type: "attempt.finished", Provider: "claude", Outcome: "success", Cost: &Cost{Kind: "estimated", Debits: []Debit{
		{Unit: "usd", Amount: "0.2"}, {Unit: "credits", Amount: "0.5"}, {Unit: "usd", Amount: "-1"}, {Unit: "usd", Amount: "Inf"},
	}}})
	m.Observe(Event{Type: "attempt.finished", Provider: "claude", Outcome: "success"})
	m.Observe(Event{Type: "attempt.finished", Provider: "codex", Outcome: "success",
		Usage: &Usage{Input: new(int64(60)), Cached: new(int64(10)), Output: new(int64(30))}, Cost: &Cost{Kind: "no_charge"}})
	m.Observe(Event{Type: "call.counted", Provider: "claude", MissingUsage: true,
		Usage: &Usage{Input: new(int64(120))}, Cost: &Cost{Kind: "measured", Debits: []Debit{{Unit: "usd", Amount: "0.3"}}}})
	m.Observe(Event{Type: "accounting.corrected", Provider: "claude", Cost: &Cost{Kind: "measured", Debits: []Debit{{Unit: "usd", Amount: "0.3"}}}})
	var out strings.Builder
	m.WritePrometheus(&out)
	observations.Wait()
	out.Reset()
	m.WritePrometheus(&out)
	for _, line := range []string{
		`requests_started_total{protocol="anthropic-messages"} 10`,
		`requests_finished_total{protocol="anthropic-messages",outcome="success"} 10`,
		`requests_finished_total{protocol="other",outcome="other"} 1`,
		`request_duration_seconds_bucket{protocol="anthropic-messages",le="0.1"} 0`,
		`request_duration_seconds_bucket{protocol="anthropic-messages",le="0.25"} 10`,
		`request_duration_seconds_sum{protocol="anthropic-messages"} 2.5`,
		`first_byte_seconds_count{protocol="anthropic-messages"} 10`,
		`attempt_duration_seconds_count{provider="claude"} 1`,
		`attempts_started_total{provider="claude"} 1`,
		`attempts_finished_total{provider="claude",outcome="error"} 1`,
		`retries_total{provider="claude",reason="capacity"} 1`,
		`retries_total{provider="other",reason="other"} 1`,
		`counted_calls_total{provider="claude"} 1`,
		`counted_calls_missing_usage_total{provider="claude"} 1`,
		`tokens_total{provider="claude",component="input_other"} 20`,
		`tokens_total{provider="claude",component="cache_read"} 70`,
		`tokens_total{provider="claude",component="cache_write"} 30`,
		`tokens_total{provider="claude",component="output_other"} 15`,
		`tokens_total{provider="claude",component="reasoning"} 5`,
		`tokens_total{provider="codex",component="cache_read"} 10`,
		`tokens_total{provider="codex",component="input_unclassified"} 50`,
		`tokens_total{provider="codex",component="output_unclassified"} 30`,
		`spend_total{provider="claude",basis="measured",currency="usd"} 0.3`,
		`spend_total{provider="claude",basis="estimated",currency="usd"} 0.2`,
		`unknown_debits_total{provider="claude"} 1`,
		`corrections_total 1`,
	} {
		if !strings.Contains("\n"+out.String(), "\nsubrouter_accounting_"+line+"\n") {
			t.Errorf("missing metric %s\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), "credits") || strings.Contains(out.String(), "unlisted-private-") {
		t.Error("unlisted dimensions escaped into the metrics")
	}
}

func TestMetricsQuotaBoundAndFreshness(t *testing.T) {
	m := NewMetrics()
	now := time.Now()
	old := now.Add(-time.Hour)
	reset := now.Add(time.Hour)
	observe := func(id string, percentage float64, state string, at time.Time, resetAt *time.Time) {
		m.Observe(Event{Type: "quota.observed", PoolID: "private-pool", AccountID: id, Provider: "claude", ObservedAt: at, Quota: &Quota{
			WindowID: "private-window", Seconds: 5 * 60 * 60, RemainingPercent: &percentage, State: state, MeasuredAt: &at, ResetAt: resetAt,
		}})
	}
	observe("private-account-low", 10, "fresh", now, &reset)
	observe("private-account-high", 70, "fresh", now, &reset)
	assertGauge := func(family metricFamily, want float64) {
		t.Helper()
		for _, point := range m.snapshot() {
			if point.key.family == family {
				if point.sample.value != want {
					t.Errorf("%s = %v, want %v", metricDefinitions[family].name, point.sample.value, want)
				}
				return
			}
		}
		t.Errorf("missing %s", metricDefinitions[family].name)
	}
	assertGauge(quotaHeadroom, 0.1)
	observe("private-account-low", 10, "stale", now.Add(time.Second), &reset)
	observe("private-account-low", 10, "fresh", now, &reset)
	observe("private-account-expired", 0, "fresh", now, &old)
	observe("private-account-unavailable", 0, "fresh", now, &reset)
	m.Observe(Event{Type: "quota.observed", AccountID: "private-account-unavailable", PoolID: "private-pool", Provider: "claude",
		ObservedAt: now.Add(time.Second), Quota: &Quota{State: "unavailable"}})
	assertGauge(quotaHeadroom, 0.7)
	for i := range quotaMetricLimit {
		observe("private-account-"+strconv.Itoa(i), 50, "fresh", now, &reset)
	}
	if got := len(m.quota.entries); got != quotaMetricLimit {
		t.Fatalf("quota entries = %d, want %d", got, quotaMetricLimit)
	}
	assertGauge(quotaHeadroom, 0.5)
	var out strings.Builder
	m.WritePrometheus(&out)
	for _, line := range []string{
		`quota_observation_evictions_total 5`,
		`quota_unknown_observations_total{provider="claude",window="short"} 1`,
		`quota_observation_age_seconds{provider="claude",window="short"} `,
	} {
		if !strings.Contains(out.String(), "subrouter_accounting_"+line) {
			t.Errorf("missing metric %s\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), "private-") {
		t.Fatal("private identity escaped into the metrics")
	}
}

func BenchmarkMetricsUniqueSessions(b *testing.B) {
	m := NewMetrics()
	event := Event{Type: "request.finished", Outcome: "success", Protocol: "anthropic-messages", DurationMS: new(int64(100)), TTFBMS: new(int64(50))}
	for i := 0; b.Loop(); i++ {
		event.SessionRef = "session-" + strconv.Itoa(i)
		m.Observe(event)
	}
	samples := m.snapshot()
	if len(samples) != 3 {
		b.Fatalf("%d samples, want 3", len(samples))
	}
	var out strings.Builder
	m.WritePrometheus(&out)
	seriesCount := 0
	for line := range strings.SplitSeq(out.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			seriesCount++
		}
	}
	if want := 1 + 2*(len(latencyBounds)+3); seriesCount != want || strings.Contains(out.String(), "session-") {
		b.Fatalf("%d exported series, want %d", seriesCount, want)
	}
	b.ReportMetric(float64(seriesCount), "series")
}
