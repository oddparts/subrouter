# Provider adapter matrix

Configure the native client with a pool key and the endpoint for its protocol.

| Adapter / account mode | Client path | Credential owned by selected router | Upstream auth rewrite | Direct bypass | Stickiness and failover | `sr status` evidence | Hermetic coverage | Live-account evidence |
|---|---|---|---|---|---|---|---|---|
| Codex OAuth and API key | Responses at `/v1` | Isolated OAuth accounts and API keys | ChatGPT OAuth or OpenAI bearer selected per account; client placeholder removed | Plain `codex` | Per thread; quota, auth, and transport failover across eligible accounts | 5h/7d, reset credits, dollars, and named windows only when exposed | Routing, credential isolation, and retry suites | User-tested |
| Claude OAuth and API key | Anthropic Messages at router root or `/claude-code` | Isolated Claude profiles and API keys | Client auth removed; selected bearer and required beta headers added | Plain `claude` | Per conversation; pooled profile failover, with optional account header | Plan, session, weekly, model-specific, and extra windows when exposed | Routing, profile isolation, and retry suites | User-tested |
| Kimi OAuth subscription | Messages at `/kimi/v1/messages` | Isolated managed Kimi profiles | Client auth removed; selected OAuth bearer and Kimi headers added | Plain `kimi` | Pooled per-session failover by default; an account header can pin a request with no account failover | Plan plus reported 5h/weekly/monthly total and code windows; active/ready/recommended state | H1, H2 | User-tested |
| Kimi API key | Messages at `/kimi/v1/messages` | Labeled API-key accounts | Client auth removed; selected bearer and `x-api-key` added | Plain `kimi` or direct vendor URL | Pooled 429/auth failover by default; an account header can pin a request | Key health; subscription windows only when the default Kimi authority exposes them | H1, H2 | Server route user-tested; distinct-key ownership is label-based |
| Qwen unified | OpenAI-compatible client at `/qwen/v1` | Existing subscription and plan accounts | Selected backend credentials and upstream | Plain `qwen` | Subscription-first selection; sticky failover across eligible backends; exact account pins | One Qwen group with separate backend plans and quotas | Mixed-backend generation, streams, and attribution | Requires deployed generation canary |
| Qwen.ai Plus/Pro OAuth | OpenAI-compatible client at `/qwen-oauth/v1` | Isolated grants from `sr qwen subscription login <label>` | Client auth removed; selected subscription bearer added | Plain `qwen` | Sticky per-session selection; quota/auth failover within the subscription pool | Verified membership and email; quota windows unknown | Device login, refresh rotation, remote import, routing and failover suites | Requires a real subscription login and routed canary after deployment |
| Qwen Coding Plan API key | OpenAI-compatible client at `/qwen/v1` | Labeled Coding Plan keys | Client auth removed; selected bearer added | Plain `qwen` with its normal provider | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live generation canary recorded |
| Qwen Token Plan, OpenAI protocol | Explicit client at `/qwen-token/v1` | Labeled Token Plan keys; optional per-key console credential is telemetry only | Client auth removed; selected plan bearer added | Plain `qwen` | Pooled key failover by default; an account header can pin a request; pool shared with Anthropic route | Vendor Lite/Standard/Pro, reported 5h/7d windows, login-needed state, active/recommended | H1, H2 | Account and console status user-tested; generation canary required after deployment |
| Qwen Token Plan, Anthropic protocol | Anthropic client at `/qwen-anthropic` | Same Token Plan pool as OpenAI route | Client auth removed; selected plan bearer and Anthropic version added | Direct vendor Anthropic endpoint | Same sticky account and exhaustion state as `/qwen-token` | Same shared account and console telemetry | H1, H2 | No live generation canary recorded |
| Antigravity / AGY OAuth | Cloud Code at `/antigravity` | Isolated server OAuth accounts imported with `sr agy add <label>` | Subrouter supplies the selected Google OAuth bearer | Plain `agy` | Server-side pooled selection/failover is per session and model-family aware; an account header can pin a request | Verified email and plan when exposed; independent Gemini and Claude/GPT quota families; ready/active/error | H1, H2, H3 | Shadow proved two identities, pinned and pooled real 2xx Gemini generations via the daily consumer Cloud Code endpoint |
| Grok API key | OpenAI-compatible client at `/grok/v1` | Labeled xAI keys | Client auth removed; selected bearer added | Direct xAI URL | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live-account canary recorded |
| Grok OAuth subscription | OpenAI-compatible client at `/grok/v1` | Router-managed Grok OAuth credential | Client auth removed; OAuth bearer plus CLI subscription headers added | Direct Grok CLI | Sticky session; current OAuth source is one login, while API keys can remain alternates | Stored/auth error and active session; no quota claim | H1, H3 | No live-account canary recorded |
| OpenRouter API key | OpenAI-compatible client at `/openrouter/v1` | Labeled OpenRouter keys | Client auth removed; selected bearer added | Direct OpenRouter URL | Per session; key failover | Key health and vendor credit data when `/key` exposes it | H1, H2 | No auditable in-repository live canary recorded |
| DeepSeek API key | OpenAI-compatible client at `/deepseek/v1` | Labeled DeepSeek keys | Client auth removed; selected bearer added | Direct DeepSeek URL | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live-account canary recorded |
| Together API key | OpenAI-compatible client at `/together/v1` | Labeled Together keys | Client auth removed; selected bearer added | Direct Together URL | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live-account canary recorded |
| Fireworks API key | OpenAI-compatible client at `/fireworks/v1` | Labeled Fireworks keys | Client auth removed; selected bearer added | Direct Fireworks URL | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live-account canary recorded |
| OpenCode Zen API key | OpenAI-compatible client at `/opencode-zen/v1` | Labeled OpenCode Zen keys | Client auth removed; selected bearer added | Direct OpenCode Zen URL | Per session; key failover | Key health/model count; quota not inferred | H1, H2 | No live-account canary recorded |
| Z.AI API key | OpenAI-compatible client at `/zai/v1` | Labeled Z.AI keys | Client auth removed; selected bearer added | Direct Z.AI URL | Per session; key failover | Key health/model count; quota not inferred | H1 | No live-account canary recorded |
| Declared OpenAI-compatible API key | OpenAI-compatible client at `/<declared-name>/v1` | Labeled keys for a startup-declared provider | Client auth removed; selected bearer added | Direct declared upstream | Per session; key failover | Account/routing state; vendor quota not inferred | H1, H2 | No live-account canary recorded |

Hermetic coverage key:

- **H1 — route and auth:** `internal/proxy/opencode_provider_test.go` and
  `internal/proxy/keyed_provider_config_test.go` prove path normalization,
  credential replacement, protocol-specific headers, and declared-provider
  validation without vendor credentials.
- **H2 — stickiness and failure:**
  `internal/proxy/qwen_failover_test.go` and
  `internal/proxy/keyed_credential_failover_test.go` prove account ownership,
  sticky placement, 429/auth failover, and the shared Token Plan pool.
- **H3 — OAuth lifecycle and quota:** `internal/proxy/oauth_source_test.go`,
  `internal/proxy/scoreaccounts_test.go`, and provider-store/usage tests prove
  refresh behavior, verified telemetry, model-family isolation, and safe
  handling of missing quota buckets.

## Remote OAuth ownership

Kimi has an explicit managed-profile login flow. Antigravity instead uses the
vendor CLI's fixed Keychain slot as a deliberate one-at-a-time import source:
sign plain `agy` into an account, run `sr agy add <label>`, then repeat. Import
validates the refresh chain and binds it to the issuing public OAuth client so
the selected self-hosted router can refresh it without depending on its own CLI
binary. Plain `agy` and its Keychain item remain outside Subrouter ownership.

Implemented and hermetically tested, but without an auditable in-repository
live-account canary, are OpenRouter, Grok, DeepSeek, Together, Fireworks,
OpenCode Zen, Z.AI, Qwen Coding Plan, the Qwen Token Plan Anthropic protocol,
and declared custom OpenAI-compatible routes. Operators with those accounts
are invited to run an exact routed canary and record a credential-free result.

Live validation should be recorded only after a real request crosses the configured
client and selected router. A successful status probe or local vendor login
does not count as a routed generation canary.
