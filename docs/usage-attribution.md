# Subrouter accounting and telemetry

Use the Prometheus endpoint to find a spike. Read the accounting feed to
explain which calls contributed. Client software can match the opaque
references against its own events and authorized transcripts. Subrouter
never needs to read a client transcript. See the
[worked investigation](usage-investigation.md) and
[client correlation results](telemetry-client-evidence.md).

## Enable collection

Set `SUBROUTER_ACCOUNTING=1` on the serving process. Keep the directory
containing the session store on persistent storage. The server creates
an `accounting` directory there. It also keeps the existing hourly token
ledger, including an isolated file in each tenant's state directory.
Operators can keep using `sr server status`. The journal starts with
new traffic. Old hourly buckets cannot identify individual sessions.

Use independent, randomly generated credentials. Mount them read-only
and supply their paths through these environment variables.

| Variable | Authority |
| --- | --- |
| `SUBROUTER_METRICS_TOKEN_FILE` | Scrape only `GET /api/v2/diagnostics/metrics`. This view excludes the existing per-account placement series. |
| `SUBROUTER_EXPORT_TOKEN_FILE` | Read only `GET /api/v2/usage/events` for the configured pool. |
| `SUBROUTER_EXPORT_POOL` | A pool identifier, `default` or `tenant/<tenant-id>`. Defaults to `default`. |
| `SUBROUTER_CORRELATION_KEY_FILE` | Independent key material for deriving opaque references. This grants no API access. |

The server also supports the corresponding direct environment values
without the `_FILE` suffix. Use one form per secret. Existing operators
can read a selected active pool. Account managers and inference callers
receive no additional reporting access. A static proxy bearer identifies
a shared caller. Tenant calls carry the public key reference from
authentication. Never interpret an IP address or a client label as an
authenticated identity.

## What the number means

On 14 December 2026 UTC, `sr server status loreland` showed **74,706 Claude
turns** over 24h on `10f0bb54`. That is a different snapshot from the
reported 72k. `cmd/subrouter/token_usage_status.go` sums `Requests` and
prints “turns”. For HTTP, `internal/proxy/token_usage.go` counts the final
2xx response on selected model POSTs when the body finishes or closes.
It counts missing usage and can count a stream interrupted after headers.
Final HTTP errors have a separate counter. The WebSocket recorder counts
terminal model events.

Preserve that exact counting rule under a versioned name. Keep four
quantities distinct. A user turn can generate multiple client requests.
One client request can cause multiple counted calls through an adapter.
A call can require several upstream attempts. A charge may occur on a
failed attempt. The provider's change in quota is another measurement.

## Read the feed

The [OpenAPI contract](../internal/proxy/v2.openapi.json) describes
`GET /api/v2/usage/events`. Send a bearer credential over HTTPS. Select a
single pool with `pool_id`. An operator defaults to the default pool.
A scoped exporter defaults to its grant and cannot select another pool.

1. For a bounded export, set RFC 3339 `from` inclusive and `to` exclusive
   on **commit time**. The first page freezes the upper position. Omit
   `to` to follow live commits. Set `limit` between 1 and 500, default 100.
2. Process `data` in order. Commit the page to the destination before
   saving `next_cursor`. Deduplicate by `(source_id, pool_id, event_id)`.
   The cursor includes the original filters and survives a restart.
3. Resume with `cursor`. The server caps pages at 1 MiB and limits the
   scanned window, so a page may be empty even before the end. A null
   cursor ends a bounded read. A tail always has a cursor. Back off on
   empty tail pages and honor `Retry-After` on 503.
4. Check `complete` and `gaps` on each page. A 410 indicates expired
   history or a replaced epoch. Record the gap before starting a new
   export. A malformed cursor returns 400 and a scope mismatch returns
   403. Access is checked on every page. Only operators see installation
   positions and earliest retained commit time.

Use `observed_at` for activity time and `bucket_start` for counted-call
comparison. `GET /api/v2/events` remains a separate notification stream.
Reading the accounting feed needs no active subscriber or notification.

## Records

Every record has `schema_version`, `event_id`, `type`, `source_id`,
`pool_id`, `observed_at` and `committed_at`. Treat absent identifiers as
unknown. Preserve unknown fields when replicating events.

| Type | Evidence |
| --- | --- |
| `request.started` | One request ID, protocol, authenticated key when known, requested model and correlation references. A socket has a connection ID and separate request IDs per turn. |
| `attempt.started` | Dispatch after admission, ordinal, attempt ID, selected provider and account, wire model when known, and retry or failover classification. |
| `attempt.finished` | Attempt outcome, HTTP status when applicable, timing, model, provider references, token evidence, cost and completeness. |
| `call.counted` | One contribution to `token_usage.requests.v1`, including bucket, account, model and whether usage was missing. Never add the request summary count to these contributions. |
| `request.finished` | Client-facing outcome, final attempt when known, elapsed and first-byte times, and contribution count. |
| `quota.observed` | Account and window evidence with separate attempt and measurement clocks, reset, units and freshness. Collapse repeated readings across generations by pool, account, window and observation clock. |

Example record from a request whose final stream failed after HTTP 200.
The request and attempt events carry the outcome and token evidence.

```json
{
  "schema_version": 1,
  "type": "call.counted",
  "source_id": "src_example",
  "pool_id": "default",
  "event_id": "evt_034",
  "observed_at": "2026-12-13T12:05:09Z",
  "committed_at": "2026-12-13T12:05:10Z",
  "request_id": "req_example",
  "attempt_id": "att_02",
  "provider": "claude",
  "account_id": "k7m4xp2n",
  "model": "claude-sonnet-4-6",
  "bucket_start": "2026-12-13T12:00:00Z",
  "count_rule": "token_usage.requests.v1",
  "missing_usage": true
}
```

HTTP messages, chat, responses, Gemini generation and Codex and Google
Responses socket turns have accounting hooks. Realtime voice sockets
are outside this coverage. Ambiguous pipelined socket replays produce a
gap. An interrupted stream can contribute a counted call with partial
usage. Unread error bodies can leave attempt usage unknown. A request
rejected before dispatch has no upstream attempt. Treat unfinished
attempts as uncertain.

Token components are nullable. Cache reads and writes are subsets of
input. Reasoning is a subset of output. Sum debits from distinct attempts
once, including failed attempts with observed evidence. Never add a
client receipt or client telemetry to that same spend.

Claude API list-price estimates account for known five-minute and
one-hour cache writes. Incomplete evidence can give a lower bound.
Subscription calibration requires explicit enrollment and validated
observations. Official OpenRouter usage costs are provider credits. Keep
credits, quota percentages and currency separate. Missing costs are
unknown. The exporter does not change credit metering, infer invoices,
allocate account-wide adjustments to sessions or charge the client.

## Match client data

V2 and native HTTP replies carry `X-Subrouter-Request-ID` for instrumented
requests. The same request ID travels through internal calls. Socket
upgrades can expose `X-Subrouter-Connection-ID`. A connection groups many
turns. For native sockets the individual turn ID remains in the feed.

Use the strongest unique evidence within an authorized pool. Prefer the
server request ID, then an exact provider or client reference, or an
observed W3C trace and parent span pair. Trace ID alone cannot distinguish
siblings. The session reference preserves an explicit original ID before
routing normalization. Generated routing fallbacks, idempotency keys and
nested tool fields provide no session evidence. Use the client hierarchy
for parentage. Keep unmatched and conflicting links visible.

A trusted adapter can reproduce the references using HMAC-SHA256.
Let `pool` be the exact exported pool ID, and let `K` be the configured
correlation key bytes after trimming surrounding whitespace. With no
configured key the server derives references privately using its durable
journal key. Never distribute the journal key.

```text
pool_key = HMAC(K, UTF8("subrouter/correlation/v1/" + pool))
field(x) = uint32_big_endian(len(UTF8(x))) || UTF8(x)
reference = "v1_" || base64url_unpadded(
    HMAC(pool_key, field(pool) || field(namespace) || field(value)))
```

Use the namespaces `session`, `client_request`, `provider_request` and
`provider_response` respectively for session IDs, client request IDs,
upstream HTTP request IDs and native message or response IDs. Give an
adapter only its derived pool key. Keep keys private and maintain the
correlation key through worker replacement. Changing it changes references.
Do not send raw client data back to Subrouter.

## Verify counts independently

From a checkout with Go, run the repeatable reconciliation fixture.

```sh
go test ./cmd/subrouter-accounting-check -run '^TestReconcileExact72KFixture$' -count=1
```

For authorized local exports, run the independent reader with a bounded
feed and the operator's token report for matching closed UTC hours.

```sh
go run ./cmd/subrouter-accounting-check -events events.ndjson -ledger tokens.ndjson
```

Save each response page on one line in page order. Retain coverage and
cursor fields. Allow for late commits around the selected boundaries.
The checker also accepts individual events for analysis. Only a complete
bounded export and comparable token report can support a parity check.
The optional link input is synthetic fixture data. A production client
join belongs in an independent consumer.

## Monitor the exporter

Scrape every 15 seconds. The active process follows new committed
journal records, including streams finishing on a draining process.
Counters start at process startup and can reset during replacement.
Scrape results are operational estimates of rates. Use the feed for
individual charges and reconciliation.

```promql
sum by (provider) (rate(subrouter_accounting_counted_calls_total[5m]))
sum by (provider, basis, currency) (increase(subrouter_accounting_spend_total[1h]))
increase(subrouter_accounting_dropped_total[5m])
```

Check `up{job="subrouter"}`, replay errors, queue depth and the metrics
position. Series use bounded dimensions. The quota ratio is the minimum
known fresh headroom by provider and window class. A missing or expired
reading means unknown. The collector has no per-session, project or
transcript labels. The benchmark in `internal/accounting/metrics_test.go`
produced 33 series for one million distinct sessions with fixed dimensions.

## Storage and recovery

The journal has a shared 4 GiB budget and rotates segments at 16 MiB
or one day. It retires whole segments by size or after their last record
ages past 30 days. Heavy traffic can shorten every pool's history.
Each writer queues at most 2,048 records, with a maximum of 512 from
one pool. Normal batches flush every 50 ms or at 128 records. An event
can be lost before commit. Inspect gap metadata after any interruption.
A failed journal open leaves inference available and the feed unavailable.
Retired pools lose read access. Existing records age out with shared
segments. There is no immediate per-pool physical erasure.

A local XFS benchmark measured 3,389 bytes per synthetic call including
indexes. At 72,000 calls per day that gives about 17.6 days before other
traffic. The mixed reader and writer benchmark measured a maximum read
lock hold of 3.71 ms in 15 iterations. Repeat on the target filesystem
before using these numbers for capacity planning.

After restoring a divergent backup, stop all writers and run
`subrouter accounting-restore /absolute/path/to/accounting` before
starting the service. This rotates the epoch and invalidates old cursors.
Preserve the installation identity and protect the state directory.
Disabling collection does not erase prior files. A subsequent restart
cannot reconstruct missing events from hourly counts.
