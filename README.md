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

## Codex CLI

`subrouter codex` is a direct Codex wrapper. Use it anywhere you would use `codex`:

```bash
subrouter codex
subrouter codex exec "your prompt"
subrouter codex --version
```

The wrapper is intentionally opt-in. Plain `codex` keeps Codex's normal direct
OpenAI configuration and does not depend on a running Subrouter; `sr codex`
routes that process through the configured Subrouter account pool. A session
started or migrated through the wrapper should be reopened with the directly
copyable `sr codex resume <session-id>` form.

The wrapper launches the child with an authenticated custom provider pointed at
Subrouter:

```toml
model_provider = "subrouter"
[model_providers.subrouter]
base_url = "http://127.0.0.1:31415/v1"
experimental_bearer_token = "subrouter"
wire_api = "responses"
supports_websockets = true
```

Bare `sr codex`, `sr codex resume` and `sr codex fork` put this provider in
their own Codex home, `~/.subrouter/codex-home`, instead of passing it as `-c`
flags. Codex runs a warm shared background server per Codex home, but any `-c`
flag makes it start a cold in-process server on every launch. That home's
`config.toml` is regenerated each launch from yours, plus the provider; settings
Codex saves there from inside `sr codex` (`/model`, dismissed notices, project
and hook trust) are kept unless you change the same setting in your own config.
Every other entry links to your Codex home, so sessions, auth, skills and
plugins are shared with plain `codex`. Launches that need per-launch settings
(`-m`, `-c`, `--profile`, account or user pins, `SUBROUTER_CODEX_BASE_URL`,
the built-in local relay, `exec`) keep the `-c` flags. Set
`SUBROUTER_CODEX_SHARED_DAEMON=0` to always use them.

`sr codex` never edits your own `~/.codex/config.toml` and does not depend on
`~/.codex/auth.json`. This is intentional: an expired or logged-out local ChatGPT credential must not prevent
a request from reaching Subrouter, where the selected pool account is applied.
Do not set a dummy `OPENAI_API_KEY`; the wrapper supplies a non-secret provider
token only for the local hop. Subrouter replaces it with the selected account
before forwarding. Responses and realtime WebSocket requests use the same
route. Resume through `sr codex resume ...` so the provider overrides are
present on the resumed process.

`sr codex` owns its routing overrides. It removes older Subrouter provider,
backend `-c`, and local-provider `--oss` values from a copied or saved command
before adding the selected server, preventing another provider or a retired URL
from overriding the current configuration. Session managers can preserve the
opt-in launcher identity via the exported `SUBROUTER_CODEX_LAUNCHER` and
`SUBROUTER_CODEX_RESUME_COMMAND` variables; their value follows the invoked
`sr`, `subrouter`, or `cx` alias.

Override the subrouter URL with `SUBROUTER_CODEX_BASE_URL` if needed. See [docs/codex.md](docs/codex.md) for details and the custom-provider fallback.

If `SUBROUTER_CODEX_BASE_URL` is not set, the wrapper uses local `127.0.0.1:31415/v1`. To make `sr codex`, Codex Desktop's app-server, and the default `sr` usage view use a remote Subrouter, register and select a named server:

```bash
sr server add team --url http://100.64.0.1:31415 --default
```

For a server reached through Tailscale, record its exact node ID so a MagicDNS
rename does not strand clients:

```bash
sr server add team \
  --url http://current-host.example.ts.net:31415 \
  --tailscale-node-id nEXAMPLE11CNTRL \
  --default
```

Subrouter loads `tailscale status --json`, requires an exact node-ID match, and
only trusts the stored URL when its host is still one of that node's advertised
addresses and its health check passes. Otherwise it rebuilds only the URL host,
tries the node's current MagicDNS name and Tailscale IPs, health-checks the
candidate, and atomically updates the server registry. It never matches a
similar hostname, and discovery is time-bounded and fail-closed. The CLI is
found through `PATH` or the standard macOS Tailscale app bundle; set
`SUBROUTER_TAILSCALE_BIN` only for a non-standard installation.
Replacing a named server with a different `--url` clears its prior node binding
unless `--tailscale-node-id` is supplied again. If discovery for the unpinned
default fails, `sr codex` may use a healthy local daemon under the normal local
fallback policy; an explicit environment pin remains fail-closed.

`sr server add --default` and `sr server use <name>` write these top-level keys in `CODEX_HOME/config.toml`, or `~/.codex/config.toml` when `CODEX_HOME` is unset:

```toml
openai_base_url = "http://100.64.0.1:31415/v1"
chatgpt_base_url = "http://100.64.0.1:31415/backend-api"
experimental_realtime_ws_base_url = "http://100.64.0.1:31415/v1"
```

Use `--no-codex-config` to change only Subrouter's selected server. Use `sr server use local` or `sr server clear-default` to return to the local daemon and rewrite Codex config to `127.0.0.1:31415`.

The server name is only a local nickname. Use whatever matches your setup, such as `team`, `prod`, or `staging`. For a one-off command, set `SUBROUTER_SERVER=team` (`SUBROUTER_CODEX_SERVER` is an older alias; when both are set, `SUBROUTER_SERVER` wins).
Rename a local server nickname with `sr server rename <old> <new>`.

Top-level `sr` account commands follow the selected target. If `sr server use team` is active, `sr add`, `sr add-key`, `sr list`, `sr status`, `sr usage`, and `sr pick` talk to that server. If the selected target is local, those same commands use the local account store. Commands without a remote-safe implementation fail before editing local auth when a server is selected. Use `SUBROUTER_SERVER=local sr <command>` for a one-off local command.

Set `SUBROUTER_CODEX_USER_EMAIL` to attribute Codex traffic to a teammate:

```bash
SUBROUTER_CODEX_USER_EMAIL=alice@example.com subrouter codex exec "your prompt"
```

Force a specific Subrouter account, including an API-key account, with `SUBROUTER_CODEX_ACCOUNT_ID`:

```bash
SUBROUTER_CODEX_ACCOUNT_ID=team-codex-1 subrouter codex exec "your prompt"
SUBROUTER_CODEX_ACCOUNT_ID=apikey:team-codex-1 subrouter codex exec "your prompt"
```

The wrapper always uses the custom `subrouter` provider with WebSockets enabled
and sends `X-Subrouter-Agent: codex`. These variables add
`X-Subrouter-User-Email` and `X-Subrouter-Account-ID`. Subrouter still replaces
outbound credentials before forwarding upstream.

Codex Desktop is separate from the CLI wrapper. Its app-server reads `CODEX_HOME/config.toml`, and its Electron shell reads `CODEX_API_BASE_URL` at process start. See [docs/codex.md](docs/codex.md) for the desktop routing setup.

## Codex accounts

Personal and team ChatGPT workspaces can use the same email. Add each workspace
with a separate `sr add codex` login and select the workspace in the browser.
New accounts use a stable key derived from the provider user ID and workspace
ID. Email is display data. Existing identifiers stay valid, including after an
email change. Use `sr switch` to choose interactively, or `sr list --ids` when
an exact stable identifier is needed for a script or removal. Adding,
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

The supported Codex commands include `add`, `add-key`, `import`, `list`, `switch`, `g`, `gui`, `gui-switch`, `remove`, `status`, `usage`, `server`, `add-admin-key`, `admin-keys`, `remove-admin-key`, `attach-project`, `claude`, and `gemini`. The older `subrouter cx <command>` form remains as a compatibility alias.

`sr switch` also syncs compatible ChatGPT Codex credentials into:

```text
~/.codex/auth.json
~/.local/share/opencode/auth.json      # provider key: openai
~/.pi/agent/auth.json                  # provider key: openai-codex
```

OpenCode uses XDG data home, so `XDG_DATA_HOME` changes its auth path. pi uses `PI_CODING_AGENT_DIR` when set. Existing unrelated provider credentials in those files are preserved.

Claude profiles are also native Go and use the same Subrouter store:

```bash
sr add claude <profile>                 # 1-year setup token (default)
sr add claude <profile> --token -       # paste an existing setup token on stdin
sr claude login <profile>               # classic browser OAuth login (refresh token)
sr claude list
sr claude switch <profile>
sr claude env
sr claude run <profile>
sr claude proxy [claude args...]
```

`sr add claude` runs `claude setup-token`, which mints a Claude subscription
access token that is valid for one year and has no refresh token. Paste the
printed token at the prompt (or pass it with `--token <token>` / `--token -`);
Subrouter verifies it against Anthropic, records the expiry, and stores it
without ever calling the OAuth refresh endpoint for that profile. `sr claude
list`, `sr add claude`, and server status print the expiry date, warn inside
the last 30 days, and name the re-add command once the token has expired,
because a setup token cannot renew itself. `sr claude login` (or `sr add claude
--oauth`) is the earlier flow: Claude Code's browser OAuth writes a refreshable
credential and the profile name defaults to the account email. Profiles created
that way keep refreshing exactly as before; the two kinds coexist in one store
and one server pool.

`sr claude list` reports only isolated local managed profiles and their local
login state. `sr claude run <profile>` launches one of those profiles directly
and refuses to start Claude when its local login is unavailable. Bare
`sr claude` chooses an initial account preference and launches through the
selected Subrouter server's pooled Claude accounts; `sr claude proxy` does the
same without the picker, and `sr claude proxy --account <profile>` pins one
server-pool account with no failover. Server-pool availability is separate from
local managed-profile login state, so the same label can be usable in
`sr status` while `sr claude list` says its local profile is not logged in.
See [Claude proxy home migration](docs/claude-proxy-migration.md) for the shared
configuration and memory-permission behavior.
Remote server-pool launches need neither local Claude profiles nor a local
Subrouter daemon; Claude arguments such as `--resume <session-id>` pass through
unchanged.

To use other models from Claude Code, point it at `/claude-code`. See
[Use Subrouter models in Claude Code](docs/claude-code-models.md).

Overload (Anthropic 529 or another 5xx) should be rare and brief, and it is
API-wide, so by default Subrouter waits it out on the session's own account,
where its prompt cache lives: it retries after 1s, 2s, 4s and 8s, then every
15s, for up to 8 minutes from the first attempt (no retry starts past that),
then passes the 529 to Claude Code, which gives a request 10 minutes.
`SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT` on the daemon changes the cap (a Go
duration; `0` keeps retrying until the client disconnects) and
`SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL` the steady gap (at least 500ms; the
ramp is capped at it, so `2s` retries after 1s, 2s, 2s, ...). With
`SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER=1` on the daemon a client may choose
its own with the `X-Subrouter-Retry: interval=2s,max-wait=20m` header (either
key optional; the interval is clamped to 500ms-60m and max-wait capped at 60m,
and `max-wait=0` also means 60m: only the operator's `MAX_WAIT=0` makes the
wait unbounded), which is what
`sr claude --retry-interval 2s --retry-max-wait 20m` sends. To retry harder:

```bash
# daemon: every 2s after the ramp, for up to 20 minutes
SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL=2s SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT=20m subrouter serve
# or per launch, when the daemon sets SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER=1
sr claude --retry-interval 2s --retry-max-wait 20m
```

Past 10 minutes Claude Code's own request timeout ends the request first. A
long wait is
logged on its first retry and then about once a minute, and
`/_subrouter/health` counts requests currently waiting under
`overload_retry_held`.

If you really want to move a conversation, start or fork a new session (it is
placed fresh), or launch with `sr claude proxy --account <profile>`. For
operators who prefer it, `SUBROUTER_CLAUDE_OVERLOAD_REROUTE=1` on the daemon
opts in to trying one other account, once per request, after the first two
retries; it costs the conversation its prompt cache. Codex capacity errors
follow the same rule; see
[docs/codex.md](docs/codex.md#selected-model-is-at-capacity).

For manual client configuration, authenticate to the Subrouter proxy rather
than exposing an upstream Claude OAuth token. A trusted local or legacy
single-tenant server accepts the non-secret placeholder `subrouter`:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:31415",
    "ANTHROPIC_AUTH_TOKEN": "subrouter",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude"
  }
}
```

For a tenant-scoped shared server, put the tenant key in the URL path and use
the same key as the auth token:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://router.example/t/srt_REDACTED",
    "ANTHROPIC_AUTH_TOKEN": "srt_REDACTED",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Subrouter-Agent: claude"
  }
}
```

Remote tenant servers must use HTTPS unless they are reached over a verified
Tailscale address. Plain HTTP is allowed only on loopback or after Subrouter
verifies and pins the destination to a loopback or tailnet IP; a `*.ts.net`
name alone is not trusted. Because `/t/<key>` contains a credential, URL logs
and diagnostics must redact that path segment. The
`X-Subrouter-Agent: claude` marker remains required as the agent discriminator;
it does not replace the tenant path or token. `sr claude proxy` sets all three
values correctly from the selected server.
Subrouter then selects a Claude OAuth account from its own store, strips client
auth before forwarding, and adds the OAuth beta header. Claude Code prompt
caching does not require Subrouter-specific cache settings: Subrouter keeps the
same Claude conversation pinned to the same Claude account when that account is
still available, and forwards the client `Anthropic-Beta` values and request
body `cache_control` blocks unchanged.

For Gemini models available through Google Antigravity, see the
[Antigravity guide](docs/antigravity.md).

## API-key providers

Beyond Codex and Claude, Subrouter routes a set of providers that authenticate
with an API key. Each one owns a path prefix, so a client picks a provider by
the URL it calls and Subrouter replaces the outbound credential with whichever
account it selects:

The [provider adapter matrix](docs/provider-adapters.md) distinguishes a server
route from a dedicated native-CLI launcher and records which paths have live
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

For backward compatibility, a router with no managed Antigravity profiles
continues serving its historical host Keychain login. The first successful
`sr agy add` retires that singleton from new routing and makes the explicit
managed inventory authoritative; this avoids adding the same refresh chain to
the pool twice.

Subrouter rejects the same refresh grant under two labels and preserves that
grant identity when Google rotates the stored token. It deliberately does not
trust unsigned JWT claims to decide account identity. Two independently
authorized grants for the same Google user cannot be proven equivalent from
AGY's credential format and may therefore be stored under distinct labels.

Native proxy launchers check the selected router before starting the vendor
CLI. New sessions keep provider-and-working-directory affinity.
Kimi's workspace-relative `--continue` operations keep that same affinity;
Qwen deliberately rejects continue and resume operations, as detailed below.
An explicit Kimi session ID instead keeps provider-and-session affinity across
working directories, without reading vendor session files.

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
sr kimi -p 'Summarize the current changes'
sr kimi --account work -p 'Review this workspace'
sr kimi --session <session-id> -p 'Continue the routed session'
```

The labels are the management and status names; Subrouter does not infer an
email or account name from undocumented token contents. Each profile refreshes
atomically and is independently schedulable; `active` means a persistent session
is assigned, `rec` is the next eligible profile, and `ready` means authenticated
with quota but currently idle.
Plain `kimi` remains direct and interactive. Each routed `sr kimi -p` launch
gets a fresh private `KIMI_CODE_HOME` containing only a routed model config, so
Kimi does not automatically load the user's provider catalog, OAuth token, or
other global Kimi settings. This is configuration isolation, not an OS sandbox:
the child still runs as the user and has the user's ordinary filesystem access.
The child links only the validated `sessions/` directory and
`session_index.jsonl`, so existing and newly written sessions remain resumable
without copying or rewriting the rest of `~/.kimi-code`. Cleanup removes only
the child-local tree and never follows those links. Routed Kimi uses the common
`kimi-for-coding` model with a 262144-token context for both managed OAuth and
verified coding-key accounts, forces the same routed model for subagents, and
disables auto-update for the child. Credential/provider control,
migration/update, and long-lived server modes (`login`, `provider`, `migrate`,
`upgrade`, `update`, `acp`, `web`, and `server`) are rejected;
use plain `kimi` for those direct operations.
Kimi 0.39.0 registers credential/provider and server-launching slash commands
inside the interactive TUI and exposes no supported config or environment
denylist for them. Routed interactive launches therefore fail closed. Prompt
mode does not start that TUI dispatcher, so `-p` remains supported for new
sessions and with an explicit `--session`/`--resume` ID or `--continue`.
New sessions and `--continue` use the working-directory assignment; an explicit
session ID uses the same pooled assignment from any working directory.
This session-link boundary currently requires macOS or Linux; `sr kimi` fails
closed on Windows while plain `kimi` remains available there.
The default routed prompt is pooled and may fail over. `sr kimi --account work -p ...` pins
that child to the exact routed profile or key with no account failover; bare
`--account` opens a pinned-account picker. This per-launch pin does not change
the global recommendation or the corresponding pooled session assignment. `sr kimi
proxy` remains an explicit alias. Put
vendor arguments after `--` when they could be confused with wrapper options.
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
sr qwen --model qwen3.8-max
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

Launch Qwen Code through the selected Qwen pool with:

```bash
sr qwen
sr qwen --model qwen3.8-max
sr qwen --account large-plan
```

Plain `qwen` remains direct. The proxy launcher keeps the normal Qwen session
store but forces Qwen's `--bare` mode for the routed child, so saved settings,
extensions, skills, and MCP servers are not loaded. This is stronger than
setting `OPENAI_BASE_URL`: Qwen deep-merges arbitrary custom `modelProviders`
catalogs through `providerProtocol` and has separate fast, advisor, vision,
compaction, image, voice, and fallback selectors. Bare mode removes that saved
catalog and selector surface; the routed launcher also rejects
`--fallback-model` and `--proxy` and disables the in-session `/auth` and
`/model` provider switches. Qwen can restore a recorded provider when a session
resumes, including its built-in OAuth catalog, so `sr qwen` rejects `--continue`
and `--resume`; use a new routed session or plain `qwen` for that existing
direct session. Direct Alibaba keys are replaced with non-secret process
sentinels so Qwen cannot restore them from `.env`. The process overlay is
removed when Qwen exits and contains no real plan key. If Qwen system-policy
files or their path environment variables are present, the launcher fails
closed instead of hiding administrator policy. Qwen's `serve`, ACP, `review`, and
model-bearing channel-service modes can reload saved environment routing while
they run, and container sandbox relaunches cannot reach the loopback relay or
retain all routing guards. The routed wrapper therefore refuses those modes,
container sandbox flags, and provider-qualified model selectors; use plain
`qwen` when that direct behavior is required.
When Alibaba returns a 429 for one plan account, Subrouter replays the
generation request with another stored Qwen account and moves that sticky
session to the successful account. A launch with `--account` instead pins the
exact plan account and returns that account's error rather than failing over;
bare `--account` opens a clearly labeled pinned picker. `sr qwen proxy` remains
an explicit alias. Account-scoped pinned session identities keep parallel pins
from replacing the pooled working-directory assignment.

Standalone local status probes use the documented vendor default upstream;
custom serving upstreams are not persisted into the CLI configuration.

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

`sr server add <name> --url <url> --tenant-key srt_...` stores the key on a server entry, after which `sr codex`, `sr claude push`, `sr server login/sync`, and the status commands operate on that tenant's pool automatically. Tenant CRUD lives on the admin-gated `/_subrouter/tenants` endpoints; tenant-scoped reads and account import (`/t/<key>/_subrouter/{accounts,account-status,usage-status,sessions,account-import}`) are authorized by the tenant key itself.

## Selection policy

On startup, Subrouter fetches current Codex usage for OAuth accounts and scores each account by its most constrained usage window. The scheduler keeps existing sessions sticky. For a new session it protects low-headroom accounts, spends healthy quota that resets soonest, then breaks ties by live assigned-session counts.
If all else ties, subscription OAuth accounts are preferred before API-key accounts.

The daemon refreshes usage scores used for routing every 10 minutes by default. It never rewrites interactive Codex, OpenCode, or pi auth; only an explicit account-manager command such as `sr switch` does that. Configure score refresh with `subrouter serve --sr-switch-interval 5m`, or disable it with `--sr-switch-interval 0`. If `--fetch-usage=false`, scheduled score refresh is disabled because fresh usage is required.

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

The client is, in order: the `X-Subrouter-Client` header (1-64 characters from `A-Za-z0-9._-`, otherwise ignored); `user:<hash>` from the user email header, the same short hash the request log uses; the tailnet node name behind the connection when the peer is on a tailnet; otherwise `unknown`. `sr codex`, `sr claude`, and the native provider relay send `X-Subrouter-Client` with this machine's short host name; set `SUBROUTER_CLIENT_NAME` to choose another. The header is stripped before the request leaves for the provider.

```sh
curl -s -H "Authorization: Bearer $SUBROUTER_ADMIN_TOKEN" \
  "https://subrouter.example/_subrouter/token-usage?since=24h"
```

`since` takes a duration (`24h`, the default) or an RFC3339 time, and reaches back at most 30 days. The reply is `{"since", "generated_at", "rows": [...]}`, one row per hour, provider, `account_id`, model, and client, with `requests`, `requests_without_usage`, `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, and `reasoning_output_tokens`. The endpoint needs admin access.

For a team rollup by computer and connected account, use the private
`/_subrouter/device-usage` endpoint with the same `since` parameter. It
aggregates the retained rows by provider, serving account, model, and client
label and returns first/last hour, request and token totals, account switches,
and upstream errors. `X-Subrouter-Client` is the client label; the `sr`
launchers use the machine's short host name by default, or
`SUBROUTER_CLIENT_NAME` when a team wants a stable enrolled label. This view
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
