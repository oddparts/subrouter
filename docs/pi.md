# Native model routing for pi

Use your existing pool bearer token and the server URL with `/api/v2`
appended. The server advertises `api_v2: true` on `/_subrouter/health`.
Check that first on an older server. Read `GET /api/v2/openapi.json` for
the supported operations and `GET /api/v2/capabilities` for client interfaces.
Use a key scoped to the intended pool. See the [v2 reference](api-v2.md)
for available routes and access limits.

## Integrating pi-ai

The [OpenAPI document](../internal/proxy/v2.openapi.json) describes the
released surface. Use the existing pool URL, such as
`https://subrouter.example/api/v2`. Pass the bearer credential in a
header. Never put the credential in a query string.

1. Read the `data` array from `GET /models`. Group rows by `(api, base_path)`
   when registering SDK clients. Display one picker entry per canonical ID.
2. Join the SDK base with string concatenation after trimming a trailing slash
   from the configured base. A leading slash passed to `new URL` would drop
   `/api/v2`. OpenAI appends the operation directly. Anthropic adds its own
   `/v1` and may send `?beta=true`.
3. Forward the caller's session ID in `X-Subrouter-Session`. Omit account,
   preferred account, provider and model override headers. Keep previous
   reasoning and tool history intact across turns. Never resume a broken
   stream by trying a different backend.
4. Index `GET /usage` by `accounts[].id`. Join each model's `quota[]` to
   the matching account and window using `account_id` and `window_id`.
   Use the opaque ID itself in the UI. A serving account can have zero
   remaining quota. There is no separate display label.

For example, this native body goes to `POST /c/openai/chat/completions`
relative to the v2 base.

```json
{"model":"k3","stream":true,"messages":[{"role":"user","content":"Hello"}]}
```

## Choose a model

Read `GET /api/v2/models` and select a row by ID or alias. Store the canonical
ID. Append the row's `base_path` to the v2 base for the SDK. For direct HTTP
use its `path` instead. Send the ID as `model` in the native request, set
`stream` to true and send `X-Subrouter-Session` on each turn.

| pi API | SDK base suffix | SDK appends |
| --- | --- | --- |
| openai-completions | /c/openai | /chat/completions |
| openai-responses | /c/openai | /responses |
| anthropic-messages | /c/anthropic | /v1/messages |

For example, `k3` and `qwen4-max` use `POST /api/v2/c/openai/chat/completions`.
Use the catalog's compatibility settings on each model. Set the system role
when developer messages are unsupported. Qwen uses `enable_thinking`. Apply
`settings.body` to native requests. Null limits mean unknown.

When present, `profile.summary` has a source and verification date. Compare
models using the `api_reference` rates per million uncached input and output
tokens. They are USD API list prices, including on subscription routes, not
what the selected account pays. Match the input-token band when comparing
long prompts. Subscription quota is separate; missing pricing means unknown.

For Codex, `context_window` is the smallest maximum advertised by any
eligible account. If an account omits `max_context_window`, its default
window counts as its limit. When a provider's model list omits
`context_window` (as Alibaba's Token Plan does for Qwen, DeepSeek, and GLM),
Subrouter fills it from `limit.context` on the matched models.dev profile
row. A window the provider reports itself always wins; `null` still means
unknown.

Subrouter checks each credential's catalog, caches complete results for 30
seconds and retries partial discovery after three seconds. A missing model
can trigger an earlier refresh. Keep saved selections when `partial` is true.
Recheck with `If-None-Match` using the previous ETag. Legacy provider and
Claude Code paths keep their existing behaviour.

## Read accounting

Use pi-ai's `onResponse` hook for `X-Subrouter-Account-ID` and
`X-Subrouter-Request-ID`. Capture the final `subrouter` object with
`onProviderStreamEvent` before normalization. Chat sends it on the final
empty-choices chunk before `[DONE]`. Messages and Responses carry it in
the terminal event. A broken stream ends in an error. Treat an EOF without
a terminal event as a failure.

The terminal event's `subrouter` field has this shape. Values are illustrative.

```json
{
  "request_id": "example",
  "account_id": "k7m4xp2n",
  "cost": {"kind": "unknown", "debits": []}
}
```

The SDK's normalized message can discard this field. The HTTP header
`X-Subrouter-Cost: pending` means the final event carries the result.
For an HTTP error read `error.code` and the sibling `subrouter` object.
Honor `Retry-After` on quota errors. The first test build can also send
a 503 with this header when it detects an exhausted pool before sending.

Account IDs are opaque eight-character strings. A local refusal can have
no account and `no_charge`. An API credit estimate carries its unit and
source. Subscription debits without an attributable price are `unknown`.
Do not count unknown as zero or convert token counts to plan percentages.

If capabilities include `GET /requests/{request_id}`, retain the private
`X-Subrouter-Receipt-Proof` from the response in memory and send it with
the same authentication to look up a missing final receipt. Never log it.
If `GET /events` is available, use its notifications to recheck the catalog
and usage. A `resync` event means refresh both.

Read `GET /api/v2/usage` alongside discovery or on its own. Pool callers
share the same model discovery as `GET /models`. Both reuse recent results.
Both endpoints share the usage sweep and wait up to five seconds for
quota readings. For a cache-only read use `GET /usage?snapshot=1`.
A null `models` field means support is unknown. The catalog is partial
when discovery fails for a serving account. Disabled accounts and those
requiring login are excluded from discovery.
Each account has one state, its pool, plan, models and measured windows.
Recent history contains up to 60 observations per window from the last
hour, retained with the credential-bound usage snapshot. Compare rates only
within one reset period. Quota exhaustion leaves account state unchanged.

Use `error.code` to distinguish `insufficient_quota` with Retry-After,
`rate_limit_exceeded` for temporary throttling, `context_length_exceeded`
for compaction, and `model_not_found` for an unknown model.

## Acceptance

Run the controlled tests from the checkout with Go 1.26.11.

```sh
go test ./internal/proxy -run '^(TestPi|TestV2)' -count=1
```

## Google models

Enroll a subscription with [sr agy add](antigravity.md#enroll-accounts)
or use `sr add-key --provider gemini` for a Gemini Developer API key.
The two sources can coexist. Pool clients keep using the same
Subrouter credential. Google's [Antigravity terms](https://antigravity.google/terms)
restrict using a subscription for external inference. Access may be suspended.

Read `GET /api/v2/models` for the exact IDs available to the current tenant.
With both sources enrolled, bare Gemini IDs select the subscription and
IDs ending in `-api` select a paid key. A model available only on the key
is then listed with the suffix. With just one source, use bare IDs.

To constrain a client to one source, list its models at
`/api/v2/p/antigravity/models` or `/api/v2/p/gemini/models`. Use the returned
model ID and operation path. Each scope offers Messages and Responses
and ignores accounts outside that provider.

The server flag `--gemini-paid-fallback` allows a matching API key to
take over after a confirmed subscription quota refusal. This affects every
pool on that server. It defaults to off. With fallback enabled, use the
listed `-subscription` variant to stay on the subscription. A temporary
throttle alone does not authorize paid fallback.

| Client | Connection |
| --- | --- |
| Pi | Use the catalog's Messages path, `/api/v2/c/anthropic/v1/messages`. |
| Claude Code | Use `/api/v2/c/claude-code` or the existing `/claude-code` mount and choose a `claude-sr.google.*` alias in the gateway picker. |
| Codex | Use `/api/v2/c/openai` as the provider base with the Responses wire API. The Google picker reads `/models`. The client sends turns to `/responses` over HTTP or WebSocket. |
| Stock AGY | Set `AGY_LLM_GATEWAY_URL` to the server origin plus `/api/v2/c/google` and supply the pool credential as `AGY_LLM_GATEWAY_API_KEY` through your secret manager. Leave the wire protocol at its Gemini default. |

AGY appends `/v1beta/models` for discovery and
`/v1beta/models/{model}:streamGenerateContent?alt=sse` for a streamed turn.
The same path with `:generateContent` returns JSON. Start AGY directly.
The `sr agy` command manages accounts only.

The v2 Pi harness discovers Google models through the same catalog as
other providers. Select `subrouter/<model-id>` in Pi.

Codex WebSocket continuation is local to one connection and model. Send
full history on a new connection or over HTTP. Function tools are supported.
Codex-specific server tools, namespaces and custom tools are omitted when
offered automatically. They cannot be forced through the Google adapter.
