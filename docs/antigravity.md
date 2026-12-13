# Antigravity (AGY) routed profiles

The Antigravity adapter pools Google OAuth accounts on the server. Its
`/antigravity` route speaks Cloud Code for Google subscriptions. AGY's custom
endpoints in API-key mode use the Gemini API.
[AGY settings](https://antigravity.google/docs/settings/?tab=cli#custommodelsconfig-and-gcp)

## Enroll accounts

1. Sign in to a Google account using `agy`.
2. Run `sr agy add <label>` with the intended server selected. This imports
   the current AGY login into the selected server. On macOS, the client
   reads that login from Keychain during enrollment.
3. Sign in to the next account and repeat with a different label.
4. Run `sr status` and confirm each verified email appears as its own profile.

## Routing and quota

The server routes using explicit enrollments in its pool. Configure native
AGY in its own client settings.

Subrouter keeps session affinity and bounds retries after authentication or
rate-limit errors. A transient 429 can trigger failover for the current
request. An authoritative account-wide limit removes the account from later
selection until it can be used again.

Cloud Code's `retrieveUserQuotaSummary` is a weekly/model-family summary, not a
guarantee that every generation allocation is available. A generation can
still return `429 RESOURCE_EXHAUSTED` for a model or session while `sr status`
shows remaining quota. Subrouter records the redacted upstream reason and tries
the other pooled account once within the request budget; if both accounts are
rejected, the upstream error is returned rather than hidden or retried without
bound.
