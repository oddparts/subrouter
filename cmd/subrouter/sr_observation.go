package main

import (
	"context"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

type srObservationRefreshKey struct{}

func withSRObservationRefresh(ctx context.Context, refresh bool) context.Context {
	return context.WithValue(ctx, srObservationRefreshKey{}, refresh)
}

func srObservationRefresh(ctx context.Context) bool {
	refresh, _ := ctx.Value(srObservationRefreshKey{}).(bool)
	return refresh
}

// Optional browser-backed telemetry is never collected just to render status.
func enrichClaudeRowsWithWebBalancesForStatus(ctx context.Context, rows []srUsageRow) map[string]float64 {
	if srObservationRefresh(ctx) {
		return enrichClaudeRowsWithWebBalancesFresh(ctx, rows)
	}
	return nil
}

func usageGridObservationCell(row srUsageRow) usageGridCell {
	meta := row.usageObservation
	if meta == nil {
		if row.usageThrottled {
			return usageGridCell{Text: "usage data cooldown", Style: ansiDim}
		}
		return usageGridCell{}
	}
	if meta.State == accounts.ObservationFresh {
		return usageGridCell{}
	}
	text := strings.ReplaceAll(meta.State, "_", " ")
	if meta.State == accounts.ObservationCooldown {
		text = "usage data cooldown"
	}
	if !meta.ObservedAt.IsZero() {
		text += ", age " + formatDuration(int64(max(0, int(time.Since(meta.ObservedAt).Seconds()))))
	}
	if wait := time.Until(meta.NextAttemptAt); wait > 0 {
		text += ", retry " + formatDuration(int64(wait.Seconds()))
	}
	return usageGridCell{Text: text, Style: ansiDim}
}

func accountServingHeld(row srUsageRow) bool {
	for _, hold := range row.servingHolds {
		if hold.Scope == "account" && hold.Until.After(time.Now()) {
			return true
		}
	}
	return false
}
