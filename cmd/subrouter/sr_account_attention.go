package main

import "oddparts.dev/subrouter/internal/accounts"

// These hints describe existing account evidence. A revoked credential alone
// does not establish whether its subscription expired.
func usageAccountAttention(row srUsageRow) (code, message string) {
	if row.ended {
		return "subscription_expired", "Configured subscription access has expired. Renew the subscription and update this account's configured end date on Subrouter."
	}
	if usageProvider(row) != accounts.ProviderClaude || row.revokedSince.IsZero() {
		return "", ""
	}
	if row.revokedKind == "org_oauth_disallowed" {
		return "organization_oauth_disabled", "The upstream organization disallows OAuth access. Check the organization's access policy or use an allowed account type on Subrouter."
	}
	return "credential_revoked", "Upstream credential revoked. Check subscription renewal or reauthorize this account on Subrouter."
}
