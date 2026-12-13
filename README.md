# Subrouter

Subrouter shares subscriptions across coding harnesses, gives clients access
to models from multiple providers, and automatically balances quota across
eligible accounts. Separate pools let workloads use different accounts and
billing rules.

See the [product design](docs/product-design.md) for supported deployments and
the workflows a change must preserve.

## Run Subrouter

Use the release container for a shared server. The [Compose example](deploy/docker/README.md)
starts an account pool with persistent state and file-backed credentials.
See [production readiness](docs/production.md) for authentication, health
checks, and upgrades.

For direct local use, run the binary on loopback:

```sh
subrouter serve --addr 127.0.0.1:31415
```

Install the client from a release or with Go. See [builds and releases](docs/releases.md)
for the available binaries and update commands. The `subrouter` executable
accepts the commands documented as `sr`.

## Shared server

Register the server with `sr server add <name> --url <url>`. Enroll accounts
from your client machine with `sr server login <name>` or select the server
and use the provider's enrollment command.

Useful endpoints:

```text
GET /_subrouter/health
GET /_subrouter/ready
POST /_subrouter/drain
GET /_subrouter/drain-status
GET /_subrouter/accounts
GET /_subrouter/account-status
POST /_subrouter/account-status
GET /_subrouter/account-import
POST /_subrouter/account-import
GET /_subrouter/usage-status
GET /_subrouter/device-usage
GET /_subrouter/sessions
GET /_subrouter/dashboard
GET /_subrouter/transcripts
```

`/_subrouter/health` is liveness. `/_subrouter/ready` returns 503 while the process is draining. `/_subrouter/drain` is loopback-only and tells the process to reject new proxy sessions while allowing active sessions to continue. `GET /_subrouter/account-status` validates only expired OAuth tokens; `POST /_subrouter/account-status` force-refreshes token chains and should be reserved for explicit diagnostics. `GET /_subrouter/usage-status` returns account usage data. `sr server status <name>` reads the saved usage snapshot. Add `--refresh` to ask the server to check current provider usage.

Claude OAuth accounts also report `limit_resets`: provider-granted manual resets
with counts, expiry, the quota windows each grant clears, and whether it can be
used now. `sr status` shows these in the Claude **Resets** column. Fable grants
remain separate from full resets, and a held grant is not advertised as usable.
These reads never redeem a reset. Anthropic requires `user:profile` to read
reset availability. Inference-only setup tokens show **needs profile**; missing
provider data shows **unknown**. A normal browser OAuth enrollment with
`sr add claude <name> --oauth` can grant profile access and replace an existing
profile with the same name.


Configure separate proxy, admin, and account-import credentials before
exposing a shared listener. See [production readiness](docs/production.md)
for the credential boundaries.

When `SUBROUTER_ADMIN_TOKEN` or `--admin-token` is set, non-loopback requests to sensitive `/_subrouter/*` endpoints must send `Authorization: Bearer <token>` or `X-Subrouter-Admin-Token: <token>`. Loopback stays trusted for ordinary admin endpoints. Account onboarding uses a distinct `SUBROUTER_ACCOUNT_IMPORT_TOKEN`; that token authorizes only `GET` and `POST /_subrouter/account-import` and cannot access admin APIs or proxy traffic.

A server with neither credential configured rejects every account import, including `sr add`. That state is reported as `"account_import": "disabled"` by `/_subrouter/health` and logged as a warning at startup, and `sr doctor` runs the same preflight `sr add` runs against the selected server.

Serving processes accept and refresh only Codex OAuth credentials created by an isolated Subrouter login. This keeps proxy refresh-token chains independent from interactive `~/.codex/auth.json`. After upgrading a local store that contains older accounts without provenance metadata, run `sr codex migrate-isolation` (or add `--device-auth`) once; it enumerates the affected accounts, requires each login to match the expected identity, and leaves the active Codex login unchanged. For a shared server, use `sr server sync <name> --all`. Complete this migration before starting the upgraded serving process: upgraded serving rejects affected credentials immediately rather than continuing to use them until their access tokens expire. `sr doctor` and `sr status` report the remaining local migration count without exposing credential material.

Transcript recording is off by default. To persist raw Subrouter transcripts, pass a transcript directory:

```bash
subrouter serve --transcripts ~/.subrouter/transcripts
```

Recordings use one JSONL file per agent and session under
`by-agent/<agent-type>/by-session/<agent-session-id>.jsonl`. They can contain
full prompts and responses. Protect the files and transcript endpoints as
sensitive data. Token and quota reporting remain available with recording off.

The admin dashboard shows account policy and session information. When
transcripts are available, it also shows transcript summaries and links to
recorded events.

For best cache behavior, clients should send a stable header per conversation:

```text
X-Subrouter-Session: <conversation-or-thread-id>
```

If that header is missing, Subrouter checks Codex headers such as `x-codex-window-id` and `x-codex-turn-state`, common session headers, query params, and small JSON bodies for `session_id`, `conversation_id`, or `thread_id`.

Subrouter scopes sticky assignments and transcript files by agent type. It infers `codex`, `claude`, or `gemini` from provider session headers, uses the provider name for the API-key providers below (a request to `/qwen-token/...` is scoped to `qwen-token`), and clients can set an explicit namespace:

```text
X-Subrouter-Agent: codex
```

For teammate-level graphs, clients can also send a self-reported user header:

```text
X-Subrouter-User-Email: alice@example.com
```

Subrouter stores the normalized email on the session assignment for up to 30 days after the session's last activity. Proxy logs contain only a truncated SHA-256 `user_hash`, not the email. The full value is available through admin-authorized `GET /_subrouter/sessions`; restricted tenant keys also need `manage_accounts`. An administrator can delete the complete assignment and its email with `DELETE /_subrouter/sessions?agent_type=TYPE&session_id=ID`. This is observability metadata, not authentication. To force a selected account, send `X-Subrouter-Account-ID`; Codex API-key labels can omit the `apikey:` prefix, and an API-key account for another provider is identified as `<provider>:<label>`, such as `qwen-token:work`. Subrouter strips `X-Subrouter-Session`, `X-Subrouter-Agent`, `X-Subrouter-User-Email`, `X-Subrouter-User`, `X-User-Email`, `X-Subrouter-Account-ID`, and `X-Subrouter-Account` before forwarding upstream.

Only send this header when storing the normalized email in Subrouter session state and a truncated hash in proxy logs is acceptable under your privacy policy. Protect the admin-gated sessions endpoint and log access accordingly; the value is self-reported and must not be treated as verified identity.

## Connect a harness

Use the server URL and an inference key in the harness's own configuration.
See [Codex](docs/codex.md), [Claude Code](docs/claude-code-models.md),
[Pi](docs/pi.md), and the [provider adapter matrix](docs/provider-adapters.md).
The [native client canary](tools/native-client-canary.md) exercises configured
clients against a local Subrouter container.

## Codex accounts

Personal and team ChatGPT workspaces can use the same email. Add each workspace
with a separate `sr add codex` login and select the workspace in the browser.
New accounts use a stable key derived from the provider user ID and workspace
ID. Email is display data. Existing identifiers stay valid, including after an
email change. Use `sr list --ids` when an exact stable identifier is needed. Adding,
refreshing, or repairing one workspace does not
replace another workspace's credentials.

Subrouter has a native Go implementation of the Codex account manager. It reads and writes its account store under Subrouter's data directory:

```text
~/.subrouter/codex/accounts/*.json
```

On first run, Subrouter migrates legacy `~/.codex-accounts` state into `~/.subrouter/codex`. Codex's own active auth file remains `~/.codex/auth.json`.

Server-owned OAuth accounts must be created with fresh logins because Codex refresh tokens rotate. Do not copy local OAuth account files to a server. To compare local OAuth emails with a configured server, validate server refresh-token chains, and reauth missing or invalid accounts on the server, run:

```bash
sr server sync team
```

To only show the diff:

```bash
sr server diff team
```

`sr server sync` prints the plan and asks before opening login. Use `--yes` for unattended sync, `--email you@example.com` to reauth one email, or `--all` to replace every local OAuth email on the server with a new server-owned refresh-token chain. The server status check may refresh valid server-owned OAuth chains in place because Codex refresh tokens rotate.

Account login first checks the protected endpoint with `GET`, then sends the new credential with authenticated `POST`. The server validates and atomically stores the credential, hot-reloads the account pool, and leaves existing HTTP and WebSocket proxy connections running. Use `--device-auth` only when the browser and CLI cannot share a localhost callback, such as a headless or remote shell.

Account-management commands are built into the `subrouter` binary:

```bash
go run ./cmd/subrouter add
go run ./cmd/subrouter import
go run ./cmd/subrouter list
go run ./cmd/subrouter status
sr status
```

## Claude accounts

Enroll a subscription with `sr add claude <label>` or use
`sr add claude <label> --oauth` for an isolated browser login. Select the
intended server before enrollment. Setup tokens expire after a year. An
OAuth profile can refresh on the server that owns it.

For Claude Code model discovery across providers, see the
[Claude Code configuration guide](docs/claude-code-models.md).

## API-key providers

Beyond Codex and Claude, Subrouter routes a set of providers that authenticate
with an API key. Each one owns a path prefix, so a client picks a provider by
the URL it calls and Subrouter replaces the outbound credential with whichever
account it selects:

The [provider adapter matrix](docs/provider-adapters.md) distinguishes a server
route from the native client configuration and records which paths have live
account validation. A server adapter does not by itself change how the vendor's
CLI is launched.

| Prefix | Provider | Default upstream |
|---|---|---|
| `/kimi` | Kimi For Coding | `https://api.kimi.com/coding/v1` |
| `/zai` | Z.AI coding | `https://api.z.ai/api/coding/paas/v4` |
| `/openrouter` | OpenRouter | `https://openrouter.ai/api/v1` |
| `/deepseek` | DeepSeek | `https://api.deepseek.com` |
| `/together` | Together AI | `https://api.together.ai/v1` |
| `/fireworks` | Fireworks AI | `https://api.fireworks.ai/inference/v1` |
| `/opencode-zen` | OpenCode Zen | `https://opencode.ai/zen/v1` |
| `/grok` | xAI Grok | `https://api.x.ai/v1` |
| `/qwen` | Qwen subscriptions and Model Studio plans | Selected account backend |
| `/qwen-token` | Model Studio Token Plan | `https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1` |
| `/qwen-anthropic` | Token Plan, Anthropic protocol | `https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic` |

Each has a `--<name>-upstream` flag for a different region or a gateway; the
Anthropic-protocol Token Plan route uses `--qwen-anthropic-upstream`. Add a
key with the provider named, or it is stored as a Codex account and forwarded to
OpenAI:

```bash
sr add-key --provider qwen-token
```

Aliases are accepted where a provider is named: `glm` for Z.AI, `xai` for Grok,
`dashscope` for the Coding Plan, `tokenplan` for the Token Plan, `together-ai`
for Together, `fireworks-ai` for Fireworks, and `zen` for OpenCode Zen.

DeepSeek, Together, Fireworks, and OpenCode Zen use the same account lifecycle
as the other API-key providers. Add more than one key under the same provider
to enable sticky-session failover when a key returns 429:

```bash
sr add-key --provider deepseek
sr add-key --provider together
sr add-key --provider fireworks
sr add-key --provider opencode-zen
```

Their client base URLs are respectively `/deepseek/v1`, `/together/v1`,
`/fireworks/v1`, and `/opencode-zen/v1` beneath the Subrouter origin. Cursor
and GitHub Copilot subscription credentials are not included in this API-key
support. Cursor's public API manages Cloud Agents rather than exposing raw
inference, and its CLI has its own authentication flow
([API](https://cursor.com/docs/cloud-agent/api/endpoints),
[CLI auth](https://docs.cursor.com/en/cli/reference/authentication)). The
Copilot SDK speaks JSON-RPC to a Copilot CLI agent/session server rather than an
OpenAI-compatible subscription endpoint
([compatibility](https://docs.github.com/en/copilot/how-tos/copilot-sdk/troubleshooting/compatibility),
[authentication](https://docs.github.com/en/copilot/how-tos/copilot-sdk/auth/authenticate),
[SDK](https://github.com/github/copilot-sdk)). Subrouter therefore does not
claim it can import or fail over either product's subscription.

`sr status` groups these under their own provider rather than under Codex. Kimi
OAuth subscriptions report their 5-hour, weekly, monthly total, and monthly
code windows when Kimi exposes them. Calendar-month limits retain the actual
reset timestamp without assuming a fixed month length. `sr status --json`
includes every quota window with utilization, reset, and any reported quantities;
missing quantities remain null. The condensed API-key rows report key
health and only quota data the provider actually exposes.

To enroll an Antigravity account, sign in with `agy` and run
`sr agy add <label>` with the intended server selected. Repeat for each Google
account. Subrouter validates each grant and stores an independently
refreshable profile. `sr status` shows the verified email, plan, and available
quota for each model family when Google exposes them. See the
[Antigravity guide](docs/antigravity.md) for protocol and account details.

Subrouter rejects the same refresh grant under two labels and preserves that
grant identity when Google rotates the stored token. It deliberately does not
trust unsigned JWT claims to decide account identity. Two independently
authorized grants for the same Google user cannot be proven equivalent from
AGY's credential format and may therefore be stored under distinct labels.

Kimi's CLI owns one global OAuth login, while Subrouter can keep additional
subscription logins in isolated profiles without switching or rewriting that
global credential. The global CLI login appears in `sr kimi list` as
`not routed`; `sr status` shows only independently authorized profiles that the
proxy can safely refresh. This prevents a serving daemon from redeeming the
CLI's rotating refresh-token chain and silently signing the interactive client
out. Kimi does not expose the account email, so give each managed profile a
recognizable local label:

```bash
sr kimi login work
sr kimi login personal
sr kimi list
sr kimi remove personal
```

Use the Messages endpoint under `/kimi/v1` from a compatible client. Labels
identify managed profiles, and each profile refreshes independently.

Kimi Code subscription API keys can also be added with
`sr add-key --provider kimi`. Kimi documents that every device and API key under
one membership shares the same quota, so extra keys are failover credentials,
not additional quota pools. The current API-key response does not expose a
verified membership owner identity; use distinct labels and do not assume two
keys represent separate subscriptions.

### Qwen

Clients use `/qwen/v1` with the router's proxy token and the
`openai-completions` protocol. Qwen.ai subscriptions, Token Plan and Coding
Plan accounts share this route. Healthy OAuth subscriptions are preferred
before API-key accounts. A successful fallback stays sticky for the session.
Each account keeps its backend's credentials, upstream and quota state.

```sh
sr qwen subscription login personal
sr add-key --provider qwen --backend token-plan
sr add-key --provider qwen --backend coding-plan
```

`sr status` groups these accounts under Qwen. Its JSON account records name
`provider: "qwen"` and a `backend` of `subscription`, `token-plan`, or
`coding-plan`. Existing account IDs and saved credentials remain valid.
The older `--provider qwen-token` enrollment spelling remains supported.
`--provider qwen` without a backend retains Coding Plan enrollment.

A model-entitlement rejection can try another account with the same requested
model. Quota and credential failures are charged to the backend that rejected
that attempt. Invalid parameters and context-limit errors pass through.
Subrouter never replays a stream after output has reached the client.
`/qwen-oauth/v1` and `/qwen-token/v1` remain explicit backend routes, and
`X-Subrouter-Account-ID` pins one account without cross-account failover.
`/qwen-anthropic` continues to use Token Plan's Anthropic protocol; the unified
OpenAI route does not translate Anthropic messages into subscription requests.

#### Qwen.ai Plus/Pro subscriptions

Qwen.ai Plus/Pro uses a browser OAuth login, separate from Alibaba Model Studio
Coding Plan and Token Plan API keys. Authorize an isolated subscription on the
selected router:

```sh
sr qwen subscription login work
sr qwen subscription list
sr qwen subscription remove work
```

Login prints a Qwen authorization link and user code. The selected server must
advertise `qwen-oauth` account import before login starts. The server verifies
the account with Qwen's authenticated userinfo endpoint, stores the grant in
its own private profile, and refreshes it under the account mutation lock.
The plain Qwen CLI's login files are never imported or changed.
Each membership can appear under only one label. Rotated grants awaiting an
identity check are kept for recovery and cannot serve requests until verified.

Use `/qwen/v1` to combine this subscription with enrolled plan accounts, or
`/qwen-oauth/v1` to use only Qwen.ai subscriptions. The explicit subscription
catalog is available at `GET /qwen-oauth/v1/models`. Catalogs describe the
selected backend. Requested model availability is checked by that backend.

For pi, configure the provider with `baseUrl` ending in `/qwen/v1` and
`api: "openai-completions"`. Set `compat.supportsDeveloperRole: false` on each
Qwen model entry: Alibaba's plan API accepts the `system` role for instructions
and rejects `developer`. The unified route accepts `qwen4.0-max-preview` with
Token Plan even when its catalog advertises the alias `qwen4-max-preview`.

`sr status` and `/_subrouter/usage-status` report the authenticated membership
and account health. Remaining weekly quota uses Qwen's separate web
entitlement service; the coding OAuth grant cannot authorize that endpoint.
Create an optional isolated web session through Qwen's official sign-in page:

```sh
sr qwen subscription quota-login work
sr qwen subscription quota-logout work
```

Quota login requires Firefox and `sqlite3` with read-only JSON output support.
It opens a dedicated Firefox profile on Qwen's official page. Complete normal
sign-in, then quit that dedicated Firefox instance. Subrouter reads only its
persistent Qwen refresh cookie after exit and deletes the temporary profile.
Existing browser profiles are not accessed. No email code or bearer token is
entered into Subrouter. This grants broad web-account access, beyond quota reads.

The selected router independently checks the web profile against its enrolled
inference account and pins the web account's stable identity. It stores a versioned session in a separate private quota
profile and renews short-lived access tokens using that session's own cookies.
Rotated cookies and tokens are saved before later owner or quota checks; a
session awaiting verification cannot supply quota until those checks succeed.
The web session has broad account privileges. Its cookies go only to the fixed
Qwen authentication host, and its bearer goes only to the profile and
entitlement endpoints. Redirects are rejected. No browser process is needed
for later quota polling or session renewal, and no web credential is sent to
inference or logged.

An interrupted import retains the original enrollment privately on the client.
Run the same `quota-login` command to retry it without another sign-in.
Use `quota-login --fresh <label>` to discard only a pending enrollment and
start another sign-in, preserving the server's active quota authorization.
The server stages rotated candidates separately and replaces existing quota
authorization only after identity and quota validation succeed. Successful
import removes the client's staged credential; only the server renews it.

If Qwen revokes or expires the renewable web session, status says
`quota login needed` and retains the last measurement with its observation time.
Run `quota-login` again to restore
telemetry; inference remains authenticated by its independent rotating grant.
`quota-logout` deletes only the web authorization; removing the account deletes
both profiles. Routed token consumption is still recorded independently by
`/_subrouter/token-usage`.

### Qwen Token Plan accounts

For automatic Token Plan quota authorization and renewal, provide a private
JSON file containing an Alibaba AccessKey pair for the account that owns the
plan. This is separate from the Token Plan model API key:

```json
{"access_key_id":"<Alibaba AccessKey ID>","access_key_secret":"<Alibaba AccessKey secret>"}
```

Keep the file mode `0600`, then enroll it for the selected account:

```bash
sr qwen login --access-key-file ~/.config/subrouter/alibaba-renewal.json --console-account you@example.com qwen-token:large-plan
```

Use a dedicated RAM user. Alibaba's [Token Plan authorization requirements](https://www.alibabacloud.com/help/en/model-studio/token-plan-permissions-and-usage#tppu-h-access)
list `AliyunTokenPlanReadOnlyAccess`, `AliyunBSSReadOnlyAccess`, and Model
Studio console access. For personal quota reads, select **Other → Administrator**
under **Account Management → Permissions** in the Model Studio console for
the plan's region. The quota gateway requires the Administrator permission
and rejects **Subscribe Plan** alone with
`BailianGateway.AuthorityPolicies.NoPermission`. Model Studio membership is
separate from RAM policies. A user who has not joined the workspace receives
`BailianGateway.Team.NotAuthorised` even after token issuance succeeds.

Token issuance also requires `modelstudio:GenerateCLIAccessToken`. Add a
custom policy for that action rather than granting full access:

```json
{"Version":"1","Statement":[{"Effect":"Allow","Action":["modelstudio:GenerateCLIAccessToken"],"Resource":["*"]}]}
```

The console Administrator role grants broad workspace administration beyond
quota reads. Billing read access covers other Alibaba Cloud products too.
Subrouter validates actual Token Plan usage before saving
or uploading the credential. The model API key is unchanged. Optional
`console_region`, `console_site`, `console_switch_agent` and `security_token`
fields preserve the vendor connection scope. An STS credential can renew only
while that credential remains valid.

Subrouter calls the signed OpenAPI directly when console authorization expires,
retries the quota request once, and saves the replacement token only after the
business request succeeds. Concurrent processes share the account credential
lock. No Alibaba CLI or running browser is needed. Remote servers must support
renewable Qwen credentials before enrollment, so an older server cannot silently
discard the AccessKey pair.

Browser-only console authorization is also available, but its token expires
and cannot renew without an AccessKey pair:

```bash
sr qwen login --console-account you@example.com qwen-token:large-plan
```

Subrouter opens Alibaba's official console authorization page in your default
browser and receives the localhost callback directly. No Alibaba CLI is required.
This authorization grants console account access beyond quota reads. Subrouter
stores it in an account-isolated profile, separately from the model API key.
The optional sign-in label becomes the account name
because Alibaba's console API exposes a stable billing instance ID but not the
login email. If two keys share that label, their saved labels are appended to
keep the rows distinct. Afterwards
`sr status` reports the vendor-owned plan and every quota-window
percentage and reset time Alibaba actually returns. A window omitted by Alibaba
is omitted from the table rather than displayed as empty or inferred. `auth ok` means
the vendor accepted that key for its authenticated model-list endpoint; it does
not claim that a generation was spent or that quota remains. Other vendors
remain `not exposed` when no quota API is available.

The console credential is used only for optional quota telemetry. A
browser-only profile reports `login needed` after its token expires. Enroll an
AccessKey file for automatic renewal, or repeat the browser login for another
temporary session. This is separate from model-key health and does not disable
the inference account. Monthly quota and extra-pack Credits remain separate,
and missing quota windows are never interpreted as unused or unlimited quota.

Store multiple Qwen accounts with distinct labels; each key remains a separate
schedulable account while the Token Plan's two protocol routes share that pool:

```bash
sr add-key --provider qwen-token  # enter label "large-plan"
sr add-key --provider qwen-token  # enter label "small-plan"
```

Those saved labels remain the unique management identifiers; reusing one
updates that account instead of creating a second one. `sr status` normally
shows the friendlier console login, while list/remove commands use the same
provider-qualified saved labels as other Subrouter accounts:

```bash
sr list
```

Adding a key targets the selected serving server. Removing an account from a
selected server is not implemented yet; `sr remove` is only available when the
operator explicitly binds the command to the exact local state with
`SUBROUTER_STATE_DIR`. This avoids reporting success after editing a different
store from the running daemon.

Configure the harness for `/qwen/v1` and select a model the pool serves.
Subrouter handles account selection and retries before streaming output.

### Two protocols against one subscription

Some vendors serve the same subscription over both the OpenAI and the Anthropic
wire protocol. Alibaba's Token Plan is the current example, which is why it has
two entries: `/qwen-token` speaks OpenAI-compatible JSON, and
`/qwen-anthropic` speaks Anthropic Messages. Subrouter forwards bodies
unchanged, so an Anthropic-shaped client can run on that subscription without
any translation in the proxy — the vendor does the adaptation:

```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:31415/qwen-anthropic \
  ANTHROPIC_AUTH_TOKEN=subrouter claude
```

The two entries differ in one detail worth knowing if you add a provider like
this. The OpenAI base already ends in `/v1`, so a client's own `/v1` is
collapsed to avoid `/v1/v1`. The Anthropic base stops at `/apps/anthropic` and
the client appends `/v1/messages` itself, so there the version segment is
preserved — collapsing it produces the duplicated path the vendor documents as a
404.

### Declaring a provider without a release

A provider whose only distinguishing feature is its base URL — a subscription
plan on its own host, a self-hosted gateway, a relay — does not need code:

```bash
sr serve --openai-compatible acme=https://gateway.acme.test/v1
sr serve --openai-compatible 'acme|acme-relay=https://gateway.acme.test/v1'
```

A declared provider gets the same routing, authentication, import, and CLI
handling as a built-in one. A standalone local or remote `sr add-key --provider <name>`
carries the validated custom name to the serving process, which accepts the
account only when that process declared the provider. Declarations are rejected if they claim a name or path
segment that Codex, Claude, or a built-in provider already routes on, since that
would silently redirect traffic which already had a home. Providers are read on
every request and declared once at startup, so they cannot change while the
server is serving.

## Multi-tenant mode

One self-hosted Subrouter can serve several isolated tenant pools under `<state-dir>/tenants/<id>/` (same layout as the single-tenant state dir). `sr tenant create <name>` registers a tenant against a named server's admin API (or the local state dir on the server host) and prints an `srt_<32 hex>` key once; only its SHA-256 hash is stored in `tenants.json`.

Clients authenticate by base URL prefix, because agent CLIs can only override base URLs: point Codex at `https://host/t/<key>/v1` and Claude Code at `ANTHROPIC_BASE_URL=https://host/t/<key>`. The key is also accepted as a Bearer token or `x-api-key` header (Claude Code's `ANTHROPIC_AUTH_TOKEN` lands there). Account selection, sticky sessions, usage scoring, and transcripts are all scoped to the tenant's pool; an unknown or revoked key gets a 401. Requests without a tenant key keep the legacy single-tenant behavior.

`sr server add <name> --url <url> --tenant-key srt_...` stores the key on a server entry, after which the enrollment and status commands operate on that pool. Tenant CRUD lives on the admin-gated `/_subrouter/tenants` endpoints; tenant-scoped reads and account import (`/t/<key>/_subrouter/{accounts,account-status,usage-status,sessions,account-import}`) are authorized by the tenant key itself.

## Selection policy

On startup, Subrouter fetches current Codex usage for OAuth accounts and scores each account by its most constrained usage window. The scheduler keeps existing sessions sticky. For a new session it protects low-headroom accounts, spends healthy quota that resets soonest, then breaks ties by live assigned-session counts.
If all else ties, subscription OAuth accounts are preferred before API-key accounts.

The server refreshes usage scores every 10 minutes by default. Configure score refresh with `subrouter serve --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`. If `--fetch-usage=false`, scheduled score refresh is disabled because fresh usage is required.

By default, OAuth accounts are forwarded to `https://chatgpt.com/backend-api/codex` and API-key accounts are forwarded to `https://api.openai.com`. Subrouter accepts either `/v1/responses` or `/responses` from clients and normalizes the path for the selected account type.

Live headroom comes from Codex subscription usage. API-key spend comes from the OpenAI organization usage endpoints through stored `sk-admin-*` keys. Claude profile usage comes from the Anthropic OAuth usage endpoint when profile credentials are readable.

See [docs/saturation.md](docs/saturation.md) for the 5h/7d placement strategy and simulation tests.

Claude Haiku, Sonnet, and Opus message requests can move an existing session
to an account whose weekly quota would otherwise go unused. Within the
highest eligible manual priority, the earliest quota-loss deadline wins:
the weekly reset, or an earlier configured subscription end. A destination
needs fresh evidence of positive quota in every applicable window and more
weekly quota than its average pace requires. For example, 99% left with
40 hours until reset qualifies, as does 5% left with one hour until reset; a
fresh 99% week does not. Successful sessions stay on the earlier deadline
until actual exhaustion, which triggers normal account failover. A fresh
short-window reset can make that account eligible again.

Moves reserve real admission capacity and commit their routing assignment
only after a successful response. Explicit account pins and Fable retain their existing policies. Consumption is best effort:
low traffic or short-window limits can leave weekly quota unused. Status rows
show account state, not consumption order; `active` identifies the saved
profile.

Warm Claude sessions on healthy expiring quota prefer the account's bounded
admission queue over proactive spill to a later-reset account. This also
applies below the new-session quota floor while usable quota remains ahead
of pace. A full queue, actual quota rejection, or an account pause still
allows failover. Cold placements retain ordinary load spreading.

Physical concurrency defaults to six requests per account and model. For a
busy Haiku workload, configure a higher bounded cap when starting the server:

```bash
subrouter serve --admission-limit claude/haiku=16
```

The flag is repeatable and accepts limits from 1 through 64. A Haiku family
override shares one cap and rate-limit pause across Haiku aliases and versions
on each account. It leaves the requested upstream model unchanged. Opus,
Sonnet, and other models retain their defaults unless separately configured.
The cap is a local concurrency budget, not a provider entitlement: real 429
responses still pause requests and reopen capacity gradually. Check queue
length, latency, throttles, and process memory when increasing it.

During container upgrades, worker generations can overlap while existing
streams finish. Set `SUBROUTER_ADMISSION_DIR` to the same private directory on
host-local storage for every generation to share the physical concurrency cap.
For example, set it to `/var/lib/subrouter/admission` in the worker config's
environment. Mount that directory into every worker container at the same path.
Keep it in persistent state, rather than a runtime directory that service
shutdown removes.

Shared admission preserves each worker's local queue order and gives waiting
generations a turn before fresh requests reclaim released capacity. Cancellation
and process exit release their permits. A candidate with different limits or
an incompatible shared-store format remains unready while an older generation
is alive. After all workers have exited, a new policy can be installed normally.
Do not remove an admission directory while workers are using it.

`/_subrouter/traffic` reports default and configured admission limits, plus
each bucket's configured limit, effective limit, active requests, and queued
requests. `peak_demand` records the highest simultaneous running, queued,
and arriving attempt count at that gate, including rejected arrivals.
`queued_total` counts queue entries; `queue_wait_count`, `queue_wait_ms_sum`,
and `queue_wait_ms_max` measure completed waits, including cancellations and
pause rejections. These process-lifetime counters measure work offered to
Subrouter. They cannot reveal work a client has not submitted or reconstruct
historical peaks from before the counters existed. Peaks from different
accounts or models need not have happened at the same time.

With shared admission enabled, `shared_active` reports occupancy across
generations for each listed bucket. The other counters remain local to the
reporting worker; query draining generations separately when investigating
offered demand during an upgrade.

Use serving-account token usage to verify quota consumption; an
initial placement log can be followed by an admission spill or quota retry.

## Account policy

Use `sr account list` against a selected self-hosted server to find each
provider-qualified account ID. The following commands use that server's stored
admin credential:

```bash
sr account disable <provider> <account-id>
sr account enable <provider> <account-id>
sr account priority <provider> <account-id> <integer>
sr account ends-at <provider> <account-id> <RFC3339|clear>
sr account renews-at <provider> <account-id> <RFC3339|clear>
sr account remove <codex|claude> <account-id>
```

Accounts are enabled with priority `0` by default. Priority ranges from
`-1000` through `1000`. A higher integer wins. Subrouter first applies the
usual provider, authentication, quota, model, and retry eligibility checks.
It then keeps the highest currently eligible priority tier. Its existing
quota-aware scheduler chooses within that tier.

Disabled accounts are excluded from routing. Existing sticky sessions remain
on their assigned enabled account, but are reselected if that account is
disabled or removed. An explicitly forced enabled account remains selectable
even when it has lower priority. Removal is currently supported for Codex and
Claude accounts. `sr account remove` durably deletes the
credential, policy entry, and session assignments for that provider-qualified
account before reloading the live pool.

For an account that will not renew, set `ends-at` to its known subscription
end or planned closure time, including a timezone. Subrouter drains available
Claude quota toward that deadline and excludes the account once it ends.
Requests already streaming may finish. Credentials and session history are
retained. `renews-at` records an expected renewal for display only; it never
proves quota recovery or changes access. Neither date is inferred from quota
reset times or advanced automatically. `clear` removes a date.

```bash
sr account ends-at claude account@example.com 2026-11-08T00:00:00-08:00
sr account renews-at claude account@example.com 2026-12-01T00:00:00-08:00
sr account ends-at claude account@example.com clear
```

The authenticated account PATCH endpoint accepts `ends_at` and `renews_at`
as RFC3339 timestamps or `null` to clear. Omitted fields preserve their
previous values. `sr status`, `sr account list`, and `sr status --json` show
configured dates and distinguish expired accounts from disabled accounts.

The internal dashboard displays each account's enabled state and priority. It
is read-only. Use the CLI for policy changes.

## Token usage

The server counts the tokens every successful model turn spent, per UTC hour, provider, serving account (the final one after any failover), model, and client. It reads only the usage block the provider reports at the end of a response: OpenAI Responses (`response.completed` over SSE or WebSocket, or a plain JSON reply), chat completions (`usage.prompt_tokens`/`completion_tokens`), and Anthropic messages (`message_start` plus `message_delta`, or a plain JSON reply). A turn whose usage could not be read still counts in `requests` and in `requests_without_usage`, never as a zero-token turn.

Counts follow OpenAI's convention: `input_tokens` is every prompt token, and `cached_input_tokens` and `cache_write_input_tokens` are parts of it (Anthropic's cache reads and writes are added back in to match). `reasoning_output_tokens` is part of `output_tokens`.

Subrouter can report usage by the configured `X-Subrouter-Client` label.
When the client leaves that header unset, Subrouter uses a hashed user label
or a known tailnet node name where available.

```sh
curl -s -H "Authorization: Bearer $SUBROUTER_ADMIN_TOKEN" \
  "https://subrouter.example/_subrouter/token-usage?since=24h"
```

`since` takes a duration (`24h`, the default) or an RFC3339 time, and reaches back at most 30 days. The reply is `{"since", "generated_at", "rows": [...]}`, one row per hour, provider, `account_id`, model, and client, with `requests`, `requests_without_usage`, `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, and `reasoning_output_tokens`. The endpoint needs admin access.

For a team rollup by computer and connected account, use the private
`/_subrouter/device-usage` endpoint with the same `since` parameter. It
aggregates the retained rows by provider, serving account, model, and client
label and returns first/last hour, request and token totals, account switches,
and upstream errors. `X-Subrouter-Client` is the client label; configure a stable label in the client when it supports custom headers. This view
contains counters only and is admin-gated; it does not store or return
prompts, completions, credentials, or raw IP addresses.

Rows also carry these fields, each left out when zero, so older logs and older readers still work:

- `account_switches`: turns served by an account that had not served the same session and model within the last hour, while another account had. Caches are per model, so the key is the session and its pool model, and each keeps the last four accounts that served it: concurrent requests of one session that finish out of order on the accounts one failover moved between count that failover once. `account_switch_input_tokens` is the cold part of those turns' input (input minus cache reads), the prompt that went upstream without a warm cache. `account_switches_in_request` is the part a retry layer caused mid-request (failover after the placed account failed); the rest moved at placement (eviction, rebalance, or a reconnect after a failed WebSocket turn). Turns the fallback chain answers (`account_id` `fallback`) are not tracked, and neither are sessions named only by a one-shot `Idempotency-Key` or the per-connection fallback id. The memory is in process, bounded at 20,000 sessions with the least recently seen forgotten first, so the first turn after a restart is never a switch.
- `ttfb_count`, `ttfb_ms_sum`, `ttfb_ms_max`, `ttfb_ms_buckets`, and the same four for `duration`: time from the request's arrival to the first response byte and to the end of the response (for a WebSocket turn, from its `response.create` to the first upstream message and to the terminal event). Buckets are counts per upper bound of 250 ms, 500 ms, 1 s, 2 s, 4 s, 8 s, 16 s, 32 s, 64 s, 128 s, 256 s, then everything slower, with trailing empty buckets dropped. Sums, counts, and buckets add across rows and the max takes the larger, so any set of rows can be merged and a percentile estimated from the buckets.
- `stop_reasons`: turns by the provider's stop or finish reason (`end_turn`, `tool_use`, `max_tokens`, `stop`, `length`, `completed`, `incomplete:max_output_tokens`, `failed`, ...). At most 16 labels per row; the rest count as `other`.
- `upstream_errors`: model requests whose final upstream response was not 2xx, by status (`{"429": 3}`). They are not counted in `requests`.

`sr status` against a server prints one line per provider for the last 24 hours: turns, input tokens and the cached share, account switches with the input tokens they sent cold, the estimated p95 time to first byte, and upstream errors. Rate-limit headroom per account is not repeated here; it is the quota windows `sr status` already shows from `/_subrouter/usage-status`.

Subrouter writes usage counters and attribution fields to `token-usage.jsonl`
next to the session store every few minutes and at shutdown. It keeps 30 days of
records. It counts a turn served by the configured Fable fallback under
`account_id` `fallback`.

## Security defaults

- Bind to `127.0.0.1` unless explicitly exposed.
- Do not log tokens, refresh tokens, API keys, request bodies, or full Authorization headers.
- Keep Subrouter-managed credentials under `~/.subrouter/codex` locally and in the persistent state directory on shared servers.
