package claude

import (
	"math"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

// UsageWindows normalizes provider observations for routing and display.
// Missing or invalid measurements stay unknown. Only explicitly null buckets
// use Anthropic's unused-window semantics, independently of scheduler defaults.
func UsageWindows(usage *UsageResponse, now time.Time) []accounts.UsageWindow {
	if usage == nil {
		return nil
	}
	var windows []accounts.UsageWindow
	for _, field := range []struct {
		wire, name, feature string
		seconds             int64
		limit               *RateLimit
	}{
		{"five_hour", "5h", "", 18000, usage.FiveHour},
		{"seven_day", "7d", "", 604800, usage.SevenDay},
		{"seven_day_oauth_apps", FableWindowName, FableFeature, 604800, usage.SevenDayOAuthApps},
		{"seven_day_opus", "opus-weekly", OpusFeature, 604800, usage.SevenDayOpus},
		{"seven_day_sonnet", "sonnet-weekly", SonnetFeature, 604800, usage.SevenDaySonnet},
	} {
		window := accounts.UsageWindow{Name: field.name, Feature: field.feature, LimitWindowSeconds: field.seconds}
		if field.limit == nil {
			if !usage.nullWindows[field.wire] {
				continue
			}
		} else {
			used := field.limit.Utilization
			if used == nil || math.IsNaN(*used) || math.IsInf(*used, 0) || *used < 0 || *used > 100 {
				continue
			}
			window.UsedPercent = *used
			if reset, err := time.Parse(time.RFC3339, field.limit.ResetsAt); err == nil {
				window.ResetAt = reset
				window.ResetAfterSeconds = max(0, int64(reset.Sub(now).Seconds()))
			}
		}
		windows = append(windows, window)
	}
	if usage.ExtraUsage != nil {
		extra := ExtraUsageInfoFromUsage(usage)
		used := 0.0
		if extra.Utilization != nil {
			used = *extra.Utilization
		}
		windows = append(windows, accounts.UsageWindow{Name: "extra", UsedPercent: used, ExtraUsage: extra})
	}
	return windows
}
