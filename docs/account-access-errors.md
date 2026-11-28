# Claude account access failures

A valid Subrouter client key can reach a pooled Claude account whose access
Anthropic has revoked. Subscription expiry is one possible cause. A revoked
token alone does not establish the billing reason.

After permitted account recovery finishes, recognized Claude OAuth revocation
or organization-policy failures return HTTP 503 with error code
`upstream_account_unavailable`. The message directs the operator to check
subscription renewal or server-account authorization. It does not ask the
client to log in again. `X-Should-Retry: false` prevents a blind SDK retry loop.
The original provider status is retained in `X-Subrouter-Upstream-Status`, and
the provider request ID remains in the error response for diagnosis.

Gateway client authentication failures still return 401. API keys and
unclassified upstream errors retain their existing behavior. Inference errors
omit private saved account labels. Authorized account status identifies the
account and its next action.

`sr server status` and `sr status --json` distinguish configured access expiry,
credential revocation and organization OAuth policy. JSON includes optional
`action_code` and `action_message` fields. These hints use saved evidence;
rendering them does not poll quota or billing endpoints.

Renew the subscription first when it has expired. Reauthorize the account on
Subrouter if access remains rejected. When a configured access end date has
passed, update that date after restoring access. A successful renewal does not
necessarily require a new client login.
