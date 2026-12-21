# Subrouter API v2

Check the running server's `GET /api/v2/capabilities` before enabling an
operation. The first private pi test build exposes nine operations. This
[OpenAPI document](../internal/proxy/v2.openapi.json) covers the full interface
in this checkout. See [pi integration](pi.md) for native clients and
[sr migration](sr-v2.md) for command-line usage. The [retirement guide](api-v2-migration.md) tracks remaining legacy dependencies.

Configure one base URL ending in `/api/v2`. A client reads `GET /models`, chooses
an ID and sends a native request to the advertised path. It can read `GET /usage`
independently. Neither call requires a provider selector, a CLI user agent or
a request to a management endpoint.

## Client interfaces and provider selection

| Base under /api/v2 | What the caller selects | Example request |
| --- | --- | --- |
| `/c/openai` | OpenAI protocol, automatic routing | `POST /c/openai/chat/completions` |
| `/c/anthropic` | Anthropic protocol, automatic routing | `POST /c/anthropic/v1/messages` |
| `/c/claude-code` | Claude Code compatibility, including translation | `POST /c/claude-code/v1/messages` |
| `/p/openai` | OpenAI Platform only | `POST /p/openai/responses` |
| `/p/codex` | Codex subscriptions only | `POST /p/codex/responses` |
| `/c/google` | Stock AGY gateway | `GET /c/google/v1beta/models` |
| `/p/antigravity` | Google subscription only | `POST /p/antigravity/v1/messages` |
| `/p/gemini` | Gemini Developer API keys only | `POST /p/gemini/responses` |
| `/p/kimi` | Kimi only | `POST /p/kimi/chat/completions` |

`/c` means client interface. Pick the interface the caller speaks and let
Subrouter choose a provider. Only interfaces explicitly advertised as
compatibility adapters translate protocols. OpenAI and Anthropic keep their
native request and event formats. Pi uses the automatic catalog at `/models`.
Google models advertise Messages in the automatic catalog and also accept
Responses. See [Google routes](pi.md#google-routes) for billing selection,
the Google-only Codex WebSocket and direct AGY configuration.

`/p` means provider. Pick the provider and append the SDK's usual operation
directly. Each operation has one wire format for that provider. Both selectors
stand alone. Reject nested selectors and unknown operations before dispatch.
Keep ordinary resources such as `/models`, `/providers`, `/usage`, `/admin`
and `/diagnostics` in full.

### Example with one model and several funding sources

The same Chat Completions body naming `qwen4-max` can use any of these paths
where the model is available.

| POST under /api/v2 | Eligible accounts |
| --- | --- |
| `/c/openai/chat/completions` | Any authorized provider serving this model through Chat Completions |
| `/p/qwen/chat/completions` | All eligible Qwen backends |
| `/p/qwen-oauth/chat/completions` | Qwen.ai subscriptions only |
| `/p/qwen-token/chat/completions` | Model Studio Token Plan only |
| `/p/qwen-coding/chat/completions` | Model Studio Coding Plan only |

A provider ID names a registered scope. A family can include several backends.
A backend restricts selection to one funding source. A standalone provider
has no children. Subrouter chooses the account within that scope. Expose
membership in `GET /providers` so callers know whether selection can cross plans.

One provider can serve several protocols. The Token Plan accepts both paths
below for supported models. They draw on the same quota.

```http
POST /api/v2/p/qwen-token/chat/completions
POST /api/v2/p/qwen-token/v1/messages
```

### Which accounts may pay for a request?

An API key authenticates an account. A Qwen Token Plan key can consume a
subscription allowance. An OpenAI Platform key might draw on prepaid credit,
a contract or metered spend. The key itself cannot tell us which applies.

Preserve the operator's existing pool and fallback rules. Discovery of an
equivalent model never authorizes switching to another funding source.
Paid extra usage requires an eligible account in the configured pool.
When the eligible accounts are exhausted, return the pool's failure. Apply the same rule to retries and model aliases.
A provider selection further narrows the permitted accounts. Keep missing
plan, price and debit data unknown. Never infer a billing class from auth mode.

### Provider discovery

`GET /providers` returns authorized scopes with canonical IDs and supported
formats. `GET /providers/{provider}` returns a single record. Only advertise
enabled operations. Sample child scope from the list's `data` array follows.

```json
{
  "id": "qwen-token",
  "kind": "backend",
  "family": "qwen",
  "base_path": "/p/qwen-token",
  "protocols": ["openai-completions", "anthropic-messages"],
  "native_coverage": "complete"
}
```

Under a selected base, `GET /models` and `GET /models/{id}` return the same
schemas and stable IDs as automatic discovery. Compute limits, settings, quota
and model visibility within the selected scope. A model has one default format.
Use `?api=anthropic-messages`, `?api=openai-completions` or
`?api=openai-responses` on either provider catalog read to discover an alternate
native interface. Include only matching models and recalculate their limits.
Return `base_path` and `path` relative to the configured
`/api/v2` root in every catalog. For example, a scoped Messages record uses
`base_path: /p/qwen-token` and `path: /p/qwen-token/v1/messages`.
Append either value exactly once to the root, preserving any tenant prefix.
Management, usage, sessions and compatibility stay at the tenant’s API root.

A provider path is a hard constraint. Intersect it with authorization,
model support, policy and current capacity on every send. Never fall back to
a sibling provider, fallback backend or automatic route outside that scope.
Scope sticky assignments by routing scope as well as session. Keep shared
quota, history, accounting and opaque IDs keyed by the underlying account.
Reject legacy override headers and query selectors with `400 unsupported_selector`.
Treat unknown or invisible providers as `404 provider_not_found`. A model
missing in the selected provider returns `model_not_found` even if it exists
elsewhere. An exhausted provider returns a quota error for that scope.

### Dedicated vendor operations

Provider-specific transports with their own framing use the registered
provider's `/native` subdirectory. Keep the vendor's version and operation
spelling here. The server accepts these generation operations.

| POST under /api/v2/p | Transport |
| --- | --- |
| `/antigravity/native/v1internal:generateContent` | Cloud Code generation |
| `/antigravity/native/v1internal:streamGenerateContent` | Cloud Code streaming |

These operations require pool permission and an eligible Antigravity
account. They preserve Cloud Code framing and check the upstream project. Never expose arbitrary
upstream suffixes or hosts. List dedicated operations in capabilities. Keep
them out of pi's three-format catalog. The native JSON and SSE accounting
extension below applies to the native SDK routes. Dedicated transports
retain their own wire contract and record usage on the server.

## Requests and permissions

Prefer the existing bearer credential. Support tenant URLs through the current
tenant resolver. Never echo credentials in links, logs, traces or error messages.
Keep the existing private-socket trust and authentication rules. A local daemon
must still enforce its configured access policy.

Assign each operation one permission from the table. Match method and path
before dispatch. Deny unknown paths inside the entire v2 prefix, including
unsupported provider suffixes. No fallthrough to the upstream proxy.

| Permission | Who can call it |
| --- | --- |
| pool | Authenticated caller with ordinary inference access to the selected pool |
| read | Pool caller or account manager in the same tenant |
| manage | Existing tenant account manager or authorized account administrator in the selected scope |
| import | Existing account import authorization, including permitted tenant managers. Preserve provider-specific restrictions. |
| operator | Existing server administrator. A tenant manager cannot cross this boundary. |

Global exact-session and credit lookups retain their administrative
requirement. In a tenant, pool credentials may read those resources. Account
imports need a dedicated import or admin credential or a private local data
connection. Ordinary loopback access alone cannot
import credentials. A pool client cannot turn a session ID into broader authority.
Scope cache keys and storage by immutable tenant ID and authorized view.

Paths below are relative to the API base. Use JSON, snake_case, UTC RFC 3339
timestamps, seconds for durations and half-open time ranges. Use `null` for an
unknown measurement, `0` for a measured zero, and `[]` for an empty collection.
Long reports return `data` with a nullable `next_cursor`. Send each opaque
cursor with the same credentials and filters. Pages default
to 100 rows, maximum 500. The catalog and current usage snapshot each fit one
logical response. Use private ETags for conditional reads. Recheck access before
a 304. Never cache credential-bearing responses.

## Discovery and inference

`GET /api/v2` and `GET /api/v2/` serve the same authenticated root without a
redirect. Return `api_version`, `server_version`, the caller's `capabilities`
using the same object as `GET /capabilities`, and links relative to the v2
base for models, providers, usage, capabilities, events and OpenAPI. Omit
operations and links unavailable to this caller. Use the same capability
registry for discovery and dispatch.

Serve the validated schema as JSON at `GET /api/v2/openapi.json` and include
`Link: </api/v2/openapi.json>; rel="service-desc"; type="application/json"`
on the bearer-authenticated root. For tenant URLs never put a credential in
a link. Use the same origin and header authentication for that discovery link.
The published schema describes the release. Capabilities describe what the
current caller can use.

The root JSON layout is a Subrouter convention. [RFC 8631](https://www.rfc-editor.org/rfc/rfc8631.html)
defines the service description link relation. [OpenAPI 3.1.1](https://spec.openapis.org/oas/v3.1.1.html)
recommends the filename `openapi.json` or `openapi.yaml`. Neither prescribes
a particular API root URL.

| Method and path | Permission | Result |
| --- | --- | --- |
| GET / | read | API and release versions, capabilities and links |
| GET /openapi.json | read | Released OpenAPI document |
| GET /events | pool | Authorized change notifications over SSE, when enabled |
| GET /requests/{request_id} | pool | The caller's accounting receipt for one request |
| GET /health | read | Minimal service readiness and release version |
| GET /whoami | read | Current scope and permitted actions |
| GET /capabilities | read | Enabled operations and transports in this scope, plus supported compatibility clients |
| GET /providers | read | Authorized routing scopes and protocols. Omit account details and upstream URLs. |
| GET /models | pool | All authorized models, quota, observation time and completeness |
| GET /models/{id} | pool | Same record by canonical ID or alias. Encode a slash in an ID as %2F. |
| POST /c/anthropic/v1/messages | pool | Native Anthropic Messages |
| POST /c/anthropic/v1/messages/count_tokens | pool | Native token count where advertised |
| POST /c/openai/responses | pool | Native OpenAI Responses |
| POST /c/openai/responses/compact | pool | Remote compaction where advertised |
| POST /c/openai/chat/completions | pool | Native OpenAI Chat Completions, including Kimi and Qwen |

Provider discovery uses `GET /p/{provider}/models` and
`GET /p/{provider}/models/{id}`. For inference replace the entire client
base with the provider base. For example, both OpenAI and Anthropic SDKs can
use `/api/v2/p/qwen-token` when their models support the requested operation.

| SDK | Automatic base suffix | Provider base suffix | SDK appends |
| --- | --- | --- | --- |
| OpenAI | `/c/openai` | `/p/{provider}` | `/responses`, `/responses/compact` or `/chat/completions` |
| Anthropic | `/c/anthropic` | `/p/{provider}` | `/v1/messages` or `/v1/messages/count_tokens` |
| Claude Code | `/c/claude-code` | Unsupported for compatibility mode | `/v1/models`, `/v1/messages` or `/v1/messages/count_tokens` |

`v2` versions Subrouter. The nested `v1` belongs to the Anthropic SDK and
Claude Code. Never add it to the configured SDK base. Preserve Anthropic beta
query options and version headers where supported.

### Catalog

Illustrative record inside `{"data":[...],"as_of":"...","partial":false}`.
Values below illustrate the schema and make no live entitlement claim.

```json
{
  "id": "qwen4-max",
  "display_name": "Qwen 4 Max",
  "aliases": ["qwen4-max-preview", "qwen4.0-max-preview"],
  "api": "openai-completions",
  "base_path": "/c/openai",
  "path": "/c/openai/chat/completions",
  "operations": ["generate"],
  "context_window": 262144,
  "max_output_tokens": 131072,
  "images": false,
  "thinking_levels": ["off", "on"],
  "settings": {
    "supportsDeveloperRole": false,
    "supportsReasoningEffort": false,
    "thinkingFormat": "qwen"
  },
  "family": "qwen*-max",
  "version": [4],
  "created_at": null,
  "quota": [
    {"account_id":"k7m4xp2n","window_id":"weekly","remaining_percent":62,
     "reset_at":"2026-12-14T00:00:00Z"}
  ]
}
```

Settings use the existing pi client option spellings for chat compatibility.
Use system messages when developer role is unavailable. Qwen's switch maps to
`enable_thinking`. Omit unsupported reasoning effort. Separate required native
body values under `settings.body`, for example `{"store":false}` for Codex
subscriptions. Keep the advertised options valid across every eligible route.
Use `anthropic-messages` and `openai-responses` for the other APIs. Compare
numeric version components within a family. Publish dates only with evidence.

- Discover each authorized credential separately, including enrollment and
  entitlement changes. The adapter supplies any required vendor version and
  pagination. A successful discovery for one account proves nothing about a
  second one's access. Apply known plan restrictions and observed incompatibility.
- Match on verified publisher, model family, variant, version, release channel
  and snapshot. Parse aliases with provider-specific rules before comparison.
  Qwen's `qwen4-max-preview` and `qwen4.0-max-preview` resolve to
  `qwen4-max`. Use the stable name when the account advertises it and
  the account's own spelling otherwise. Other versions and dated releases
  remain separate.
  Neither equal strings nor a similarity score prove equivalence. Treat fuzzy
  matches as candidates until a verified mapping or adapter rule resolves them.
- Persist aliases for reads and writes. When distinct models collide, keep
  the established ID and qualify the newcomer with its publisher. If that
  still collides, use a stable provider qualifier. Reject conflicting mappings.
  Do not let discovery order or provider removal reassign a saved model ID.
- Advertise one preferred native protocol per ID. Intersect features and take
  the lowest proven limits across accounts eligible for that protocol.
  Use verified adapter limits when upstream fields are missing. Mark uncertain
  limits unknown. Never silently interpret unknown as unlimited. Only advertise
  optional operations for a model with a supporting route. Filter each operation
  to those routes, including retries and fallback.
- Keep exhausted models visible. Calculate model quota from applicable shared
  and model-specific windows. Overlapping windows constrain the same spend.
  Do not add their percentages. Update quota from snapshots independently of
  catalog polling. An ETag changes when the returned facts change.
- Coalesce background refreshes within a 30-second freshness budget for active
  pools. Invalidate immediately on credential or policy changes. On a miss,
  allow one bounded refresh shared across misspellings and concurrent requests.
  A failed discovery sets `partial`. It cannot authorize an unknown route.
  Distinguish incomplete discovery from a confirmed missing model.
- A Cloud Code-only model cannot speak one of these three protocols by virtue
  of its name. Preserve AGY and other dedicated transports. Report unsupported
  coverage in the provider list, and require a verified adapter before advertising
  such a model for native inference. Track this against the all-models goal.

### Streaming and cost

Send `X-Subrouter-Session` on every turn. Reuse the scheduler's affinity,
admission limits, plan priorities and physical retry budget. On every attempt
recheck the selected account, operation, entitlement, model spelling and
credential generation. Never widen the eligible set on retry. Preserve native
tool calls, reasoning, media, usage and event ordering.

Return `X-Subrouter-Request-ID` and the final answering account's
`X-Subrouter-Account-ID` as soon as headers commit. A rejection before dispatch
has no account. Set `X-Subrouter-Cost` to `pending` while usage is outstanding,
otherwise to the final classification. A client can finish accounting from
the following common object.

```json
{
  "request_id": "req_example",
  "account_id": "k7m4xp2n",
  "cost": {
    "kind": "estimated",
    "debits": [
      {"window_id":"weekly","unit":"percentage_point","amount":0.014,
       "source":"calibration","samples":84,"confidence":"medium"}
    ]
  }
}
```

- Include the object as a top-level `subrouter` extension on a JSON result or
  error. For SSE attach it to the terminal JSON event, including errors.
  For Chat Completions use a final usage chunk with empty `choices` before
  `[DONE]`. For Messages use `message_stop`. For Responses use
  `response.completed`, `response.incomplete` or `response.failed`. A native
  error event also carries the extension. Never append anything after the
  terminal marker. Preserve vendor usage fields. Verify pi can observe the
  extension before its SDK discards unknown fields. The Google Responses WebSocket delivers this information inside each turn.
- Use `measured` only for an attributable provider debit. Use `estimated` for
  an applicable price schedule or validated calibration. When sources mix,
  mark the result estimated and preserve each debit’s source. Use `unknown` and
  empty debits when neither applies. Report a local rejection before any send
  as `no_charge` with null account. A dispatched error may have cost money.
  Keep final-account cost separate from spend on failed attempts. Account for
  all observed physical charges once in aggregate reports.
- Keep each debit in its window's units. A change from 10% to 11% is one
  percentage point. [Subscription calibration](token-debit-calibration.md) requires explicit
  enrollment and validated readings. Until then subscription costs are unknown. Never treat scheduler placement penalties as cost.
- Preserve replayed history. On explicit rejection of encrypted reasoning or
  signed thinking before any output, retry once within budget with just the
  incompatible blocks removed. Keep visible messages, tool inputs and results.
  If required compacted history cannot be recovered, return a native error
  to avoid silently losing conversation content.
- Once an attempt commits the reply, no second attempt may contribute bytes.
  Interrupted SSE without a native end marker produces one native error if
  the connection is writable. Clients must also treat EOF without completion
  as failure. Never synthesize success or a finished tool call.

### Request receipts

If a client loses its connection after receiving the request ID, it can call
`GET /requests/{request_id}` to find out which account answered, whether the
turn completed and what usage was observed. This lookup never runs the prompt
again. It cannot recover lost output. Normal streaming needs no extra GET.

Use the same `request_id`, `account_id` and `cost` as final stream accounting.
Add `model`, `state`, `started_at`, `finished_at` and nullable `tokens`.
Return 202 with Retry-After while pending. Return 200 for completed, failed,
interrupted or cancelled turns. An interrupted turn with incomplete usage can
have unknown cost. Receipts retain only metadata for at most 24 hours.
Each store holds at most 2,048 receipts and 512 per credential. Per-shard
limits may evict older records sooner. Return 404 for missing, expired or inaccessible
receipts. Never offer a listing by guessed account or session ID.

Keep the private `X-Subrouter-Receipt-Proof` response header in memory.
Send it on the receipt GET with the original authentication. Never put it in
a URL, telemetry or transcript. Without a proof, no receipt is available.
This allows multiple users to share a pool credential without exposing
one another's queries. Dedicated transports and Claude Code compatibility
preserve their vendor responses and do not issue receipts.

### Optional live updates

`GET /events` is a separate authenticated `text/event-stream` connection.
Follow the [SSE standard](https://html.spec.whatwg.org/multipage/server-sent-events.html).
Send small invalidation notices, never prompts, output, full usage snapshots
or credentials. For example, a `models.changed` event tells pi to recheck
`GET /models` with its ETag. Support `usage.changed`, `accounts.changed`
and `resync`. Shared credentials cannot isolate individual callers, so the
stream omits request completion notices. A worker accepts up to 128 streams,
32 per pool and four per credential. Each pool keeps 128 changes for replay.

Use opaque SSE IDs and `Last-Event-ID` for reconnects. Coalesce bursts and
bound replay history, connections and per-client buffers. If replay is no
longer possible, emit `resync` and let clients refresh their snapshots.
Recheck permissions on reconnect and close revoked subscriptions. Slow readers
cannot block inference or collection. Conditional polling remains supported
when the stream is unavailable.

### Errors

Use native error envelopes on inference endpoints, including gateway errors.
Use `{"error":{"code":"...","message":"..."},"request_id":"..."}` elsewhere.
Keep machine codes stable and omit provider bodies, labels and secrets.

| Condition | HTTP | Code and behaviour |
| --- | --- | --- |
| Quota exhausted | 429 | `insufficient_quota`, Retry-After in seconds from the earliest viable route. If unknown, supply a bounded retry interval and leave reset time null. |
| Temporary throttle | 429 | `rate_limit_exceeded`, preserve provider retry advice. No quota inference. |
| Context full | 400 | `context_length_exceeded`, Anthropic invalid request with its usual prompt-too-long wording |
| Unknown model | 404 | `model_not_found` after complete discovery |
| Wrong protocol or unsupported operation | 400 | `unsupported_protocol` or `unsupported_operation`, include the advertised path when available |
| Incomplete discovery | 503 | `catalog_unavailable` for unresolved requests |
| Client authentication or authority | 401 or 403 | `authentication_error` or `permission_error` |
| Upstream account access failure | 503 | `upstream_account_unavailable` after permitted recovery |
| Other failure | 4xx or 5xx | Preserve safe native error details and distinguish retryable transport errors |

## Claude Code compatibility

The Claude Code base is `/api/v2/c/claude-code`. The vendor client appends
`/v1`. Support GET `/v1/models`, POST `/v1/messages` and POST
`/v1/messages/count_tokens` with pool access. Preserve the compatibility
header, pagination, classification, search and model-specific
translation described in [Claude Code models](claude-code-models.md).
The shared catalog supplies raw facts and eligible routes. Only this adapter
curates one model per family and synthesizes `claude-sr.*` IDs. Continue to
resolve existing saved aliases. Keep the vendor wire format unchanged here.
Add future client interfaces under `/c/{client}`. Advertise each interface's
protocols and whether it translates requests through `GET /capabilities`.
The legacy `/claude-code` base also serves native Claude Code clients.

## Accounts, reporting and sessions

Use a persistent random eight-character lowercase Crockford Base32 account ID
such as `k7m4xp2n` throughout v2. Never include personal labels, email, key
prefixes, vendor account IDs or credential fingerprints in account references.
The `auth_mode` field describes authentication. Pool and plan describe
the account separately.

For pool callers, `GET /usage` and `GET /models` share model discovery and
a cached account usage sweep. Both wait up to five seconds for quota
collection, then use the latest available readings. Provider collection
limits still apply. Use `GET /usage?snapshot=1` to skip both lookups.
Callers without pool access always get a cache-only read.

Each account can include `subscription` and `subscription_observation`.
The server collects these with enrolled provider grants, independently of
status requests and quota polling. OAuth billing reads run hourly with jitter
and provider backoff. Cached dates retain their original `observed_at` and
disappear after 24 hours. Check the observation state before using them.

Codex can report renewal, expiration, automatic renewal, billing period and
currency for the selected workspace. Claude OAuth profiles can report status,
subscription start, billing type and trial end. They do not expose the paid
plan's renewal date. Kimi Code grants may lack billing permission. Antigravity
billing is unsupported. Qwen dates come from its existing console collector.
Missing fields stay unknown. Token expiry and quota resets are separate clocks.

A null `models` field means support is unknown. Accounts that need login or
are disabled do not make the catalog partial. A failed discovery on a
serving account does. An exhausted account keeps its advertised models.
Check its windows for remaining quota and reset times.

The example below shows one account in `GET /usage`. All values are illustrative.

```json
{
  "as_of": "2026-12-12T18:01:00Z",
  "partial": false,
  "accounts": [{
    "id": "k7m4xp2n",
    "pool": "codex",
    "plan": "pro",
    "state": "serving",
    "models": ["gpt-6.3-astra"],
    "models_as_of": "2026-12-12T18:00:50Z",
    "windows": [{
      "id": "weekly",
      "seconds": 604800,
      "models": [],
      "unit": "percentage_point",
      "used": 38,
      "remaining": 62,
      "limit": 100,
      "observed_at": "2026-12-12T18:01:00Z",
      "reset_at": "2026-12-14T00:00:00Z",
      "readings": [
        {"at":"2026-12-12T18:00:00Z","used":37,"reset_at":"2026-12-14T00:00:00Z"},
        {"at":"2026-12-12T18:01:00Z","used":38,"reset_at":"2026-12-14T00:00:00Z"}
      ]
    }]
  }]
}
```

| Method and path | Permission | Behaviour |
| --- | --- | --- |
| GET /accounts | read | Inventory including current state, plan and supported models |
| GET /accounts/{id} | read | One inventory record |
| GET /usage | read | All accounts and windows with the most recent hour of readings in one request |
| GET /accounts/{id}/usage | read | Same account with `from` and `to` for up to 30 days of retained readings |
| GET /usage/events | operator or scoped exporter | [Replay committed accounting events](usage-attribution.md) for one pool |
| GET /usage/tokens | operator | Token counts by time, account, model and pool, with missing-usage counts |
| GET /usage/devices | operator | Device aggregates with opaque device references |
| GET /sessions | manage | Filterable assignment list, including activity and last use |
| GET /sessions/{agent}/{session_id} | read | One authorized assignment. Preserve tenant exact-session restrictions and global admin checks. |

The token and device reports take `from`, `to`, optional `account_id`, `model`,
`pool` and pagination. Report coverage and omitted dimensions for older ledgers.
Never fabricate per-call or per-session detail from hourly aggregates. The
operator boundary preserves the current global controls. Tenant reporting
can expand once storage, authorization and isolation tests demonstrate it.

Every configured account appears even if it cannot authenticate. Use one state
in this precedence order.

1. `disabled_by_user` for explicit disable or an operator-set expiry.
2. `disabled_by_provider` for confirmed provider suspension or account-wide denial.
3. `login_required` for credentials that cannot recover without a new login.
4. `serving` otherwise. Temporary errors, scheduling holds and quota exhaustion
   do not change this administrative state.

A revoked credential alone does not prove suspension. A missing telemetry-only
login does not disable a working inference account. Return last confirmed model
support with its timestamp while disabled. Use null with no evidence. Never use
the history of a disabled account as dispatch authority. A model-specific denial
removes that model from the account's eligible set.

For historical queries, use RFC 3339 `from` (inclusive) and `to` (exclusive).
The default range is one hour. The server retains a maximum of 3,720 buckets
per window across 30 days. Resolution is one minute for the first day,
five minutes through day seven and hourly thereafter. Skip discontinuous
readings when calculating burn. History reflects actual provider polls.

An empty window model list means account-wide. Scope window IDs to the account
and keep them stable across resets. Preserve provider quantities where available,
including currency and credits. Include reset identity on readings to avoid
drawing a burn rate across a reset. Retain the provider observation time across
repeated reads. A stale or missing observation makes the snapshot incomplete.
Expose freshness without giving clients routing instructions.

## Administration

All paths here start with `/api/v2/admin`. A management request targets the
resolved tenant or global pool. Never accept an arbitrary tenant from an
account mutation body. Require an idempotency key for imports, resets and
key issuance. Bind it to caller, operation and payload digest. An uncertain
external result requires reconciliation before another attempt. Never store
one-time credentials in the replay cache. Use the policy or key revision as `If-Match` for
policy changes, renames, deletes and key revocations. Return 409 for conflicting
updates and 422 for unsupported provider actions. A missing revision yields
428. Keep every `Idempotency-Key` to 256 bytes or fewer. The server reserves
up to 4,096 keys per store for 30 days. A repeated key yields
`409 operation_replayed` for the same body or `409 idempotency_conflict`
for a different body. At capacity the server refuses the mutation.
After any uncertain result, inspect the current state before submitting
a new operation. The server cannot return the original one-time key.

| Method and suffix | Permission | Input or purpose |
| --- | --- | --- |
| GET /accounts/{id}/policy | manage | Enabled flag, priority, scheduled end, renewal and revision |
| PATCH /accounts/{id}/policy | manage | Change only supplied policy fields. Null clears an optional date. |
| POST /accounts/{id}/rename | manage | Rename a supported stored profile. Preserve its public ID. |
| DELETE /accounts/{id} | manage | Remove credential using existing provider-specific rules |
| POST /accounts/refresh | manage | Explicit credential check, optionally narrowed to one ID |
| GET /imports | import | Supported import methods and current import availability |
| POST /imports | import | Validated provider enrollment or tenant upload through the existing importer |
| POST /accounts/{id}/qwen-console | import | Renew Qwen telemetry access for the selected account |
| GET /accounts/{id}/credit | read | Read grant, spend, expiry and estimate source |
| PUT /accounts/{id}/credit | manage | Set an absolute Claude API-key grant, expiry and optional spent amount |
| GET /reset-credits | operator | Available provider reset credits |
| POST /quota-resets | operator | Select one opaque account, best or all. Require explicit dry-run choice and preserve minimum wait. |
| DELETE /sessions/{agent}/{session_id} | operator | Clear the specified assignment |
| GET /tenants | operator | Tenant inventory with opaque key references |
| POST /tenants | operator | Create a tenant. Return the initial key once. |
| POST /tenants/{tenant}/keys | operator | Issue a scoped key once |
| DELETE /tenants/{tenant}/keys/{key} | operator | Revoke one exact key reference |

## Diagnostics

Diagnostics are read-only operator queries. For example, when several requests
fail with 503, an operator can compare upstream errors with capacity and
placement counts. No query should refresh credentials, issue provider probes,
change placement, expose conversations or tell a client which account to use.
All require operator access. Keep bounded time filters and pagination on event
lists. Use opaque IDs even in nested snapshots.

| GET under /api/v2/diagnostics | What it answers |
| --- | --- |
| /errors | Which attempts failed, in which stage, with what safe error code and request ID? |
| /account-state | Which accounts and windows contributed to a failure snapshot? |
| /credential-failures | Which credentials need operator attention, and when did failures start? |
| /capacity | Which model and service-tier pools reported overload? |
| /placements | How many requests moved between accounts, and why? |
| /traffic | How many requests and responses of each status were observed? |
| /streams | How often did streams terminate early? |
| /metrics | Prometheus placement and accounting metrics. A scrape credential sees only bounded accounting series. |
| /transcript-stats | How many transcript events were dropped? |

Detailed transcripts contain private content. Use the restricted
`/_subrouter/transcripts` endpoints to inspect them. Deployment controls
remain on the interfaces described in the [production guide](production.md).
