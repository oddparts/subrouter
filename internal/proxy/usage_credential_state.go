package proxy

import "oddparts.dev/subrouter/internal/accounts"

// migrateUsageCredentialState carries positive quota evidence across an
// in-place token refresh. The account-scoped telemetry cooldown is keyed
// independently, so it naturally survives this update. A full account reload
// calls invalidateReplacedAccountUsage instead, so a replacement login does
// not inherit the previous credential's state.
func (r *AccountRef) migrateUsageCredentialState(previous, current accounts.Account) {
	if r == nil || previous.ID != current.ID || previous.Provider != current.Provider ||
		previous.AuthMode != accounts.AuthModeOAuth || current.AuthMode != accounts.AuthModeOAuth {
		return
	}
	oldIdentity := previous.CredentialIdentity()
	newIdentity := current.CredentialIdentity()
	if oldIdentity == newIdentity || oldIdentity == "" || newIdentity == "" {
		return
	}
	cacheKey := current.ID + "\x00" + string(current.Provider)
	oldCredentialKey := usageWindowsCredentialKey(previous)
	newCredentialKey := usageWindowsCredentialKey(current)

	r.usageWindowsMu.Lock()
	if flightKey := r.usageWindowsLatest[cacheKey]; len(flightKey) > 0 {
		oldPrefix := cacheKey + "\x00" + oldCredentialKey + "\x00"
		if len(flightKey) >= len(oldPrefix) && flightKey[:len(oldPrefix)] == oldPrefix {
			// A usage request started under the old token must not publish
			// after the in-place refresh installs the new token.
			delete(r.usageWindowsLatest, cacheKey)
		}
	}
	// A changed refresh grant with the same access token is a repaired or
	// replaced credential, not a routine access-token renewal. Fence its old
	// in-flight request, but force a fresh observation for the new grant.
	if previous.Token == current.Token {
		r.usageWindowsMu.Unlock()
		return
	}
	if entry, ok := r.usageWindows[cacheKey]; ok &&
		(entry.credentialKey == "" || entry.credentialKey == oldCredentialKey) {
		entry.credentialKey = newCredentialKey
		r.usageWindows[cacheKey] = entry
	}
	if entry, ok := r.claudeLimitResets[claudeSupplementalCacheKey(previous)]; ok {
		r.claudeLimitResets[claudeSupplementalCacheKey(current)] = entry
	}
	if _, ok := r.claudeUsageScopeChecked[claudeSupplementalCacheKey(previous)]; ok {
		if r.claudeUsageScopeChecked == nil {
			r.claudeUsageScopeChecked = map[string]struct{}{}
		}
		r.claudeUsageScopeChecked[claudeSupplementalCacheKey(current)] = struct{}{}
	}
	if _, ok := r.claudeUsageScopeDenied[claudeSupplementalCacheKey(previous)]; ok {
		if r.claudeUsageScopeDenied == nil {
			r.claudeUsageScopeDenied = map[string]struct{}{}
		}
		r.claudeUsageScopeDenied[claudeSupplementalCacheKey(current)] = struct{}{}
	}
	r.usageWindowsMu.Unlock()
	_ = v2HistoryFor(r.store, current).migrate(previous, current)
	for _, resource := range []string{"usage", "messages_probe"} {
		_ = withUsageCollectionRecord(usageCollectionPath(r.store, current, resource), func(record *usageCollectionRecord) error {
			if resource == "messages_probe" && record.Meta.Failure != nil && record.Meta.Failure.Kind == "authentication" {
				return nil
			}
			if record.CredentialKey == oldCredentialKey {
				record.CredentialKey = newCredentialKey
			}
			return nil
		})
	}
	r.migrateSubscriptionCredentialState(previous, current)
}
