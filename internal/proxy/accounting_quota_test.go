package proxy

import (
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestQuotaEventsPreserveObservationStateAndZeroValues(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	zero := float64(0)
	total := float64(25)
	row := AccountUsageStatus{
		AccountStatus: AccountStatus{Provider: accounts.ProviderCodex},
		UsageObservation: &accounts.ObservationMeta{
			State: accounts.ObservationStale, Source: "codex_usage", ObservedAt: now,
		},
		Windows: []accounts.UsageWindow{{
			Name: "weekly", UsedPercent: 100, Used: &total, Remaining: &zero, Limit: &total,
		}},
		Credits: &accounts.CreditsInfo{HasCredits: true, Balance: "0", Unit: "credit", Total: &total},
	}
	events := quotaEventsForStatus(row, "opaque-account", "pool")
	if len(events) != 2 {
		t.Fatalf("got %d events, want quota window and credit observation", len(events))
	}
	window := events[0].Quota
	if events[0].Type != "quota.observed" || window.State != accounts.ObservationStale || window.Source != "codex_usage" {
		t.Fatalf("stale observation metadata lost: %+v", events[0])
	}
	if window.Remaining == nil || *window.Remaining != 0 || window.RemainingPercent == nil || *window.RemainingPercent != 0 {
		t.Fatalf("zero remaining values lost: %+v", window)
	}
	credits := events[1].Quota
	if credits.Remaining == nil || *credits.Remaining != 0 || credits.Limit == nil || *credits.Limit != total || credits.Unit != "credit" {
		t.Fatalf("zero credit balance lost: %+v", credits)
	}
}

func TestQuotaEventsRetainUnknownStateAndSkipAbsentObservation(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	row := AccountUsageStatus{
		UsageObservation: &accounts.ObservationMeta{State: accounts.ObservationUnknown, ObservedAt: now},
		Windows:          []accounts.UsageWindow{{Name: "daily", UsedPercent: 0}},
	}
	events := quotaEventsForStatus(row, "account", "pool")
	if len(events) != 1 || events[0].Quota.State != accounts.ObservationUnknown {
		t.Fatalf("unknown observation not preserved: %+v", events)
	}
	row.UsageObservation.ObservedAt = time.Time{}
	if got := quotaEventsForStatus(row, "account", "pool"); len(got) != 0 {
		t.Fatalf("event emitted without an observed-at clock: %+v", got)
	}
	failedPoll := now.Add(time.Minute)
	row.Windows = nil
	row.UsageObservation = &accounts.ObservationMeta{State: accounts.ObservationUnknown, AttemptedAt: failedPoll}
	events = quotaEventsForStatus(row, "account", "pool")
	if len(events) != 1 || !events[0].ObservedAt.Equal(failedPoll) || events[0].Quota.WindowID != "" {
		t.Fatalf("failed poll did not produce an account-level unknown event: %+v", events)
	}
}

func TestQuotaEventsUseScoreObservationClock(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	row := AccountUsageStatus{
		AccountStatus: AccountStatus{Provider: accounts.ProviderCodex},
		UsageFresh:    true, QuotaUsageKnown: true, UsageFetchedAt: at,
		Windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: 20}},
	}
	events := quotaEventsForStatus(row, "account", "pool")
	if len(events) != 1 || !events[0].ObservedAt.Equal(at) || events[0].Quota.State != accounts.ObservationFresh {
		t.Fatalf("score observation clock was not recorded: %+v", events)
	}
}

func TestStaleQuotaEventKeepsMeasurementAndPollTimes(t *testing.T) {
	measured := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	attempted := measured.Add(time.Minute)
	row := AccountUsageStatus{
		UsageObservation: &accounts.ObservationMeta{State: accounts.ObservationStale, ObservedAt: measured, AttemptedAt: attempted},
		Windows:          []accounts.UsageWindow{{Name: "daily", UsedPercent: 20}},
	}
	events := quotaEventsForStatus(row, "account", "pool")
	if len(events) != 1 || !events[0].ObservedAt.Equal(attempted) {
		t.Fatalf("stale poll timestamp lost: %+v", events)
	}
	if events[0].Quota.MeasuredAt == nil || !events[0].Quota.MeasuredAt.Equal(measured) {
		t.Fatalf("measurement timestamp lost: %+v", events[0].Quota)
	}
}

func TestQuotaAccountingDeduplicatesPerWindowAndObservationClock(t *testing.T) {
	c := &quotaAccounting{}
	first := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if !c.claimObservation("a\x00codex\x00weekly", first) {
		t.Fatal("first observation was rejected")
	}
	if c.claimObservation("a\x00codex\x00weekly", first) {
		t.Fatal("duplicate observation was accepted")
	}
	if c.claimObservation("a\x00codex\x00weekly", first.Add(-time.Second)) {
		t.Fatal("older observation was accepted")
	}
	if !c.claimObservation("a\x00codex\x00weekly", first.Add(time.Second)) {
		t.Fatal("new observation was rejected")
	}
}
