package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
)

const maxQuotaObservationsSeen = 4096

// quotaAccounting is installed once per AccountRef. Its observation cache is
// bounded and only guards repeated publication of the same provider reading.
type quotaAccounting struct {
	recorder *accounting.Recorder
	pool     string
	ids      *v2Identities

	mu   sync.Mutex
	seen map[string]time.Time
}

func (r *AccountRef) observeAccountingUsage(rows []AccountUsageStatus) {
	if r == nil {
		return
	}
	cfg := r.accounting.Load()
	if cfg == nil || cfg.recorder == nil || cfg.ids == nil || cfg.pool == "" {
		return
	}
	for _, row := range rows {
		meta := row.UsageObservation
		if row.UsageFetchedAt.IsZero() && (meta == nil || (meta.ObservedAt.IsZero() && meta.AttemptedAt.IsZero())) {
			continue
		}
		account := r.credentialSnapshot(row.Provider, row.ID)
		accountID, err := cfg.ids.id(account)
		if err != nil || accountID == "" {
			continue
		}
		for _, event := range quotaEventsForStatus(row, accountID, cfg.pool) {
			key := quotaObservationKey(event)
			if !cfg.claimObservation(key, event.ObservedAt) {
				continue
			}
			if !cfg.recorder.Record(event) {
				cfg.releaseObservation(key, event.ObservedAt)
			}
		}
	}
}

func quotaEventsForStatus(row AccountUsageStatus, accountID, pool string) []accounting.Event {
	meta := row.UsageObservation
	measuredAt := row.UsageFetchedAt
	if meta != nil && !meta.ObservedAt.IsZero() {
		measuredAt = meta.ObservedAt
	}
	state, source := accountingObservationLabels(row, meta, measuredAt)
	eventAt := measuredAt
	if meta != nil && !meta.AttemptedAt.IsZero() && meta.AttemptedAt.After(eventAt) {
		eventAt = meta.AttemptedAt
	}
	if eventAt.IsZero() {
		return nil
	}
	rows := row
	rows.UsageFetchedAt = measuredAt
	windows := piUsageWindows(rows)
	events := make([]accounting.Event, 0, len(windows)+1)
	for _, window := range windows {
		windowID := window.ID
		if len(windowID) > 128 {
			sum := sha256.Sum256([]byte(windowID))
			windowID = "sha256:" + hex.EncodeToString(sum[:])
		}
		quota := &accounting.Quota{
			WindowID: windowID, Unit: window.Unit, State: state, Source: source,
			Remaining: cloneFloat(window.Remaining), Used: cloneFloat(window.Used), Limit: cloneFloat(window.Limit),
		}
		if window.Seconds != nil {
			quota.Seconds = *window.Seconds
		}
		if window.usedPercent != nil {
			remainingPercent := 100 - *window.usedPercent
			quota.RemainingPercent = &remainingPercent
		}
		if window.ObservedAt != nil {
			measured := window.ObservedAt.UTC()
			quota.MeasuredAt = &measured
		} else if !measuredAt.IsZero() {
			measured := measuredAt.UTC()
			quota.MeasuredAt = &measured
		}
		if window.ResetAt != nil {
			reset := window.ResetAt.UTC()
			quota.ResetAt = &reset
		}
		events = append(events, accounting.Event{Type: "quota.observed", PoolID: pool, ObservedAt: eventAt.UTC(), AccountID: accountID, Provider: string(row.Provider), Quota: quota})
	}
	if len(windows) == 0 {
		quota := &accounting.Quota{State: state, Source: source, Unit: "unknown"}
		if !measuredAt.IsZero() {
			measured := measuredAt.UTC()
			quota.MeasuredAt = &measured
		}
		events = append(events, accounting.Event{Type: "quota.observed", PoolID: pool, ObservedAt: eventAt.UTC(), AccountID: accountID, Provider: string(row.Provider), Quota: quota})
	}
	return events
}

func accountingObservationLabels(row AccountUsageStatus, meta *accounts.ObservationMeta, measuredAt time.Time) (string, string) {
	state := "unknown"
	source := "unknown"
	if meta != nil {
		switch meta.State {
		case accounts.ObservationFresh, accounts.ObservationStale, accounts.ObservationCooldown,
			accounts.ObservationPermission, accounts.ObservationUnsupported,
			accounts.ObservationUnavailable, accounts.ObservationUnknown:
			state = meta.State
		}
		source = publicQuotaSource(meta.Source)
	}
	if (meta == nil || meta.State == "") && !measuredAt.IsZero() {
		if row.UsageFresh && time.Since(measuredAt) < usageWindowsTTL {
			state = accounts.ObservationFresh
		} else {
			state = accounts.ObservationStale
		}
	}
	if source == "unknown" && row.Provider != "" {
		source = publicQuotaSource(string(row.Provider) + "_usage")
	}
	return state, source
}

func publicQuotaSource(source string) string {
	switch source {
	case "messages_headers", "claude_usage", "codex_usage", "gemini_usage", "kimi_usage",
		"zai_usage", "antigravity_usage", "openrouter_usage", "deepseek_usage", "together_usage",
		"fireworks_usage", "opencode-zen_usage", "grok_usage", "qwen_usage", "qwen-oauth_usage",
		"qwen-token_usage", "qwen-anthropic_usage":
		return source
	}
	return "unknown"
}

func cloneFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func quotaObservationKey(event accounting.Event) string {
	windowID := ""
	if event.Quota != nil {
		windowID = event.Quota.WindowID
	}
	return event.AccountID + "\x00" + event.Provider + "\x00" + windowID
}

func (c *quotaAccounting) claimObservation(key string, observedAt time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]time.Time)
	}
	if previous, ok := c.seen[key]; ok && !observedAt.After(previous) {
		return false
	}
	c.seen[key] = observedAt
	if len(c.seen) > maxQuotaObservationsSeen {
		var oldestKey string
		var oldest time.Time
		for candidate, at := range c.seen {
			if oldestKey == "" || at.Before(oldest) {
				oldestKey, oldest = candidate, at
			}
		}
		delete(c.seen, oldestKey)
	}
	return true
}

func (c *quotaAccounting) releaseObservation(key string, observedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen[key].Equal(observedAt) {
		delete(c.seen, key)
	}
}
