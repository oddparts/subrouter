package proxy

import (
	"context"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

type claudeLimitResetEntry struct {
	status         *accounts.LimitResetStatus
	at             time.Time
	requestStarted time.Time
	observedAt     time.Time
	lastGood       *accounts.LimitResetStatus
}

func (r *AccountRef) rememberClaudeLimitResets(account accounts.Account, status *accounts.LimitResetStatus) {
	r.rememberClaudeLimitResetsAfter(account, status, time.Now())
}

func (r *AccountRef) rememberClaudeLimitResetsAfter(account accounts.Account, status *accounts.LimitResetStatus, started time.Time) {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	if r.claudeLimitResets == nil {
		r.claudeLimitResets = map[string]claudeLimitResetEntry{}
	}
	for key, entry := range r.claudeLimitResets {
		if time.Since(entry.at) >= usageWindowsLastGoodTTL {
			delete(r.claudeLimitResets, key)
		}
	}
	key := claudeSupplementalCacheKey(account)
	previous := r.claudeLimitResets[key]
	orderAt := previous.requestStarted
	if orderAt.IsZero() {
		orderAt = previous.at
	}
	if !started.After(orderAt) {
		return
	}
	entry := claudeLimitResetEntry{status: status, at: r.collectionClock(), requestStarted: started, observedAt: previous.observedAt, lastGood: previous.lastGood}
	if status != nil && status.Known {
		entry.observedAt = entry.at
		entry.lastGood = status
	}
	r.claudeLimitResets[key] = entry
}

func (r *AccountRef) claudeLimitResetStatus(account accounts.Account) *accounts.LimitResetStatus {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	key := claudeSupplementalCacheKey(account)
	entry, ok := r.claudeLimitResets[key]
	if !ok || r.collectionClock().Sub(entry.at) >= claudeUsageCollectionInterval {
		if _, denied := r.claudeUsageScopeDenied[key]; denied {
			return &accounts.LimitResetStatus{Status: "scope_required"}
		}
		if failure, throttled := r.usageWindowsFailures[usageWindowsFailureKey(account.ID+"\x00"+string(account.Provider))]; throttled && time.Now().Before(failure.retryAt) {
			return &accounts.LimitResetStatus{Status: "throttled"}
		}
		if entry.lastGood != nil {
			copy := *entry.lastGood
			copy.Status = "stale"
			return &copy
		}
		return &accounts.LimitResetStatus{Status: "unavailable"}
	}
	if entry.status != nil && entry.status.Known {
		return entry.status
	}
	if entry.lastGood != nil {
		copy := *entry.lastGood
		copy.Status = "stale"
		return &copy
	}
	return entry.status
}

// Passive inference headers do not contain reset grants. Their timestamps must
// not postpone the existing usage endpoint read that refreshes those grants.
func (r *AccountRef) claudeLimitResetsNeedRefresh(ctx context.Context, account accounts.Account) bool {
	if account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth || r.claudeUsageScopeDeniedFor(ctx, account) {
		return false
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	return r.claudeLimitResetsNeedRefreshLocked(account)
}

func (r *AccountRef) claudeLimitResetsNeedRefreshLocked(account accounts.Account) bool {
	if account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth {
		return false
	}
	key := claudeSupplementalCacheKey(account)
	if _, denied := r.claudeUsageScopeDenied[key]; denied {
		return false
	}
	if failure, throttled := r.usageWindowsFailures[usageWindowsFailureKey(account.ID+"\x00"+string(account.Provider))]; throttled && time.Now().Before(failure.retryAt) {
		return false
	}
	if observation := r.usageObservations[account.ID+"\x00"+string(account.Provider)]; r.collectionClock().Before(observation.NextAttemptAt) {
		return false
	}
	entry, seen := r.claudeLimitResets[key]
	_, scopeChecked := r.claudeUsageScopeChecked[key]
	return (scopeChecked || seen) && (!seen || r.collectionClock().Sub(entry.at) >= claudeUsageCollectionInterval)
}

func (r *AccountRef) claudeStatusResetsNeedRefresh(ctx context.Context, rows []AccountUsageStatus) bool {
	for _, row := range rows {
		if row.Provider == accounts.ProviderClaude && row.AuthMode == accounts.AuthModeOAuth && r.claudeLimitResetsNeedRefresh(ctx, r.credentialSnapshot(row.Provider, row.ID)) {
			return true
		}
	}
	return false
}
