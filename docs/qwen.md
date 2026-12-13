# Qwen accounts and quota

The OpenAI-compatible `/qwen/v1` route pools Qwen.ai subscriptions, Alibaba
Token Plan, and Coding Plan accounts. It prefers an eligible subscription,
then tries accounts that can serve the requested model.

## Enroll accounts

Select the server before enrollment.

```sh
sr qwen subscription login work
sr add-key --provider qwen --backend token-plan
sr add-key --provider qwen --backend coding-plan
```

The subscription login uses Qwen's device authorization. Give each account a
distinct label. Use `sr qwen subscription list` to see its verified membership.

For backend-specific access, use `/qwen-oauth/v1` or `/qwen-token/v1`.
Token Plan also supports Messages at `/qwen-anthropic`. Choose the protocol
in client settings. The v2 catalog supplies model-specific settings for
clients that support it.

## Read quota

`sr status` reports usage and reset windows each plan exposes. Supply optional
quota authorization to see more detail.

### Qwen.ai subscription

`sr qwen subscription quota-login <label>` opens an isolated Firefox profile.
Complete sign-in and close that browser. The command uses `sqlite3` to read
the session and validates it against the enrolled account. The quota session
has broader account privileges than inference, so keep it with the selected
server. Use `quota-logout <label>` to remove the quota authorization.

### Token Plan

For one-time browser authorization, run `sr qwen login <account>`. For
automatic renewal, pass `--access-key-file` with a private JSON file containing
`access_key_id` and `access_key_secret`. Alibaba's
[Token Plan permissions](https://www.alibabacloud.com/help/en/model-studio/token-plan-permissions-and-usage#tppu-h-access)
describe the required quota access. Token issuance also requires
`modelstudio:GenerateCLIAccessToken`.

This authorization supplies quota telemetry. The model API key independently
authenticates inference.
