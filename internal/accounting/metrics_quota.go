package accounting

import (
	"container/list"
	"strings"
	"time"
)

const quotaMetricLimit = 2048

type quotaMetricKey struct {
	pool, provider, account, window string
}

type quotaMetricObservation struct {
	key        quotaMetricKey
	window     string
	observedAt time.Time
	measuredAt time.Time
	resetAt    time.Time
	headroom   float64
	hasRatio   bool
}

type quotaMetrics struct {
	entries map[quotaMetricKey]*list.Element
	recent  list.List
}

func quotaWindowClass(quota Quota) string {
	if quota.WindowID == "credits" {
		return "credits"
	}
	if quota.WindowID == "extra_usage" {
		return "extra_usage"
	}
	switch {
	case quota.Seconds <= 0 && strings.Contains(strings.ToLower(quota.WindowID), "month"):
		return "monthly"
	case quota.Seconds <= 0:
		return "unknown"
	case quota.Seconds < 24*60*60:
		return "short"
	case quota.Seconds < 6*24*60*60:
		return "daily"
	case quota.Seconds < 25*24*60*60:
		return "weekly"
	default:
		return "monthly"
	}
}

func quotaHeadroomRatio(quota Quota) (float64, bool) {
	if quota.RemainingPercent != nil {
		ratio := *quota.RemainingPercent / 100
		return ratio, ratio >= 0 && ratio <= 1
	}
	if quota.Remaining != nil && quota.Limit != nil && *quota.Limit > 0 {
		ratio := *quota.Remaining / *quota.Limit
		return ratio, ratio >= 0 && ratio <= 1
	}
	return 0, false
}

func (m *Metrics) observeQuota(provider string, event Event) {
	quota := event.Quota
	if quota == nil {
		quota = &Quota{}
	}
	window := quotaWindowClass(*quota)
	status := boundedLabel(quota.State, "fresh", "stale", "unknown", "cooldown", "permission_required", "unsupported", "unavailable")
	m.count(series(quotaObservations, provider, window, status), 1)
	ratio, known := quotaHeadroomRatio(*quota)
	known = known && status == "fresh"
	if !known {
		m.count(series(quotaUnknownObservations, provider, window, ""), 1)
	}
	if event.AccountID == "" || len(event.AccountID) > 128 || len(event.PoolID) > 128 || len(quota.WindowID) > 128 {
		return
	}
	observation := quotaMetricObservation{
		key:    quotaMetricKey{pool: event.PoolID, provider: provider, account: event.AccountID, window: quota.WindowID},
		window: window, observedAt: event.ObservedAt, headroom: ratio, hasRatio: known,
	}
	if quota.ResetAt != nil {
		observation.resetAt = *quota.ResetAt
	}
	if quota.MeasuredAt != nil {
		observation.measuredAt = *quota.MeasuredAt
	} else if status == "fresh" {
		observation.measuredAt = event.ObservedAt
	}
	if m.quota.put(observation) {
		m.count(series(quotaEvictions, "", "", ""), 1)
	}
}

func (q *quotaMetrics) put(observation quotaMetricObservation) bool {
	if q.entries == nil {
		q.entries = make(map[quotaMetricKey]*list.Element)
	}
	if observation.key.window != "" && q.windowSuperseded(observation) {
		return false
	}
	if entry := q.entries[observation.key]; entry != nil {
		previous := entry.Value.(quotaMetricObservation)
		if !observation.observedAt.Before(previous.observedAt) {
			observation.key = previous.key
			entry.Value = observation
			q.recent.MoveToFront(entry)
		}
		return false
	}
	evicted := len(q.entries) == quotaMetricLimit
	if evicted {
		oldest := q.recent.Back()
		delete(q.entries, oldest.Value.(quotaMetricObservation).key)
		q.recent.Remove(oldest)
	}
	observation.key.pool = strings.Clone(observation.key.pool)
	observation.key.account = strings.Clone(observation.key.account)
	observation.key.window = strings.Clone(observation.key.window)
	q.entries[observation.key] = q.recent.PushFront(observation)
	return evicted
}

func (q *quotaMetrics) windowSuperseded(observation quotaMetricObservation) bool {
	scope := observation.key
	scope.window = ""
	entry := q.entries[scope]
	return entry != nil && observation.observedAt.Before(entry.Value.(quotaMetricObservation).observedAt)
}

func (q *quotaMetrics) snapshot(points []metricPoint, now time.Time) []metricPoint {
	gauges := make(map[metricKey]float64)
	for entry := q.recent.Front(); entry != nil; entry = entry.Next() {
		o := entry.Value.(quotaMetricObservation)
		if !o.measuredAt.IsZero() {
			key := series(quotaAge, o.key.provider, o.window, "")
			gauges[key] = max(gauges[key], now.Sub(o.measuredAt).Seconds())
		}
		if o.hasRatio && now.Sub(o.measuredAt) <= 15*time.Minute && !q.windowSuperseded(o) && (o.resetAt.IsZero() || now.Before(o.resetAt)) {
			key := series(quotaHeadroom, o.key.provider, o.window, "")
			if headroom, ok := gauges[key]; !ok || o.headroom < headroom {
				gauges[key] = o.headroom
			}
		}
	}
	for key, value := range gauges {
		points = append(points, metricPoint{key: key, sample: metricSample{value: value}})
	}
	return points
}
