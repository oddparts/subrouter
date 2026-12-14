package accounting

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/account"
)

type metricFamily int

const (
	requestsStarted metricFamily = iota
	requestsFinished
	requestLatency
	firstByteLatency
	attemptsStarted
	attemptsFinished
	attemptLatency
	retries
	countedCalls
	missingUsage
	tokens
	spend
	unknownDebits
	quotaObservations
	quotaUnknownObservations
	quotaAge
	quotaHeadroom
	quotaEvictions
	corrections
)

var metricDefinitions = [...]struct {
	name   string
	help   string
	kind   string
	labels []string
}{
	requestsStarted:          {"requests_started_total", "Inference requests started.", "counter", []string{"protocol"}},
	requestsFinished:         {"requests_finished_total", "Inference requests finished, by outcome.", "counter", []string{"protocol", "outcome"}},
	requestLatency:           {"request_duration_seconds", "Inference request duration.", "histogram", []string{"protocol"}},
	firstByteLatency:         {"first_byte_seconds", "Time to the first response byte on inference requests with a known first byte.", "histogram", []string{"protocol"}},
	attemptsStarted:          {"attempts_started_total", "Upstream attempts dispatched.", "counter", []string{"provider"}},
	attemptsFinished:         {"attempts_finished_total", "Upstream attempts completed, by outcome.", "counter", []string{"provider", "outcome"}},
	attemptLatency:           {"attempt_duration_seconds", "Upstream attempt duration.", "histogram", []string{"provider"}},
	retries:                  {"retries_total", "Upstream attempts after the first attempt, by reason.", "counter", []string{"provider", "reason"}},
	countedCalls:             {"counted_calls_total", "Calls counted by the token usage ledger.", "counter", []string{"provider"}},
	missingUsage:             {"counted_calls_missing_usage_total", "Counted calls missing provider usage.", "counter", []string{"provider"}},
	tokens:                   {"tokens_total", "Reported tokens on completed attempts, by mutually exclusive component.", "counter", []string{"provider", "component"}},
	spend:                    {"spend_total", "Positive monetary debits on completed attempts, by basis and currency.", "counter", []string{"provider", "basis", "currency"}},
	unknownDebits:            {"unknown_debits_total", "Completed attempts with unknown debit evidence.", "counter", []string{"provider"}},
	quotaObservations:        {"quota_observations_total", "Quota observations, by retrieval status.", "counter", []string{"provider", "window", "status"}},
	quotaUnknownObservations: {"quota_unknown_observations_total", "Quota observations without usable headroom.", "counter", []string{"provider", "window"}},
	quotaAge:                 {"quota_observation_age_seconds", "Age of the oldest retained quota measurement by provider and window.", "gauge", []string{"provider", "window"}},
	quotaHeadroom:            {"quota_headroom_ratio", "Minimum headroom among retained fresh quota observations by provider and window.", "gauge", []string{"provider", "window"}},
	quotaEvictions:           {"quota_observation_evictions_total", "Quota observations evicted from the bounded headroom and age cache.", "counter", nil},
	corrections:              {"corrections_total", "Accounting correction events observed.", "counter", nil},
}

var latencyBounds = [...]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

type metricKey struct {
	family metricFamily
	values [3]string
}

func series(family metricFamily, first, second, third string) metricKey {
	return metricKey{family: family, values: [3]string{first, second, third}}
}

type metricSample struct {
	count   uint64
	value   float64
	buckets [len(latencyBounds)]uint64
}

// Metrics records operational telemetry independently of accounting persistence.
type Metrics struct {
	mu      sync.Mutex
	samples map[metricKey]*metricSample
	quota   quotaMetrics
}

func NewMetrics() *Metrics {
	return &Metrics{samples: make(map[metricKey]*metricSample)}
}

func (m *Metrics) sample(key metricKey) *metricSample {
	sample := m.samples[key]
	if sample == nil {
		sample = &metricSample{}
		m.samples[key] = sample
	}
	return sample
}

func boundedLabel(value string, allowed ...string) string {
	for _, label := range allowed {
		if value == label {
			return label
		}
	}
	if value == "" {
		return "unknown"
	}
	return "other"
}

func metricsProvider(value string) string {
	return boundedLabel(value,
		string(account.ProviderClaude), string(account.ProviderCodex), string(account.ProviderGemini),
		string(account.ProviderKimi), string(account.ProviderZAI), string(account.ProviderAntigravity),
		string(account.ProviderOpenRouter), string(account.ProviderDeepSeek), string(account.ProviderTogether),
		string(account.ProviderFireworks), string(account.ProviderOpenCodeZen), string(account.ProviderGrok),
		string(account.ProviderQwen), string(account.ProviderQwenOAuth), string(account.ProviderQwenToken), string(account.ProviderQwenAnthropic))
}

func (m *Metrics) Observe(event Event) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	provider := metricsProvider(event.Provider)
	protocol := boundedLabel(event.Protocol, "anthropic-messages", "openai-completions", "openai-responses", "google-generative-ai", "websocket")
	outcome := boundedLabel(event.Outcome, "success", "error", "cancelled", "interrupted", "rejected", "unknown")
	switch event.Type {
	case "request.started":
		m.count(series(requestsStarted, protocol, "", ""), 1)
	case "request.finished":
		m.count(series(requestsFinished, protocol, outcome, ""), 1)
		m.duration(series(requestLatency, protocol, "", ""), event.DurationMS)
		m.duration(series(firstByteLatency, protocol, "", ""), event.TTFBMS)
	case "attempt.started":
		m.count(series(attemptsStarted, provider, "", ""), 1)
		if event.Attempt > 1 {
			reason := boundedLabel(event.Reason, "usage_limit", "quota", "auth", "capacity", "model", "timeout", "overload", "upstream", "transport", "context", "stream", "retry", "failover")
			m.count(series(retries, provider, reason, ""), 1)
		}
	case "attempt.finished":
		m.count(series(attemptsFinished, provider, outcome, ""), 1)
		m.duration(series(attemptLatency, provider, "", ""), event.DurationMS)
		m.observeTokens(provider, event.Usage)
		m.observeCost(provider, event.Cost)
	case "call.counted":
		m.count(series(countedCalls, provider, "", ""), 1)
		if event.MissingUsage {
			m.count(series(missingUsage, provider, "", ""), 1)
		}
	case "quota.observed":
		m.observeQuota(provider, event)
	case "accounting.corrected":
		m.count(series(corrections, "", "", ""), 1)
	}
}

func (m *Metrics) count(key metricKey, n uint64) {
	m.sample(key).count += n
}

func (m *Metrics) duration(key metricKey, milliseconds *int64) {
	if milliseconds == nil || *milliseconds < 0 {
		return
	}
	sample := m.sample(key)
	seconds := float64(*milliseconds) / 1000
	sample.count++
	sample.value += seconds
	for i, bound := range latencyBounds {
		if seconds <= bound {
			sample.buckets[i]++
			break
		}
	}
}

func (m *Metrics) tokenComponents(provider string, total *int64, rest string, first *int64, firstName string, second *int64, secondName string) {
	var a, b uint64
	if first != nil && *first >= 0 {
		a = uint64(*first)
	}
	if second != nil && *second >= 0 {
		b = uint64(*second)
	}
	if total != nil {
		if *total < 0 || a+b > uint64(*total) {
			return
		}
		m.count(series(tokens, provider, rest, ""), uint64(*total)-a-b)
	}
	if first != nil && *first >= 0 {
		m.count(series(tokens, provider, firstName, ""), a)
	}
	if second != nil && *second >= 0 {
		m.count(series(tokens, provider, secondName, ""), b)
	}
}

func (m *Metrics) observeTokens(provider string, usage *Usage) {
	if usage == nil {
		return
	}
	inputRemainder, outputRemainder := "input_other", "output_other"
	if usage.Cached == nil || usage.CacheWrite == nil {
		inputRemainder = "input_unclassified"
	}
	if usage.Reasoning == nil {
		outputRemainder = "output_unclassified"
	}
	cacheWrite := usage.CacheWrite
	if cacheWrite == nil {
		// The producer sets the aggregate when both lifetimes are known.
		cacheWrite = usage.CacheWrite5m
		if cacheWrite == nil {
			cacheWrite = usage.CacheWrite1h
		}
	}
	m.tokenComponents(provider, usage.Input, inputRemainder, usage.Cached, "cache_read", cacheWrite, "cache_write")
	m.tokenComponents(provider, usage.Output, outputRemainder, usage.Reasoning, "reasoning", nil, "")
}

func (m *Metrics) observeCost(provider string, cost *Cost) {
	if cost == nil || cost.Kind == "" || cost.Kind == "unknown" {
		m.count(series(unknownDebits, provider, "", ""), 1)
		return
	}
	basis := boundedLabel(cost.Kind, "measured", "estimated")
	if basis == "other" {
		return
	}
	for _, debit := range cost.Debits {
		currency := boundedLabel(debit.Unit, "usd", "eur", "gbp", "cad", "jpy", "cny", "aud", "inr")
		if currency == "other" || currency == "unknown" {
			continue
		}
		amount, err := strconv.ParseFloat(debit.Amount, 64)
		if err != nil || !(amount > 0) || math.IsInf(amount, 0) {
			continue
		}
		m.sample(series(spend, provider, basis, currency)).value += amount
	}
}

type metricPoint struct {
	key    metricKey
	sample metricSample
}

func (m *Metrics) snapshot() []metricPoint {
	m.mu.Lock()
	defer m.mu.Unlock()
	points := make([]metricPoint, 0, len(m.samples))
	for key, sample := range m.samples {
		points = append(points, metricPoint{key: key, sample: *sample})
	}
	return m.quota.snapshot(points, time.Now())
}

func (m *Metrics) WritePrometheus(w io.Writer) {
	if m == nil {
		return
	}
	points := m.snapshot()
	slices.SortFunc(points, func(a, b metricPoint) int {
		if n := cmp.Compare(a.key.family, b.key.family); n != 0 {
			return n
		}
		return slices.Compare(a.key.values[:], b.key.values[:])
	})
	var out strings.Builder
	previous := metricFamily(-1)
	for _, point := range points {
		definition := metricDefinitions[point.key.family]
		name := "subrouter_accounting_" + definition.name
		if point.key.family != previous {
			fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s %s\n", name, definition.help, name, definition.kind)
			previous = point.key.family
		}
		labels := make([]string, len(definition.labels))
		for i, key := range definition.labels {
			labels[i] = fmt.Sprintf("%s=%q", key, point.key.values[i])
		}
		labelText := labelSet(labels)
		sample := point.sample
		switch definition.kind {
		case "histogram":
			var cumulative uint64
			bucketLabels := strings.Join(labels, ",")
			for i, bound := range latencyBounds {
				cumulative += sample.buckets[i]
				fmt.Fprintf(&out, "%s_bucket{%s,le=\"%g\"} %d\n", name, bucketLabels, bound, cumulative)
			}
			fmt.Fprintf(&out, "%s_bucket{%s,le=\"+Inf\"} %d\n", name, bucketLabels, sample.count)
			fmt.Fprintf(&out, "%s_sum%s %g\n%s_count%s %d\n", name, labelText, sample.value, name, labelText, sample.count)
		case "gauge":
			fmt.Fprintf(&out, "%s%s %g\n", name, labelText, sample.value)
		case "counter":
			if point.key.family == spend {
				fmt.Fprintf(&out, "%s%s %g\n", name, labelText, sample.value)
			} else {
				fmt.Fprintf(&out, "%s%s %d\n", name, labelText, sample.count)
			}
		}
	}
	_, _ = io.WriteString(w, out.String())
}

func labelSet(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	return "{" + strings.Join(labels, ",") + "}"
}
