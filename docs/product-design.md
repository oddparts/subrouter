# Subrouter product design

Subrouter lets people use subscriptions across coding harnesses, access models
from multiple providers, and automatically balance usage across account limits.
One person can use several pools, and several people can share a pool.

## Connect harnesses to the service

Users enter the service URL and pool key in their harness's native settings
and start it with its usual command. The harness connects directly and can
discover and request the models its provider interface supports. Preserve
streaming, tool calls, and native resume. Harnesses own their configuration,
direct provider sign-ins, session files, and recovery.

Provider support includes account enrollment and server-side routing for the
provider's protocol.

## Operate and inspect pools with `sr`

Operators enroll provider accounts from a client machine and choose which
pools can use them. Use `sr` to select a server, manage accounts, pools, and
keys, and inspect model availability, usage, and failures. Server selection
in `sr` changes only its own target. Provide human-readable and structured
status so operators can diagnose issues and other tools can consume it.

## Route automatically and preserve model choice

Subrouter handles placement, credential refresh, retries, and failover
automatically. Use current evidence about the quota limits that apply to the
request and when they reset. Keep a healthy conversation on its account when
moving would waste cached context. Recovery must avoid replaying output that
the client already received.

The requested model stays fixed. If a subscription and a token plan offer the
same model, either route can serve it when the account is eligible. Map
equivalent model IDs explicitly when a provider uses different names on
different plans. An account pin narrows the choices further. If all eligible
accounts are exhausted, return a quota error with the next known eligible reset
time so the harness can decide when to retry. Report other failures with a
reason the harness can act on.

Failover stays within the selected pool. To allow metered overflow, the
operator makes a billed account eligible in that pool ahead of time.
Separate API and subscription pools keep those spending decisions independent.

## Container-first deployment

| Method | What must work |
| --- | --- |
| Self-hosted container | The release image is the primary deployment. The operator mounts persistent state and the server access credentials. A remote client can connect and enroll provider accounts, and recreating the container with the same state preserves the pool. Compose is a working example. |
| Direct process | `subrouter serve` runs the same service as a native process. Use a loopback listener for local work or configure client authentication for a shared listener. |

The container runtime or the operator's process manager handles startup and
restarts. Provide health, readiness, and drain operations so the operator can
check a candidate instance and let accepted streams finish during replacement.
A named server is an explicit target. Report its connection failure to the
caller and let the caller choose a different target.

## Isolate pools and scope access

A tenant is an isolated pool with its own accounts, routing state, sessions,
and usage. For example, coding harnesses can use a subscription pool while
API jobs use a metered pool. People can have keys to several pools, and several
people can have keys to the same pool. Reusing a session identifier across pools
leaves each assignment independent. Limits imposed by a provider still follow
the upstream account.

Issue labeled, independently revocable credentials scoped to a pool and its
permissions. A normal inference key can also read its pool's model availability
and quota status. Enrollment and administration have separate authority.
Subrouter owns the provider credentials and uses them to make upstream
requests on the client's behalf.

## Collect provider usage

Start with the provider's usage API and an enrolled credential. Evaluate
each account type and signal separately. A credential that can serve
inference may lack access to quota windows, reset grants, or balances.
When a provider requires separate authorization for usage, make it an
explicit enrollment for the selected account and pool.

A provider-specific browser flow is a last resort when the account type
needs a usage signal that the normal authorization cannot supply. Keep
it in an isolated client-side enrollment tool with a fresh, disposable
profile. Explain what the grant can access before enrollment. Bind the
grant to the verified account through the protected enrollment interface.
Routine inference and status refresh use the server's enrolled credentials.
They never open a browser, inspect workstation profiles, or read Keychain.

## Report usage and export telemetry

Show quota windows and their reset times, available reset grants, credit
balances, token usage, rate of consumption, and metered spend. Keep those
measurements distinct. Attribute them to the pool, provider account, and
labeled client credential where applicable. Keep detailed account and client
reporting under operator access.

Report the source and observation time. Distinguish provider measurements
from estimates. When a poll fails, mark the last good reading as stale. Use
unknown when there is no usable reading. A missing grant, denied permission,
or telemetry failure supplies no evidence that inference quota is exhausted.
Apply confirmed quota evidence only to the accounts, models, and windows
it covers.

Export operational telemetry through standard interfaces that an operator can
connect to their monitoring stack. Cover request rates, errors, latency,
retries, and quota. Prometheus metrics and OpenTelemetry are ways to carry
those signals. Monitoring and usage reporting must work with transcript
recording disabled.

Subrouter must export enough evidence for an independent consumer to
reconcile reported calls with individual requests, upstream attempts,
usage and charges. Include stable correlation references and disclose
missing data. Keep detailed records out of metric labels. The consumer
joins these records to client telemetry and optional transcripts to
explain sessions, agents and subagents. See the
[telemetry contract and build plan](usage-attribution.md).

## Checks for a removal

Identify the workflow the code supports and exercise the entry point users
will rely on after the change.

| Decision being tested | Acceptance check |
| --- | --- |
| Change deployment tooling | Start the release image with fresh state. From a separate client, enroll an account and stream a request. Recreate the container with the same state and check account and session continuity, readiness, and draining. Check a direct `serve` run on loopback. |
| Change a client route or provider adapter | Run the actual Pi, Claude Code, Codex, OpenCode, and AGY clients against a Subrouter container with the documented client configuration and an ordinary inference key. Exercise discovery, streaming, tool calls, and native resume where supported. Use the same subscription pool from two harnesses and exercise provider-specific enrollment separately. |
| Simplify quota handling | Exhaust one account while another plan can serve the same model. Verify automatic failover and the model that actually answered. Exhaust both and check that the harness receives the quota error and next known reset time. Check that recovery preserves output already delivered. |
| Change pool isolation or credentials | Create separate API and subscription pools. Reuse a session identifier in both. Exhaust one pool, then verify that the other stays usable and its accounts are never charged by the exhausted pool. Revoke one of two labeled keys and confirm that the other still works. |
| Change permissions | Use an inference key to read quota in its own pool and send a request. Exercise account enrollment and administration with their respective credentials and verify that each credential's authority stays scoped. |
| Change provider usage collection | Verify fresh, stale, and unknown readings. Deny a telemetry grant while inference remains available, then test a confirmed quota refusal for the affected account and model. If enrollment requires a browser, verify that only the explicit client action opens it and that refresh works after the profile is removed. |
| Change reporting or telemetry | Turn transcript recording off. Verify that a harness can read pool quota, that the operator can attribute usage to the right pool and key, and that a standard collector receives operational metrics. Replay the detailed export into an independent consumer and reconcile counts across retries, duplicate delivery and a restart. |

Use synthetic accounts and mock upstreams for automated regression checks.
Run `go test ./...` before handing off a code change. Exercise changed release
workflows with the same client permissions and network entry point a user uses.

[Provider adapters](provider-adapters.md) · [Production readiness](production.md) ·
[Container example](../deploy/docker/README.md) · [Routing and state](design.md)
