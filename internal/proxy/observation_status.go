package proxy

import (
	"context"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func (r *AccountRef) pendingUsageStatuses() []AccountUsageStatus {
	loaded, _, _ := r.CredentialSnapshot()
	rows := make([]AccountUsageStatus, 0, len(loaded))
	for _, account := range loaded {
		row := AccountUsageStatus{AccountStatus: AccountStatus{
			ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode,
			Label: account.Label, Email: account.Email, Source: account.Source,
		}, UsageObservation: &accounts.ObservationMeta{State: accounts.ObservationUnknown}}
		// Clients route API-key accounts by these endpoints, as in the live sweep.
		if entry, keyed := keyedProviderForName(string(account.Provider)); keyed && account.AuthMode == accounts.AuthModeAPIKey {
			row.Provider = accountProviderFor(entry.Provider)
			row.ProviderEndpoints = ProviderEndpoints(entry.Provider)
		}
		rows = append(rows, row)
	}
	return rows
}

func (r *AccountRef) usageObservation(account accounts.Account, fallback time.Time, priors ...*accounts.ObservationMeta) *accounts.ObservationMeta {
	now := time.Now()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	key := account.ID + "\x00" + string(account.Provider)
	entry := r.usageWindows[key]
	meta := entry.observation
	if len(priors) > 0 && priors[0] != nil {
		meta = *priors[0]
	}
	if current, found := r.usageObservations[key]; found && (meta.AttemptedAt.IsZero() || !current.AttemptedAt.Before(meta.AttemptedAt)) {
		meta = current
	}
	if entry.observation.Source == "messages_headers" && entry.at.After(meta.ObservedAt) {
		meta.ObservedAt = entry.at
		meta.Source = "messages_headers"
	}
	if meta.ObservedAt.IsZero() {
		meta.ObservedAt = entry.at
	}
	if meta.ObservedAt.IsZero() {
		meta.ObservedAt = fallback
	}
	if meta.State != accounts.ObservationUnavailable && meta.State != accounts.ObservationPermission && meta.State != accounts.ObservationUnsupported && meta.State != accounts.ObservationCooldown {
		if meta.ObservedAt.IsZero() {
			meta.State = accounts.ObservationUnknown
		} else {
			meta.State = accounts.ObservationStale
			if now.Sub(meta.ObservedAt) < usageWindowsTTL {
				meta.State = accounts.ObservationFresh
			}
		}
	}

	if meta.Source == "" && !meta.ObservedAt.IsZero() {
		meta.Source = string(account.Provider) + "_usage"
	}
	if meta.Failure != nil && now.Before(meta.NextAttemptAt) && meta.Failure.Kind == "rate_limit" {
		meta.State = accounts.ObservationCooldown
	}
	if failure, held := r.usageWindowsFailures[usageWindowsFailureKey(key)]; held && now.Before(failure.retryAt) {
		meta.State = accounts.ObservationCooldown
		meta.AttemptedAt = failure.at
		meta.NextAttemptAt = failure.retryAt
		meta.RetrySource = failure.meta.RetrySource
		meta.Failure = failure.meta.Failure
	}
	return &meta
}

func (r *AccountRef) withObservationClocks(rows []AccountUsageStatus) []AccountUsageStatus {
	out := append([]AccountUsageStatus(nil), rows...)
	for i := range out {
		account := r.credentialSnapshot(out[i].Provider, out[i].ID)
		out[i].UsageObservation = r.usageObservation(account, out[i].UsageFetchedAt, out[i].UsageObservation)
		if out[i].Provider == accounts.ProviderClaude && out[i].AuthMode == accounts.AuthModeOAuth {
			out[i].ResetObservation = r.resetObservation(account)
		}
	}
	return out
}

func (r *AccountRef) resetObservation(account accounts.Account) *accounts.ObservationMeta {
	r.usageWindowsMu.Lock()
	entry := r.claudeLimitResets[claudeSupplementalCacheKey(account)]
	r.usageWindowsMu.Unlock()
	status := r.claudeLimitResetStatus(account)
	meta := accounts.ObservationMeta{State: accounts.ObservationUnknown, Source: "claude_usage", AttemptedAt: entry.requestStarted, ObservedAt: entry.observedAt}
	if meta.ObservedAt.IsZero() && status != nil && status.Known {
		meta.ObservedAt = entry.at
	}
	if !meta.ObservedAt.IsZero() {
		meta.State = accounts.ObservationFresh
		if r.collectionClock().Sub(meta.ObservedAt) >= claudeUsageCollectionInterval {
			meta.State = accounts.ObservationStale
		}
	}
	budget := r.usageObservation(account, time.Time{})
	meta.NextAttemptAt = budget.NextAttemptAt
	meta.RetrySource = budget.RetrySource
	meta.Failure = budget.Failure
	if status != nil {
		switch status.Status {
		case "scope_required":
			meta.State = accounts.ObservationPermission
		case "unsupported":
			meta.State = accounts.ObservationUnsupported
		case "throttled":
			meta.State = accounts.ObservationCooldown
		case "stale":
			meta.State = accounts.ObservationStale
		case "unavailable":
			meta.State = accounts.ObservationUnavailable
		}
	}
	if entry.status != nil {
		switch entry.status.Status {
		case "throttled":
			meta.State = accounts.ObservationCooldown
		case "unsupported":
			meta.State = accounts.ObservationUnsupported
		case "unavailable":
			meta.State = accounts.ObservationUnavailable
		}
	}
	if budget.State == accounts.ObservationCooldown {
		meta.State = accounts.ObservationCooldown
	}
	return &meta
}

// Projection reads the actual serving holds without learning from telemetry or
// altering placement. Optional data can be stale while this account serves.
func (s Server) withObservationMetadata(rows []AccountUsageStatus) []AccountUsageStatus {
	out := append([]AccountUsageStatus(nil), rows...)
	now := time.Now()
	for i := range out {
		row := &out[i]
		if s.AccountRef != nil {
			account := s.AccountRef.credentialSnapshot(row.Provider, row.ID)
			row.UsageObservation = s.AccountRef.usageObservation(account, row.UsageFetchedAt, row.UsageObservation)
			if row.Provider == accounts.ProviderClaude && row.AuthMode == accounts.AuthModeOAuth {
				s.AccountRef.claudeUsageScopeDeniedFor(context.Background(), account)
				meta := s.AccountRef.resetObservation(account)
				status := s.AccountRef.claudeLimitResetStatus(account)
				if status.Status == "unavailable" && row.LimitResets != nil && row.LimitResets.Known && row.ResetObservation != nil && !row.ResetObservation.ObservedAt.IsZero() {
					metaCopy := *row.ResetObservation
					metaCopy.State = accounts.ObservationStale
					meta = &metaCopy
				} else {
					row.LimitResets = status
				}
				row.ResetObservation = meta
			}
		}
		row.ServingHolds = nil
		if s.admission != nil {
			row.ServingHolds = s.admission.servingHoldsForAccount(row.Provider, row.ID, now)
		}
		if s.SchedulerRef != nil {
			if until, held := s.SchedulerRef.ExplicitBlockedUntilFor(row.Provider, row.ID, "", now); held && until.After(now) {
				row.ServingHolds = append(row.ServingHolds, accounts.ServingHold{Reason: "request_hold", Scope: "account", Until: until, Source: "scheduler"})
			}
		}
	}
	return out
}

func (r *AccountRef) newObservationConsumer() func([]AccountUsageStatus) {
	r.usageWindowsMu.Lock()
	factory := r.observationConsumer
	r.usageWindowsMu.Unlock()
	if factory != nil {
		return factory()
	}
	return nil
}
