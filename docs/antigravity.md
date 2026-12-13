# Antigravity (AGY) routed profiles

The Antigravity adapter pools Google OAuth accounts on the server. Its
`/antigravity` route speaks Cloud Code for Google subscriptions. AGY's custom
endpoints in API-key mode use the Gemini API.
[AGY settings](https://antigravity.google/docs/settings/?tab=cli#custommodelsconfig-and-gcp)

## Enroll accounts

Select the target Subrouter server, then import an OAuth credential file:

```sh
sr agy add <label> --credential-file <path>
```

The JSON must contain a refresh token issued for Antigravity. Supply
`oauth_client_id` and `oauth_client_secret` for the OAuth client that issued
the grant. You can also set `SUBROUTER_ANTIGRAVITY_CLIENT_ID` and
`SUBROUTER_ANTIGRAVITY_CLIENT_SECRET` in the enrollment environment.
Subrouter validates the grant and stores its client binding with the account.

Use a different label for each grant. Run `sr status` to inspect the pool.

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
