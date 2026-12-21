package proxy

import (
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

const (
	piUsageHistoryAge = time.Hour
	piUsageHistoryMax = 60
)

type piReading struct {
	At          time.Time  `json:"at"`
	Unit        string     `json:"unit"`
	Used        *float64   `json:"used"`
	UsedPercent *float64   `json:"used_percent"`
	ResetAt     *time.Time `json:"reset_at"`
}

type piWindowReading struct {
	At            time.Time  `json:"at"`
	Used          *float64   `json:"used"`
	ResetAt       *time.Time `json:"reset_at"`
	Discontinuous bool       `json:"discontinuous,omitempty"`
}

type piWindowKey struct {
	provider accounts.Provider
	id       string
	window   string
}

type piWindow struct {
	ID         string            `json:"id"`
	Seconds    *int64            `json:"seconds"`
	Models     []string          `json:"models"`
	Unit       string            `json:"unit"`
	Used       *float64          `json:"used"`
	Remaining  *float64          `json:"remaining"`
	Limit      *float64          `json:"limit"`
	ObservedAt *time.Time        `json:"observed_at"`
	ResetAt    *time.Time        `json:"reset_at"`
	Readings   []piWindowReading `json:"readings"`

	feature     string
	usedPercent *float64
	quota       bool
}

type piAccountInfo struct {
	AuthMode   accounts.AuthMode `json:"auth_mode"`
	ID         string            `json:"id"`
	Pool       accounts.Provider `json:"pool"`
	Plan       *string           `json:"plan"`
	State      string            `json:"state"`
	Models     []string          `json:"models"`
	ModelsAsOf *time.Time        `json:"models_as_of"`

	Subscription            *accounts.SubscriptionInfo `json:"subscription,omitempty"`
	SubscriptionObservation *accounts.ObservationMeta  `json:"subscription_observation,omitempty"`
}

type piAccount struct {
	PrepaidBalanceCents *float64 `json:"prepaid_balance_cents,omitempty"`
	piAccountInfo
	Windows []piWindow `json:"windows"`

	key     string
	partial bool
}

func piTimestamp(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	utc := value.UTC()
	return &utc
}

func piQuantity(value *float64) *float64 {
	if value == nil || *value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	return value
}

func piTimestampEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func piQuotaWindow(row AccountUsageStatus, w accounts.UsageWindow) piWindow {
	window := piWindow{
		ID: url.PathEscape(w.Name), Models: []string{}, Unit: "percentage_point",
		ObservedAt: piTimestamp(row.UsageFetchedAt), ResetAt: piTimestamp(w.ResetTime(row.UsageFetchedAt)),
		feature: w.Feature, quota: w.ExtraUsage == nil,
	}
	if w.Feature != "" {
		window.ID = url.PathEscape(w.Feature) + "/" + window.ID
		window.Models = []string{w.Feature}
	}
	if w.LimitWindowSeconds > 0 {
		window.Seconds = &w.LimitWindowSeconds
	}
	if row.QuotaUsageKnown || window.ObservedAt != nil {
		window.usedPercent = piQuantity(&w.UsedPercent)
	}
	switch {
	case w.ExtraUsage != nil:
		window.Unit = "usd_cent"
		window.Used = piQuantity(w.ExtraUsage.UsedCredits)
		window.Limit = piQuantity(w.ExtraUsage.MonthlyLimit)
		if remaining, known := w.ExtraUsage.Remaining(); known {
			window.Remaining = piQuantity(&remaining)
		}
	case w.Used != nil || w.Remaining != nil || w.Limit != nil:
		window.Unit = "provider_quantity"
		window.Used, window.Remaining, window.Limit = piQuantity(w.Used), piQuantity(w.Remaining), piQuantity(w.Limit)
	default:
		window.Used = window.usedPercent
		if window.Used != nil {
			limit, remaining := 100.0, max(0, 100-*window.Used)
			window.Limit, window.Remaining = &limit, &remaining
		}
	}
	return window
}

func piUsageWindows(row AccountUsageStatus) []piWindow {
	windows := make([]piWindow, 0, len(row.Windows)+1)
	for _, w := range row.Windows {
		windows = append(windows, piQuotaWindow(row, w))
	}
	if row.Credits == nil || row.Credits.Unlimited {
		return windows
	}
	remaining, err := strconv.ParseFloat(row.Credits.Balance, 64)
	if err != nil || piQuantity(&remaining) == nil {
		return windows
	}
	unit := "credit"
	if row.Provider == accounts.ProviderOpenRouter {
		unit = "usd"
	}
	windows = append(windows, piWindow{
		ID: "credits", Models: []string{}, Unit: unit, Remaining: &remaining,
		Limit: piQuantity(row.Credits.Total), ObservedAt: piTimestamp(row.UsageFetchedAt),
	})
	return windows
}

// Call under usageStatusMu. Published history slices are immutable.
func (r *AccountRef) recordPiUsage(rows []AccountUsageStatus) {
	next := make(map[piWindowKey][]piReading)
	for _, row := range rows {
		for _, window := range piUsageWindows(row) {
			key := piWindowKey{row.Provider, row.ID, window.ID}
			history := r.piHistory[key]
			if window.ObservedAt != nil {
				history = addPiReading(history, window.reading())
			}
			next[key] = history
		}
	}
	r.piHistory = next
}

func addPiReading(history []piReading, reading piReading) []piReading {
	if len(history) > 0 {
		last := history[len(history)-1]
		if !reading.At.After(last.At) {
			return history
		}
		if reading.At.Truncate(time.Minute).Equal(last.At.Truncate(time.Minute)) && piTimestampEqual(last.ResetAt, reading.ResetAt) {
			history = history[:len(history)-1]
		}
	}
	start := max(0, len(history)-piUsageHistoryMax+1)
	cutoff := reading.At.Add(-piUsageHistoryAge)
	for start < len(history) && history[start].At.Before(cutoff) {
		start++
	}
	return append(slices.Clone(history[start:]), reading)
}

func (s Server) piAccountState(item accounts.AccountWithPolicy, row AccountUsageStatus, now time.Time) string {
	if !item.Policy.AvailableAt(now) {
		return "disabled_by_user"
	}
	a := item.Account
	revokedKind := row.RevokedKind
	if s.claudeCosts != nil && accountProviderOrCodex(a) == accounts.ProviderClaude {
		revokedKind = ""
		file := s.claudeCosts.snapshot()
		if _, revoked := claudeRevokedSince(file, a.ID, a.CredentialIdentity()); revoked {
			revokedKind = file.Revoked[a.ID].kind()
		}
	}
	if revokedKind == "org_oauth_disallowed" {
		return "disabled_by_provider"
	}
	if a.Token == "" || revokedKind != "" || row.ProviderHealth == "bad key" || s.AccountRef.piLoginRequired(a) {
		return "login_required"
	}
	return "serving"
}

func (r *AccountRef) piLoginRequired(a accounts.Account) bool {
	reason, terminal := r.terminalCredFailure(a)
	if !terminal {
		return false
	}
	reason = strings.ToLower(reason)
	return strings.Contains(reason, "refresh_token_invalidated") || strings.Contains(reason, "invalid_grant") ||
		strings.Contains(reason, "refresh_token_reused") ||
		strings.Contains(reason, "reauth required") ||
		strings.Contains(reason, "no usable credential") ||
		strings.Contains(reason, "no refresh token") ||
		strings.Contains(reason, "unreadable credential")
}

func (s Server) piUsageSnapshot() (map[string]AccountUsageStatus, map[piWindowKey][]piReading) {
	rows := make(map[string]AccountUsageStatus)
	var history map[piWindowKey][]piReading
	if ref := s.AccountRef; ref != nil {
		ref.usageStatusMu.Lock()
		for _, row := range ref.usageStatusCache {
			rows[selectacct.ScoreKey(row.Provider, row.ID)] = row
		}
		history = ref.piHistory
		ref.usageStatusMu.Unlock()
	}
	return rows, history
}

func (s Server) piUsage(items []accounts.AccountWithPolicy, models []piModel, asOf time.Time) ([]piAccount, error) {
	out := make([]piAccount, 0, len(items))
	rows, history := s.piUsageSnapshot()
	metadataRows := make([]AccountUsageStatus, len(items))
	for i, item := range items {
		account := item.Account
		pool := accountProviderOrCodex(account)
		if row, ok := rows[selectacct.ScoreKey(pool, account.ID)]; ok {
			metadataRows[i] = row
		} else {
			metadataRows[i] = AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: pool, AuthMode: account.AuthMode}}
		}
	}
	if s.AccountRef != nil {
		metadataRows = s.AccountRef.withSubscriptionMetadata(metadataRows)
	}
	for _, item := range items {
		a := item.Account
		pool := accountProviderOrCodex(a)
		key := selectacct.ScoreKey(pool, a.ID)
		row := metadataRows[len(out)]
		id, err := s.v2IDs.id(a)
		if err != nil {
			return nil, err
		}
		u := piAccount{
			piAccountInfo: piAccountInfo{ID: id, AuthMode: a.AuthMode, Pool: pool, State: s.piAccountState(item, row, asOf)},
			key:           key,
			partial:       !row.UsageFresh || row.UsageFetchedAt.IsZero() || asOf.Sub(row.UsageFetchedAt) >= usageWindowsTTL,
		}
		u.Subscription = row.Subscription
		u.SubscriptionObservation = row.SubscriptionObservation
		if pool == accounts.ProviderClaude && a.AuthMode == accounts.AuthModeOAuth && row.ExtraUsage != nil {
			u.PrepaidBalanceCents = piQuantity(row.ExtraUsage.CreditsBalance)
		}
		if plan := strings.TrimSpace(row.PlanType); plan != "" && !strings.EqualFold(plan, "unknown") &&
			!strings.HasSuffix(strings.ToLower(plan), "api key") {
			u.Plan = &plan
		}
		for _, model := range models {
			if !model.allowed.has(key) {
				continue
			}
			u.Models = append(u.Models, model.ID)
			if u.ModelsAsOf == nil || model.observedAt.After(*u.ModelsAsOf) {
				u.ModelsAsOf = piTimestamp(model.observedAt)
			}
		}
		slices.Sort(u.Models)
		u.Models = slices.Compact(u.Models)
		u.Windows = piUsageWindows(row)
		for i := range u.Windows {
			w := &u.Windows[i]
			w.setModels(models, pool, key)
			w.setReadings(history[piWindowKey{row.Provider, row.ID, w.ID}], asOf)
			if w.ResetAt != nil && !w.ResetAt.After(asOf) {
				u.partial = true
				w.usedPercent = nil
			}
		}
		out = append(out, u)
	}
	return out, nil
}

func (w *piWindow) setModels(models []piModel, pool accounts.Provider, key string) {
	if w.feature == "" {
		return
	}
	var matched []string
	for _, model := range models {
		if model.allowed.has(key) && model.appliesToWindow(pool, key, w.feature) {
			matched = append(matched, model.ID)
		}
	}
	if len(matched) > 0 {
		slices.Sort(matched)
		w.Models = slices.Compact(matched)
	}
}

func (w *piWindow) setReadings(history []piReading, asOf time.Time) {
	if w.ObservedAt != nil {
		history = addPiReading(history, w.reading())
	}
	w.Readings = make([]piWindowReading, 0, len(history))
	cutoff := asOf.Add(-piUsageHistoryAge)
	for _, reading := range history {
		if reading.At.Before(cutoff) || w.ObservedAt == nil || reading.At.After(*w.ObservedAt) {
			continue
		}
		w.Readings = append(w.Readings, reading.windowReading(w.Unit))
	}
}

func (r piReading) windowReading(unit string) piWindowReading {
	used := r.Used
	if unit == "percentage_point" {
		used = r.UsedPercent
	} else if r.Unit != unit {
		used = nil
	}
	return piWindowReading{At: r.At.UTC(), Used: piQuantity(used), ResetAt: piTimestampFromPointer(r.ResetAt)}
}

func (w piWindow) reading() piReading {
	return piReading{At: *w.ObservedAt, Unit: w.Unit, Used: w.Used, UsedPercent: w.usedPercent, ResetAt: w.ResetAt}
}

func piTimestampFromPointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	return piTimestamp(*value)
}

func piUsagePartial(usage []piAccount) bool {
	return slices.ContainsFunc(usage, func(a piAccount) bool { return a.partial })
}

type piQuota struct {
	AccountID string     `json:"account_id"`
	WindowID  string     `json:"window_id"`
	Remaining *float64   `json:"remaining_percent"`
	ResetAt   *time.Time `json:"reset_at"`
}

func (m piModel) quota(usage []piAccount) []piQuota {
	out := []piQuota{}
	for _, a := range usage {
		if a.State != "serving" || !m.allowed.has(a.key) {
			continue
		}
		for _, w := range a.Windows {
			if !w.quota || w.feature != "" && !slices.Contains(w.Models, m.ID) {
				continue
			}
			var remaining *float64
			if w.usedPercent != nil {
				value := max(0, min(100, 100-*w.usedPercent))
				remaining = &value
			}
			out = append(out, piQuota{a.ID, w.ID, remaining, w.ResetAt})
		}
	}
	return out
}

func (m piModel) appliesToWindow(provider accounts.Provider, key, feature string) bool {
	featureKey := selectacct.ModelKey(feature)
	matches := func(model string) bool {
		switch provider {
		case accounts.ProviderClaude:
			model = claudePoolModel(model)
		case accounts.ProviderAntigravity:
			if selectacct.ModelKey(model) == featureKey {
				return true
			}
			model = antigravityFamilyPoolModel(model)
		}
		return selectacct.ModelKey(model) == featureKey
	}
	if matches(m.ID) || slices.ContainsFunc(m.Aliases, matches) {
		return true
	}
	return m.allowed.has(key) && matches(m.allowed[key].model)
}

func (r *AccountRef) piUsageHistorySnapshot() (map[piWindowKey][]piReading, *v2CalibrationStore) {
	r.usageStatusMu.Lock()
	defer r.usageStatusMu.Unlock()
	return r.piHistory, r.v2Calibration
}
