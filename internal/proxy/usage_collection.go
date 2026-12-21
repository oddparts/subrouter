package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/fsutil"
)

// Optional Claude usage and grant reads share one endpoint and one budget.
// Passive Messages headers remain immediate observations, not extra polls.
const claudeUsageCollectionInterval = 10 * time.Minute

type usageCollectionRecord struct {
	SubscriptionCredentialKey string                     `json:"subscription_credential_key,omitempty"`
	CredentialKey             string                     `json:"credential_key"`
	ClaimCredentialKey        string                     `json:"claim_credential_key,omitempty"`
	Meta                      accounts.ObservationMeta   `json:"observation"`
	ProviderRetryAt           time.Time                  `json:"provider_retry_at,omitzero"`
	Windows                   []accounts.UsageWindow     `json:"windows,omitempty"`
	Resets                    *accounts.LimitResetStatus `json:"limit_resets,omitempty"`
	Identity                  string                     `json:"identity,omitempty"`
	PlanType                  string                     `json:"plan_type,omitempty"`
	Status                    *AccountUsageStatus        `json:"status,omitempty"`
	Failures                  int                        `json:"failures,omitempty"`
}

func (r usageCollectionRecord) providerRetryDeadline() time.Time {
	if !r.ProviderRetryAt.IsZero() {
		return r.ProviderRetryAt
	}
	if r.Meta.RetrySource == "retry_after" || r.Meta.RetrySource == "provider_header" {
		return r.Meta.NextAttemptAt
	}
	return time.Time{}
}

type usageCollectionClaim struct {
	path            string
	resource        string
	started         time.Time
	providerRetryAt time.Time
	record          usageCollectionRecord
}

type usageCollectionDeferred struct{ meta accounts.ObservationMeta }

func (e *usageCollectionDeferred) Error() string {
	return "usage data collection deferred until " + e.meta.NextAttemptAt.UTC().Format(time.RFC3339)
}

// decideUsageCollection is pure. Expiry of a display value is not permission
// to bypass the last attempt, provider hold, or failure cadence.
func decideUsageCollection(now time.Time, record usageCollectionRecord) bool {
	return !now.Before(record.Meta.NextAttemptAt)
}

func (r *AccountRef) collectionClock() time.Time {
	if r.collectionNow != nil {
		return r.collectionNow()
	}
	return time.Now()
}

func usageCollectionPath(store accounts.CodexStore, account accounts.Account, resources ...string) string {
	resource := "usage"
	if len(resources) > 0 {
		resource = resources[0]
	}
	if store.Dir == "" {
		return ""
	}
	// The store directory is already tenant-scoped. The endpoint is explicit
	// so future optional resources cannot silently share a grant clock.
	identity := account.ID
	if account.Provider == accounts.ProviderClaude && filepath.IsAbs(account.Source) {
		identity = filepath.Clean(account.Source)
	}
	sum := sha256.Sum256([]byte(string(account.Provider) + "\x00" + identity + "\x00" + resource))
	return filepath.Join(store.StoreDir(), ".usage-throttle", hex.EncodeToString(sum[:])+".collection")
}

func withUsageCollectionRecord(path string, work func(*usageCollectionRecord) error) error {
	if path == "" {
		return errors.New("usage collection has no state directory")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	locked, err := lockAdmissionFile(file, true, true)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("usage observation claim is busy")
	}
	var record usageCollectionRecord
	if body, readErr := os.ReadFile(path); readErr == nil {
		if err := json.Unmarshal(body, &record); err != nil {
			return fmt.Errorf("decode usage observation claim: %w", err)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	if err := work(&record); err != nil {
		return err
	}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, body, 0o600)
}

func (r *AccountRef) claimUsageCollection(account accounts.Account, resources ...string) (*usageCollectionClaim, error) {
	resource := "usage"
	if len(resources) > 0 {
		resource = resources[0]
	}
	credentialKey := collectionCredentialKey(account, resource)
	var exhaustedAt time.Time
	if resource == "usage" || resource == "messages_probe" {
		exhaustedAt = r.exhaustedUsageObservedAt(account)
	}
	now := r.collectionClock()
	claim := &usageCollectionClaim{path: usageCollectionPath(r.store, account, resource), started: now, resource: resource}
	err := withUsageCollectionRecord(claim.path, func(record *usageCollectionRecord) error {
		if resource == "subscription" && !r.subscriptionCanonicalOwnerCurrent(account) {
			return errors.New("subscription credential changed")
		}
		if record.CredentialKey == credentialKey && record.Meta.State == accounts.ObservationFresh &&
			record.Meta.Failure == nil && record.Meta.RetrySource == "cadence" &&
			!record.Meta.ObservedAt.IsZero() && !record.Meta.ObservedAt.Before(record.Meta.AttemptedAt) &&
			exhaustedAt.After(record.Meta.AttemptedAt) {
			if next := record.Meta.AttemptedAt.Add(earlyResetProbeInterval); next.Before(record.Meta.NextAttemptAt) {
				record.Meta.NextAttemptAt = next
			}
		}
		claim.record = *record
		// The deadline belongs to the account. Measurements and failures belong
		// to the exact credential that produced them.
		oldMessagesAuthFailure := resource == "messages_probe" && record.CredentialKey != credentialKey &&
			record.Meta.Failure != nil && record.Meta.Failure.Kind == "authentication"
		oldSubscriptionGrant := resource == "subscription" && record.CredentialKey != credentialKey
		if retryAt := record.providerRetryDeadline(); oldSubscriptionGrant && retryAt.After(now) {
			return &usageCollectionDeferred{meta: accounts.ObservationMeta{
				State: accounts.ObservationCooldown, Source: string(account.Provider) + "_subscription",
				NextAttemptAt: retryAt, RetrySource: "retry_after",
			}}
		}
		if !oldMessagesAuthFailure && !oldSubscriptionGrant && !decideUsageCollection(now, *record) {
			meta := record.Meta
			if record.CredentialKey != credentialKey {
				meta = accounts.ObservationMeta{State: accounts.ObservationUnknown, Source: meta.Source, NextAttemptAt: meta.NextAttemptAt, RetrySource: meta.RetrySource}
			}
			return &usageCollectionDeferred{meta: meta}
		}
		if record.CredentialKey != credentialKey {
			*record = usageCollectionRecord{CredentialKey: credentialKey}
		}
		if resource == "messages_probe" {
			record.ClaimCredentialKey = credentialKey
			// A prior credential failure must not let rotation bypass this retry.
			if record.Meta.Failure != nil && record.Meta.Failure.Kind == "authentication" {
				record.Meta.Failure = nil
			}
		}
		record.Meta.AttemptedAt = now
		record.Meta.NextAttemptAt = now.Add(collectionDelay(account, nil, resource))
		record.Meta.RetrySource = "cadence"
		record.Meta.Source = string(account.Provider) + "_" + resource
		claim.record = *record
		return nil
	})
	return claim, err
}

func (r *AccountRef) completeUsageCollection(claim *usageCollectionClaim, account accounts.Account, windows []accounts.UsageWindow, resultErr error) accounts.ObservationMeta {
	now := r.collectionClock()
	meta := claim.record.Meta
	providerRetryAt := claim.providerRetryAt
	meta.Source = string(account.Provider) + "_" + claim.resource
	if resultErr == nil {
		meta.State = accounts.ObservationFresh
		meta.ObservedAt = now
		meta.Failure = nil
		// Messages probes can report quota windows from a 429 without its retry deadline.
		if claim.resource == "usage" {
			meta.NextAttemptAt = claim.started.Add(usageCollectionDelay(account, windows))
		}
	} else {
		meta.State = accounts.ObservationUnavailable
		meta.Failure = &accounts.ObservationFailure{Kind: "provider_error"}
		if authLikeUsageError(resultErr.Error()) {
			meta.Failure.Kind = "authentication"
			for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
				if strings.Contains(resultErr.Error(), fmt.Sprint(status)) {
					meta.Failure.HTTPStatus = status
					break
				}
			}
		}
		var throttle *agentclaude.UsageThrottleError
		if usageWindowsIsThrottle(resultErr) {
			meta.State = accounts.ObservationCooldown
			until := usageWindowsThrottleUntil(resultErr, now)
			if until.After(meta.NextAttemptAt) {
				meta.NextAttemptAt = until
			}
			meta.Failure = &accounts.ObservationFailure{HTTPStatus: 429, Kind: "rate_limit"}
			var codexThrottle *accounts.CodexUsageThrottleError
			if errors.As(resultErr, &codexThrottle) {
				if codexThrottle.RetryAt.After(providerRetryAt) {
					providerRetryAt = codexThrottle.RetryAt
				}
				if until.Equal(meta.NextAttemptAt) && codexThrottle.RetryAt.Equal(until) {
					meta.RetrySource = "retry_after"
				}
			}
			if errors.As(resultErr, &throttle) {
				if throttle.RetrySource == "provider_header" && throttle.RetryAt.After(providerRetryAt) {
					providerRetryAt = throttle.RetryAt
				}
				meta.Failure = throttle.Failure
				if meta.Failure == nil {
					meta.Failure = &accounts.ObservationFailure{HTTPStatus: 429, Kind: "rate_limit"}
				}
				if until.Equal(meta.NextAttemptAt) {
					meta.RetrySource = throttle.RetrySource
				}
			}
		}
		var subscriptionErr *accounts.SubscriptionHTTPError
		if errors.As(resultErr, &subscriptionErr) {
			meta.Failure = &accounts.ObservationFailure{HTTPStatus: subscriptionErr.StatusCode, Kind: "provider_error"}
			if subscriptionErr.Challenge {
				meta.Failure.Kind = "upstream_challenge"
			} else if subscriptionErr.StatusCode == http.StatusUnauthorized || subscriptionErr.StatusCode == http.StatusForbidden {
				meta.State, meta.Failure.Kind = accounts.ObservationPermission, "billing_access"
			}
		}
	}
	if claim.providerRetryAt.After(meta.NextAttemptAt) {
		meta.NextAttemptAt = claim.providerRetryAt
		meta.RetrySource = "provider_header"
	}
	credentialKey := collectionCredentialKey(account, claim.resource)
	_ = withUsageCollectionRecord(claim.path, func(record *usageCollectionRecord) error {
		if !record.Meta.AttemptedAt.Equal(claim.started) {
			return &usageCollectionDeferred{meta: record.Meta}
		}
		if record.CredentialKey != claim.record.CredentialKey && record.CredentialKey != credentialKey {
			// A rotated claim can inherit its original probe's deadline only.
			if claim.resource == "messages_probe" && record.ClaimCredentialKey == claim.record.CredentialKey &&
				providerRetryAt.After(now) {
				if providerRetryAt.After(record.ProviderRetryAt) {
					record.ProviderRetryAt = providerRetryAt
				}
				if claim.providerRetryAt.After(record.Meta.NextAttemptAt) {
					record.Meta.NextAttemptAt = claim.providerRetryAt
					record.Meta.RetrySource = "provider_header"
				}
				return nil
			}
			return &usageCollectionDeferred{meta: record.Meta}
		}
		if providerRetryAt.After(now) && providerRetryAt.After(record.ProviderRetryAt) {
			record.ProviderRetryAt = providerRetryAt
		}
		if resultErr == nil {
			record.Failures = 0
			record.Windows = append([]accounts.UsageWindow(nil), windows...)
			if claim.resource == "subscription" {
				record.Status = claim.record.Status
				if record.Status != nil && record.Status.Subscription != nil {
					record.Status.Subscription.ObservedAt = now
				}
			}
			if account.Provider == accounts.ProviderClaude && claim.resource == "usage" {
				record.Resets = r.claudeLimitResetStatus(account)
			}
		} else {
			record.Failures++
			backoff := collectionInterval(account.Provider, claim.resource) * time.Duration(1<<min(record.Failures-1, 3))
			if until := now.Add(backoff); until.After(meta.NextAttemptAt) {
				meta.NextAttemptAt = until
				meta.RetrySource = "local_backoff"
			}
		}
		record.Meta = meta
		record.CredentialKey = credentialKey
		return nil
	})
	return meta
}

// Failure metadata crosses process restarts without saving raw provider errors.
// A deferred authentication failure must still classify as a failed read.
type usageObservationFailureError struct{ failure accounts.ObservationFailure }

func (e *usageObservationFailureError) Error() string {
	if e.failure.HTTPStatus != 0 {
		return fmt.Sprintf("usage observation failed: HTTP %d", e.failure.HTTPStatus)
	}
	return "usage observation failed: unauthorized credential"
}

func (r *AccountRef) rememberUsageObservation(account accounts.Account, meta accounts.ObservationMeta, ownerRequired bool) {
	// Keep account replacement and metadata publication in the same lock
	// order as replace. An old worker cannot restore a removed login's error.
	r.mu.RLock()
	defer r.mu.RUnlock()
	found := false
	for _, current := range r.accounts {
		if current.ID != account.ID || !sameCredentialProvider(current.Provider, account.Provider) {
			continue
		}
		found = true
		if current.CredentialIdentity() != account.CredentialIdentity() {
			return
		}
		break
	}
	if ownerRequired && !found {
		return
	}
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	key := account.ID + "\x00" + string(account.Provider)
	if prior, ok := r.usageObservations[key]; ok && prior.AttemptedAt.After(meta.AttemptedAt) {
		return
	}
	if r.usageObservations == nil {
		r.usageObservations = map[string]accounts.ObservationMeta{}
	}
	r.usageObservations[key] = meta
}

func (r *AccountRef) fetchClaudeUsageWithBudget(ctx context.Context, client *http.Client, account accounts.Account) (windows []accounts.UsageWindow, fresh bool, meta accounts.ObservationMeta, resultErr error) {
	_, ownerRequired := r.knownCredentialSnapshot(account.Provider, account.ID)
	defer func() { r.rememberUsageObservation(account, meta, ownerRequired) }()
	release, slotErr := r.acquireUsageCollectionSlot(ctx, account.Provider)
	if slotErr != nil {
		return nil, false, accounts.ObservationMeta{State: accounts.ObservationUnavailable}, slotErr
	}
	defer release()
	resource := "usage"
	if r.claudeUsageScopeDeniedFor(ctx, account) {
		resource = "messages_probe"
	}
	claim, err := r.claimUsageCollection(account, resource)
	if err != nil {
		if claim != nil && claim.record.CredentialKey == usageWindowsCredentialKey(account) && claim.record.Meta.Failure != nil && claim.record.Meta.Failure.Kind == "authentication" {
			return nil, false, claim.record.Meta, &usageObservationFailureError{failure: *claim.record.Meta.Failure}
		}
		if claim != nil && claim.record.CredentialKey == usageWindowsCredentialKey(account) && !claim.record.Meta.ObservedAt.IsZero() {
			meta := claim.record.Meta
			if meta.State == accounts.ObservationFresh {
				meta.State = accounts.ObservationStale
			}
			if claim.record.Resets != nil {
				r.usageWindowsMu.Lock()
				if r.claudeLimitResets == nil {
					r.claudeLimitResets = map[string]claudeLimitResetEntry{}
				}
				r.claudeLimitResets[claudeSupplementalCacheKey(account)] = claudeLimitResetEntry{status: claim.record.Resets, at: claim.record.Meta.ObservedAt, requestStarted: claim.record.Meta.AttemptedAt, observedAt: claim.record.Meta.ObservedAt, lastGood: claim.record.Resets}
				r.usageWindowsMu.Unlock()
			}
			return append([]accounts.UsageWindow(nil), claim.record.Windows...), false, meta, err
		}
		var deferred *usageCollectionDeferred
		if errors.As(err, &deferred) {
			return nil, false, deferred.meta, err
		}
		return nil, false, accounts.ObservationMeta{State: accounts.ObservationUnavailable, Failure: &accounts.ObservationFailure{Kind: "coordination"}}, err
	}
	windows, fresh, fetchErr := r.fetchClaudeUsageWindowsReusingSupplementalWithFreshness(context.WithValue(ctx, usageCollectionOwnedKey{}, claim), client, account)
	meta = r.completeUsageCollection(claim, account, windows, fetchErr)
	return windows, fresh, meta, fetchErr
}

type usageCollectionOwnedKey struct{}
type usageCollectionRefreshKey struct{}

func usageCollectionRefresh(ctx context.Context) bool {
	refresh, _ := ctx.Value(usageCollectionRefreshKey{}).(bool)
	return refresh
}

func usageCollectionInterval(provider accounts.Provider) time.Duration {
	if provider == accounts.ProviderClaude {
		return claudeUsageCollectionInterval
	}
	return usageWindowsTTL
}

func usageCollectionDelay(account accounts.Account, windows []accounts.UsageWindow) time.Duration {
	interval := usageCollectionInterval(account.Provider)
	if account.AuthMode == accounts.AuthModeOAuth && (account.Provider == accounts.ProviderClaude || account.Provider == accounts.ProviderCodex) {
		for _, window := range windows {
			if window.ExtraUsage == nil && window.UsedPercent >= 100 {
				// Keep the collection deadline aligned with the early-reset probe.
				return min(interval, earlyResetProbeInterval)
			}
		}
	}
	return interval + time.Duration(sha256.Sum256([]byte(account.ID))[0]%60)*interval/600
}

func (r *AccountRef) exhaustedUsageObservedAt(account accounts.Account) time.Time {
	if account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth {
		return time.Time{}
	}
	now := time.Now()
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	var at time.Time
	entry := r.usageWindows[account.ID+"\x00"+string(account.Provider)]
	if entry.credentialKey == usageWindowsCredentialKey(account) {
		at = entry.passiveExhaustion.latest(entry.windows, now)
	}
	supplemental := r.claudeSupplemental[claudeSupplementalCacheKey(account)]
	if supplementalAt := supplemental.passiveExhaustion.latest(supplemental.windows, now); supplementalAt.After(at) {
		at = supplementalAt
	}
	return at
}

func (r *AccountRef) acquireUsageCollectionSlot(ctx context.Context, provider accounts.Provider) (func(), error) {
	r.usageWindowsMu.Lock()
	allowed := r.optionalCollectionAllowed
	if r.usageCollectionSlots == nil {
		r.usageCollectionSlots = map[accounts.Provider]chan struct{}{}
	}
	slot := r.usageCollectionSlots[provider]
	if slot == nil {
		width := accountFetchConcurrency
		if provider == accounts.ProviderClaude {
			width = 1
		}
		slot = make(chan struct{}, width)
		r.usageCollectionSlots[provider] = slot
	}
	r.usageWindowsMu.Unlock()
	if allowed != nil && !allowed() {
		return nil, errors.New("usage collection unavailable on retiring worker")
	}
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-slot }
	if allowed != nil && !allowed() {
		release()
		return nil, errors.New("usage collection unavailable on retiring worker")
	}
	return release, nil
}

func (r *AccountRef) clearUsageCollectionState(account accounts.Account) {
	for _, resource := range []string{"usage", "messages_probe", "subscription"} {
		path := usageCollectionPath(r.store, account, resource)
		if path == "" {
			continue
		}
		_ = withUsageCollectionRecord(path, func(record *usageCollectionRecord) error {
			// Cleanup from a retiring snapshot cannot revoke a newer worker's
			// replacement grant or its already-published provider deadline.
			if record.CredentialKey == "" || record.CredentialKey == collectionCredentialKey(account, resource) {
				retryAt := record.providerRetryDeadline()
				*record = usageCollectionRecord{}
				if resource == "subscription" && retryAt.After(r.collectionClock()) {
					record.ProviderRetryAt = retryAt
				}
			}
			return nil
		})
	}
}
