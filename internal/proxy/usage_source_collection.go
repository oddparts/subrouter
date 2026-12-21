package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/agents/qwensubscription"
)

// Source adapters retain their provider-specific identity and quota meaning.
// Only collection ownership, cadence and observation clocks are shared here.
func (r *AccountRef) collectProviderUsage(ctx context.Context, account accounts.Account, read func() (AccountUsageStatus, accounts.Account, error)) (AccountUsageStatus, bool) {
	release, slotErr := r.acquireUsageCollectionSlot(ctx, account.Provider)
	if slotErr != nil {
		return AccountUsageStatus{UsageObservation: &accounts.ObservationMeta{State: accounts.ObservationUnavailable}}, false
	}
	defer release()
	claim, err := r.claimUsageCollection(account)
	if err != nil {
		status := AccountUsageStatus{}
		if claim != nil && claim.record.CredentialKey == usageWindowsCredentialKey(account) && claim.record.Status != nil {
			status = *claim.record.Status
			status.UsageFresh = false
			status.Error = ""
		}
		var deferred *usageCollectionDeferred
		if errors.As(err, &deferred) {
			meta := deferred.meta
			if meta.State == accounts.ObservationFresh {
				meta.State = accounts.ObservationStale
			}
			status.UsageObservation = &meta
		} else {
			status.UsageObservation = &accounts.ObservationMeta{State: accounts.ObservationUnavailable, Failure: &accounts.ObservationFailure{Kind: "coordination"}}
		}
		return status, false
	}
	_, ownedBefore := r.knownCredentialSnapshot(account.Provider, account.ID)
	_, generationBefore, _ := r.CredentialSnapshot()
	status, observedAccount, fetchErr := read()
	account = observedAccount
	current, ownedNow := r.knownCredentialSnapshot(account.Provider, account.ID)
	validOwner := ownedNow && current.CredentialIdentity() == account.CredentialIdentity()
	// A canonical API-key record can authorize a read before its first
	// snapshot publication. Once published, require the current owner.
	if !ownedBefore && !ownedNow && account.AuthMode == accounts.AuthModeAPIKey {
		_, generationNow, _ := r.CredentialSnapshot()
		if stored, found, err := r.store.FindStored(account.ID); err == nil && found && generationNow == generationBefore {
			if canonical, ok := stored.Account(stored.SourcePath(r.store)); ok {
				validOwner = canonical.CredentialIdentity() == account.CredentialIdentity()
			}
		}
	}
	if !validOwner {
		status.Windows = nil
		status.UsageFresh = false
		status.QuotaUsageKnown = false
		status.Error = ""
		status.Subscription = nil
		status.subscriptionCredentialKey = ""
		status.UsageObservation = &accounts.ObservationMeta{State: accounts.ObservationUnknown}
		return status, false
	}
	if fetchErr == nil && status.Error != "" {
		fetchErr = errors.New(status.Error)
	}
	if fetchErr == nil && (status.QuotaStatus == "unavailable" || status.QuotaStatus == "login needed" || status.QuotaStatus == "error") {
		fetchErr = errors.New("usage observation unavailable")
	}
	meta := r.completeUsageCollection(claim, account, status.Windows, fetchErr)
	status.UsageObservation = &meta
	if fetchErr == nil {
		status.UsageFetchedAt = meta.ObservedAt
	}
	_ = withUsageCollectionRecord(claim.path, func(record *usageCollectionRecord) error {
		if !record.Meta.AttemptedAt.Equal(claim.started) || record.CredentialKey != usageWindowsCredentialKey(account) {
			return nil
		}
		next := status
		if fetchErr != nil && record.Status != nil && (!status.AuthChecked || status.AuthValid) {
			if status.subscriptionCredentialKey == "" {
				return nil
			}
			next = *record.Status
		}
		next.Error = ""
		if status.subscriptionCredentialKey != "" {
			next.Subscription = status.Subscription
			record.SubscriptionCredentialKey = status.subscriptionCredentialKey
		} else if record.SubscriptionCredentialKey != "" && record.Status != nil {
			next.Subscription = record.Status.Subscription
		}
		record.Status = &next
		return nil
	})
	r.rememberUsageObservation(account, meta, true)
	return status, true
}

func (r *AccountRef) codexUsageStatus(ctx context.Context, stored accounts.StoredCodexAccount, base AccountUsageStatus) AccountUsageStatus {
	credential, ok := stored.Account(stored.SourcePath(r.store))
	if !ok {
		base.Error = "account has no access token"
		return base
	}
	status, live := r.collectProviderUsage(ctx, credential, func() (AccountUsageStatus, accounts.Account, error) {
		next := base
		refreshCtx := accounts.WithCodexRefreshReason(ctx, "usage-status.if-expired")
		refreshed, didRefresh, err := r.store.RefreshStoredIfExpired(refreshCtx, r.client, stored)
		r.noteCredResult(credential, err)
		next.Refreshed = didRefresh
		if err != nil {
			next.Error = err.Error()
			return next, credential, err
		}
		account, ok := refreshed.Account(refreshed.SourcePath(r.store))
		if !ok {
			next.Error = "account has no access token"
			return next, credential, nil
		}
		r.replace(account)
		next.AuthValid = true
		details, err := accounts.FetchCodexUsageDetails(ctx, r.client, account)
		if err != nil {
			next.Error = err.Error()
			return next, account, err
		}
		next.PlanType = details.PlanType
		next.Windows = details.Windows
		next.Credits = details.Credits
		next.ComplimentaryReset = details.ComplimentaryReset
		next.UsageFresh = true
		return next, account, nil
	})
	if !live && status.ID == "" {
		base.AuthChecked = false
		base.UsageObservation = status.UsageObservation
		return base
	}
	status.Active = base.Active
	return status
}

func (r *AccountRef) keyedAPIUsageStatus(ctx context.Context, stored accounts.StoredCodexAccount, status AccountUsageStatus) AccountUsageStatus {
	account, ok := stored.Account(stored.SourcePath(r.store))
	if !ok {
		status.Error = "API-key account has no credential"
		return status
	}
	if unknown, _ := ctx.Value(unknownAPIKeyUpstreamsKey{}).(bool); unknown && account.Provider != accounts.ProviderQwenToken {
		// No authorized endpoint means no collection attempt. Even a no-op
		// claim would consume the daemon's budget and overwrite its facts.
		return r.uncollectedAPIKeyStatus(account, status)
	}
	observed, fresh := r.collectProviderUsage(ctx, account, func() (AccountUsageStatus, accounts.Account, error) {
		return r.keyedAPIUsageStatusLive(ctx, stored, status), account, nil
	})
	if !fresh {
		if !observed.AuthChecked {
			observed.AccountStatus = status.AccountStatus
		}
		observed.ID = status.ID
		observed.Provider = status.Provider
		observed.AuthMode = status.AuthMode
		observed.Label = status.Label
		observed.Source = status.Source
		observed.Active = status.Active
		if observed.PlanType == "" {
			observed.PlanType = status.PlanType
		}
	}
	return observed
}

// Collection records are atomically replaced, so a display-only read needs
// neither the writer lock nor a claim. Never reuse another credential's data.
func (r *AccountRef) uncollectedAPIKeyStatus(account accounts.Account, status AccountUsageStatus) AccountUsageStatus {
	status.ProviderHealth = "not checked"
	status.UsageFresh = false
	status.UsageObservation = &accounts.ObservationMeta{State: accounts.ObservationUnknown}
	body, err := os.ReadFile(usageCollectionPath(r.store, account))
	if err != nil {
		return status
	}
	var record usageCollectionRecord
	if json.Unmarshal(body, &record) != nil || record.CredentialKey != usageWindowsCredentialKey(account) || record.Status == nil {
		return status
	}
	cached := *record.Status
	cached.ID = status.ID
	cached.Provider = status.Provider
	cached.AuthMode = status.AuthMode
	cached.Label = status.Label
	cached.Source = status.Source
	cached.Active = status.Active
	cached.UsageFresh = false
	meta := record.Meta
	if meta.State == accounts.ObservationFresh {
		meta.State = accounts.ObservationStale
	}
	cached.UsageObservation = &meta
	return cached
}

// The adapter's ordinary identity/read operation stays intact inside one
// optional collection attempt. No response is normalized through Claude code.
func (r *AccountRef) sourceUsageStatus(ctx context.Context, client *http.Client, owner OAuthAccountSource, source OAuthUsageSource, account accounts.Account, base AccountUsageStatus) AccountUsageStatus {
	status, live := r.collectProviderUsage(ctx, account, func() (AccountUsageStatus, accounts.Account, error) {
		status := base
		refreshed, err := owner.RefreshAccount(ctx, client, account)
		if err == nil && account.Provider == accounts.ProviderQwenOAuth {
			refreshed, err = r.publishQwenSubscriptionAccount(ctx, refreshed)
		}
		if err != nil {
			status.Error = err.Error()
			return status, account, err
		}
		status.AuthValid = true
		if account.Provider != accounts.ProviderQwenOAuth {
			r.replace(refreshed)
		}
		account = refreshed
		if source == nil {
			// Local renewal checks stored token material. It does not
			// establish that the provider currently accepts inference.
			status.AuthChecked = false
			status.AuthValid = false
			status.ProviderHealth = "stored"
			status.PlanType = "subscription"
			return status, account, err
		}
		if identity, ok := source.(OAuthIdentityUsageSource); ok {
			var email string
			email, status.PlanType, status.Windows, err = identity.FetchUsageIdentity(ctx, client, account)
			if email != "" {
				status.Email = email
				status.AccountIdentity = email
			}
			if err != nil {
				status.QuotaStatus = "unavailable"
				if errors.Is(err, qwensubscription.ErrQuotaLoginRequired) {
					status.QuotaStatus = "login needed"
				}
			}
		} else {
			status.PlanType, status.Windows, err = source.FetchUsage(ctx, client, account)
		}
		status.QuotaUsageKnown = len(status.Windows) > 0
		status.UsageFresh = err == nil
		if err != nil && status.QuotaStatus == "" {
			status.Error = err.Error()
		}
		return status, account, err
	})
	if !live {
		if !status.AuthChecked {
			status.AccountStatus = base.AccountStatus
			status.AuthChecked = false
		}
		status.ID = base.ID
		status.Provider = base.Provider
		status.AuthMode = base.AuthMode
		status.Source = base.Source
		status.Active = base.Active
		status.UsageFresh = false
	}
	return status
}

func (r *AccountRef) knownCredentialSnapshot(provider accounts.Provider, id string) (accounts.Account, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, candidate := range r.accounts {
		if sameCredentialProvider(candidate.Provider, provider) && candidate.ID == id {
			return candidate, true
		}
	}
	return accounts.Account{}, false
}

// Use the serving mutation boundary to publish before redeeming a single-use
// OAuth grant and invalidate other workers' credential snapshots.
func (r *AccountRef) refreshClaudeCredentialDetails(ctx context.Context, profile agentclaude.Profile) (accounts.Account, *agentclaude.CredentialInfo, bool, error) {
	account, credential, needsRefresh, err := r.claudeStore.CredentialRefreshState(ctx, profile, time.Now())
	if err != nil || !needsRefresh {
		return account, credential, false, err
	}
	var didRefresh bool
	err = WithAccountDiskMutationPublication(ctx, r.store.StoreDir(), func(publish func() error) error {
		var refreshErr error
		account, credential, didRefresh, refreshErr = r.claudeStore.RefreshCredentialDetailsIfExpiredBeforeRefresh(ctx, r.client, profile, publish)
		return refreshErr
	})
	return account, credential, didRefresh, err
}
