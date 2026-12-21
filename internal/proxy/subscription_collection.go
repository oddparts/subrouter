package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const subscriptionCollectionInterval = time.Hour
const subscriptionMaxAge = 24 * time.Hour

func collectionCredentialKey(account accounts.Account, resource string) string {
	key := usageWindowsCredentialKey(account)
	if resource != "subscription" {
		return key
	}
	sum := sha256.Sum256([]byte(key + "\x00" + account.AccountID))
	return hex.EncodeToString(sum[:])
}

func collectionInterval(provider accounts.Provider, resource string) time.Duration {
	if resource == "subscription" {
		return subscriptionCollectionInterval
	}
	return usageCollectionInterval(provider)
}

func collectionDelay(account accounts.Account, windows []accounts.UsageWindow, resource string) time.Duration {
	if resource != "subscription" {
		return usageCollectionDelay(account, windows)
	}
	interval := subscriptionCollectionInterval
	return interval + time.Duration(sha256.Sum256([]byte(account.ID))[0]%60)*interval/600
}

func subscriptionProvider(provider accounts.Provider) bool {
	return provider == accounts.ProviderCodex || provider == accounts.ProviderClaude || provider == accounts.ProviderKimi
}

func (r *AccountRef) subscriptionRecord(account accounts.Account, resource string) (usageCollectionRecord, bool) {
	var record usageCollectionRecord
	path := usageCollectionPath(r.store, account, resource)
	if path == "" {
		return record, false
	}
	file, err := os.Open(path)
	if err != nil {
		return record, false
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil || len(body) > 64<<10 || json.Unmarshal(body, &record) != nil {
		return usageCollectionRecord{}, false
	}
	return record, record.CredentialKey == collectionCredentialKey(account, resource)
}

func (r *AccountRef) subscriptionTelemetryRetry(account accounts.Account) time.Time {
	key := usageWindowsFailureKey(account.ID + "\x00" + string(account.Provider))
	r.usageWindowsMu.Lock()
	retryAt := r.usageWindowsFailures[key].retryAt
	r.usageWindowsMu.Unlock()
	file, err := os.Open(usageThrottleStatePath(r.store, key))
	if err == nil {
		defer file.Close()
		var saved durableUsageThrottle
		if json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&saved) == nil && saved.SchemaVersion == usageThrottleStateSchemaVersion && saved.CacheKey == key && saved.RetryAt.After(retryAt) {
			retryAt = saved.RetryAt
		}
	}
	for _, resource := range []string{"usage", "messages_probe", "subscription"} {
		record, owned := r.subscriptionRecord(account, resource)
		if until := record.providerRetryDeadline(); (owned || resource == "subscription") && until.After(retryAt) {
			retryAt = until
		}
	}
	return retryAt
}

func (r *AccountRef) withSubscriptionMetadata(statuses []AccountUsageStatus) []AccountUsageStatus {
	if r == nil {
		return statuses
	}
	out := append([]AccountUsageStatus(nil), statuses...)
	all, _ := r.Snapshot()
	byKey := make(map[string]accounts.Account, len(all))
	for _, account := range all {
		byKey[string(accountProviderOrCodex(account))+"\x00"+account.ID] = account
	}
	now := r.collectionClock()
	for i := range out {
		row := &out[i]
		provider := row.Provider
		if provider == accounts.ProviderAntigravity {
			row.SubscriptionObservation = &accounts.ObservationMeta{State: accounts.ObservationUnsupported, Source: "antigravity_subscription"}
			continue
		}
		resource := "subscription"
		if provider == accounts.ProviderQwenToken || provider == accounts.ProviderQwenAnthropic {
			resource = "usage"
		} else if !subscriptionProvider(provider) || row.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		row.Subscription = nil
		row.SubscriptionObservation = &accounts.ObservationMeta{State: accounts.ObservationUnknown, Source: string(provider) + "_subscription", Failure: &accounts.ObservationFailure{Kind: "not_collected"}}
		account, ok := byKey[string(provider)+"\x00"+row.ID]
		if !ok || !r.subscriptionOwnerCurrent(account) {
			continue
		}
		retryAt := r.subscriptionTelemetryRetry(account)
		record, ok := r.subscriptionRecord(account, resource)
		if resource == "usage" && (record.SubscriptionCredentialKey == "" || record.SubscriptionCredentialKey != r.qwenSubscriptionCredentialKey(account.ID)) {
			ok = false
		}
		if !ok {
			if retryAt.After(now) {
				row.SubscriptionObservation = &accounts.ObservationMeta{State: accounts.ObservationCooldown, Source: string(provider) + "_subscription", NextAttemptAt: retryAt, RetrySource: "retry_after"}
			}
			continue
		}
		meta := record.Meta
		if retryAt.After(now) {
			meta.State, meta.RetrySource = accounts.ObservationCooldown, "retry_after"
			if retryAt.After(meta.NextAttemptAt) {
				meta.NextAttemptAt = retryAt
			}
		}
		row.SubscriptionObservation = &meta
		if record.Status == nil || record.Status.Subscription == nil {
			continue
		}
		info := *record.Status.Subscription
		if info.ObservedAt.IsZero() || now.Sub(info.ObservedAt) > subscriptionMaxAge {
			if meta.State == accounts.ObservationFresh {
				meta.State = accounts.ObservationStale
			}
			continue
		}
		row.Subscription = &info
		if resource == "usage" && meta.State != accounts.ObservationCooldown {
			meta = accounts.ObservationMeta{State: accounts.ObservationFresh, Source: info.Source, ObservedAt: info.ObservedAt}
		}
		if meta.State == accounts.ObservationFresh && now.Sub(info.ObservedAt) >= subscriptionCollectionInterval {
			meta.State = accounts.ObservationStale
		}
	}
	return out
}

func (r *AccountRef) subscriptionOwnerCurrent(account accounts.Account) bool {
	diskGeneration, err := readAccountDiskGeneration(r.store.StoreDir())
	r.mu.RLock()
	unchanged := err == nil && diskGeneration == r.diskGeneration
	r.mu.RUnlock()
	current, ok := r.knownCredentialSnapshot(account.Provider, account.ID)
	if !unchanged || !ok || current.CredentialIdentity() != account.CredentialIdentity() || current.AccountID != account.AccountID {
		return false
	}
	return r.subscriptionCanonicalOwnerCurrent(account)
}

func (r *AccountRef) subscriptionCanonicalOwnerCurrent(account accounts.Account) bool {
	if account.Provider == accounts.ProviderCodex {
		stored, found, err := r.store.FindStored(account.ID)
		if err != nil {
			return false
		}
		if found {
			canonical, valid := stored.Account(stored.SourcePath(r.store))
			return valid && canonical.CredentialIdentity() == account.CredentialIdentity() && canonical.AccountID == account.AccountID
		}
	}
	return true
}

func (r *AccountRef) refreshSubscriptionMetadata(ctx context.Context) {
	if r == nil || r.store.Dir == "" || r.collectionLifecycle.Load().Retired() {
		return
	}
	r.usageWindowsMu.Lock()
	allowed := r.optionalCollectionAllowed
	r.usageWindowsMu.Unlock()
	if allowed != nil && !allowed() {
		return
	}
	if _, _, err := r.reloadIfDiskGenerationChanged(ctx); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ctx, stop := r.collectionLifecycle.Load().collectionContext(ctx)
	defer stop()
	all, _ := r.Snapshot()
	jobs := make(chan accounts.Account)
	var workers sync.WaitGroup
	for range min(accountFetchConcurrency, len(all)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for account := range jobs {
				if ctx.Err() == nil && (allowed == nil || allowed()) {
					r.collectSubscriptionMetadata(ctx, account)
				}
			}
		}()
	}
	for _, account := range all {
		if !subscriptionProvider(account.Provider) || account.AuthMode != accounts.AuthModeOAuth || account.Token == "" {
			continue
		}
		select {
		case jobs <- account:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	workers.Wait()
}

func (r *AccountRef) collectSubscriptionMetadata(ctx context.Context, account accounts.Account) {
	lock, err := lockAccountImportTransaction(ctx, r.store.StoreDir())
	if err != nil {
		return
	}
	if !r.subscriptionOwnerCurrent(account) || r.subscriptionTelemetryRetry(account).After(r.collectionClock()) {
		_ = lock.Close()
		return
	}
	claim, err := r.claimUsageCollection(account, "subscription")
	_ = lock.Close()
	if err != nil {
		return
	}
	info, fetchErr := accounts.FetchSubscriptionMetadata(ctx, r.client, account)
	if errors.Is(ctx.Err(), context.Canceled) || !r.subscriptionOwnerCurrent(account) || r.collectionLifecycle.Load().Retired() {
		return
	}
	publishCtx, stop := r.collectionLifecycle.Load().collectionContext(context.WithoutCancel(ctx))
	defer stop()
	publishCtx, cancel := context.WithTimeout(publishCtx, time.Second)
	defer cancel()
	lock, err = lockAccountImportTransaction(publishCtx, r.store.StoreDir())
	if err != nil {
		return
	}
	defer lock.Close()
	if !r.subscriptionOwnerCurrent(account) {
		return
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	owned := false
	for _, current := range r.accounts {
		if current.ID == account.ID && current.Provider == account.Provider && current.CredentialIdentity() == account.CredentialIdentity() && current.AccountID == account.AccountID {
			owned = true
			break
		}
	}
	if !owned {
		return
	}
	if fetchErr == nil {
		claim.record.Status = &AccountUsageStatus{Subscription: &info}
	}
	r.completeUsageCollection(claim, account, nil, fetchErr)
}

func (r *AccountRef) migrateSubscriptionCredentialState(previous, current accounts.Account) {
	if previous.Provider != accounts.ProviderCodex || previous.AccountID == "" || previous.AccountID != current.AccountID {
		return
	}
	_ = withUsageCollectionRecord(usageCollectionPath(r.store, current, "subscription"), func(record *usageCollectionRecord) error {
		if record.CredentialKey != collectionCredentialKey(previous, "subscription") {
			return nil
		}
		record.CredentialKey = collectionCredentialKey(current, "subscription")
		return nil
	})
}
