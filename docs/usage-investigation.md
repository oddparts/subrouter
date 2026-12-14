# Investigating a Claude usage spike

This is a worked acceptance scenario for a consumer of the
[Subrouter telemetry feed](usage-attribution.md). It leaves the reporting
tool and storage engine open. Subrouter must make the investigation
possible without reading anyone's transcript.

## Reconcile the reported total

Illustrative output for a **synthetic** 72,000-count fixture follows.
The own-calls column is additive. The tree column already includes children.

```text
Claude    2026-12-12 12:00 to 2026-12-13 12:00 UTC    rpt_example
72,000 counted calls    69,000 linked to sessions    3,000 unassigned
54,000 linked to agent runs    15,000 session only
1,200 counted calls lack token usage

Session / run                       Own calls    Tree calls
ses_example                                         42,000
  Main agent                            8,000       38,000
    Reviewer                           20,000       25,000
      Search                            5,000        5,000
    Tests                               5,000        5,000
  Unknown agent                         4,000
Other sessions                                      27,000
No session                                           3,000
```

The answer here is that the reviewer and its child made 25,000 calls.
Whether they used most of the allowance needs more evidence. Offer the
same ranking by output, uncached input, cache creation, cache reads,
known charges and estimated cost, with a coverage count for each. Show
the largest model, account and client-key contributors, bursts over time,
stops for tool use, failed attempts and account switches. Mark compaction,
background work, retries and tool loops only where an event proves them.
Show which run resumed a child and when. Let an authorized user locate the
matching transcript entry if one exists.


## What an independent reader needs

1. Select the source, authorized pool, provider, counting rule, effective
   UTC hour range and committed checkpoint behind the number. For the
   example, the range is half-open. Fetch the accounting feed through
   that position and count distinct `call.counted` events. Keep the
   watermark, earliest detail, known gaps and signed difference from
   the published count. Do not fill discrepancies with invented calls.
2. Match client evidence to requests, then requests to counted calls and
   attempts. Prefer a unique Subrouter request ID. Otherwise use a unique
   scoped provider request reference, client request reference, or exact
   trace and parent span pair. A trace ID alone can span many requests.
   A provider ID from a retry identifies that attempt. It does not create
   a second counted call.
3. Apply client annotations only within the producer's authorized scope.
   A shared pool key does not identify the person or process. Keep
   conflicting evidence separate. Require explicit session evidence for
   session-level attribution and a proven call-to-run link for agent
   attribution. Never guess from a timestamp, project, host or model.
4. Construct the tree from client launch and resume records. A child can
   share the parent's session or start a new one. A resumed child may
   have a new parent. Split execution intervals rather than moving old
   calls. Distinguish a fork from a resume. Reject cycles and cross-pool
   links. Missing parent evidence leaves an orphan, never an invented
   main-agent call.
5. Count a call once under the executing run. Compute inclusive totals
   from distinct descendants. Sum roots and unresolved work, never every
   row of a tree. Replaying a client export or receiving a late link
   can improve attribution but cannot increase the router's total.
   Show client-only traffic separately. It may have gone directly to a
   provider.

For a machine-readable fixture, the breakdown should reconcile as follows.

```json
{
  "counted_calls": 72000,
  "named_run": 54000,
  "session_only": 15000,
  "no_session": 3000,
  "aggregate_only": 0,
  "missing_usage": 1200,
  "sessions": [
    {"ref": "ses_example", "named_run": 38000, "session_only": 4000},
    {"ref": "other_sessions", "named_run": 16000, "session_only": 11000}
  ]
}
```

Missing token usage overlaps the attribution categories. The reader must
still count a call when the model never returned token data. In a historical
comparison, show old aggregate-only hours as a separate category.
The existing hourly token report can explain account, model and reported
client shares for retained hours. It cannot reconstruct agents.

## Prove the client links

**Claude Code.** The installed CLI reported 2.1.346. Its
[monitoring reference](https://code.claude.com/docs/en/monitoring-usage)
documents `claude_code.api_request`, `api_error`, `session.id`, `prompt.id`,
`agent_id`, `parent_agent_id`, `request_id` and `client_request_id`.
Test presence on each gateway path. The server-assigned Anthropic
`request-id` may also be the transcript assistant entry's `requestId`.
It differs from `X-Subrouter-Request-ID`. A translated response may expose
neither native identifier. The client-generated ID has backend and retry
exceptions. A custom `ANTHROPIC_BASE_URL` requires explicit
`CLAUDE_CODE_PROPAGATE_TRACEPARENT=1` for trace propagation when tracing
is enabled. Test with and without that setting.

Use sanitized API events for individual calls. A missing agent ID can also
describe a teammate. Mid-turn prompts can share a prompt ID. A prompt join
must not multiply requests. If run boundaries are missing, test the
[SubagentStart and SubagentStop hooks](https://code.claude.com/docs/en/hooks)
as an optional client-side source. Keep raw prompts, API bodies, tool
arguments and file paths out of the export.

**Pi.** The client already sends a session and can read response IDs.
Bind the exact response to its message, run, worker and parent. The latest
reply for a model is ambiguous when two children call it concurrently.
Validate the join against pi's existing child-session bindings. Durable
pi-side records stay in its shared NFS-native SQLite store. The consumer
can read a scoped export without mounting that store in Subrouter.

**Transcripts.** Resolve an optional opaque link under the client's own
permissions. Deduplicate repeated assistant entries for one request and
message. A deleted or inaccessible transcript leaves the accounting intact.
Require a complete server-only report with raw capture disabled, and
separately test optional local navigation with sanitized fixtures.

## Explain a quota drop

A VictoriaMetrics query can locate the interval using Subrouter's
counted-call counter.

```promql
sum by (provider) (rate(subrouter_accounting_counted_calls_total{provider="claude"}[5m]))
```

Use the same time range and scope in the external reader. Compare account
observations within a single reset period. A fall from 52% to 31% remaining
shows 21 percentage points consumed. If a reviewer produced 60% of output
tokens, that alone cannot assign 12.6 points to the reviewer. Show both
facts and identify unmeasured attribution. Split the interval at resets,
grant redemptions, provider corrections and identity changes. Avoid adding
overlapping limits or counting a shared subscription twice.

Rank runs by observed work and by known charges separately. Preserve
provider-billed money, fixed subscription fees, estimated retail value,
credits and quota as separate measures. Claude Code's `cost_usd` is an
estimate. Its input count excludes cache reads and writes. Normalize it
before comparing to Subrouter's inclusive input. A client and router
observing one call still describe one call. Show disagreements and the
source of each value. Never turn missing costs into zero.
