# Client correlation evidence

Claude Code 2.1.346 and Pi 1.10.0 ran against a local Subrouter with an
ordinary tenant inference key and synthetic provider accounts. Pi used
pi-harness `fb49e16db232ce136a76db14fa544823701391cb` and Node 24.22.2.
The worktree accounting build had SHA-256
`6d4495279e10cc7d80668b9451e03c02e62f2acfdd2ba111ea3e6d775ece5703`.

The test namespace had only loopback. Each client started with a fresh
home. Subrouter transcript capture was off. The probe read temporary
client session files and OTLP JSON inside the namespace and emitted only
counts, evidence flags and HTTP statuses. The accounts, traffic, and
credentials were synthetic.

## Request and session joins

| Client and ingress | Exact client request join | Session evidence |
| --- | --- | --- |
| Claude Code native Messages | Anthropic `request-id` matched OTLP and the assistant entry. | Native session header and body matched OTLP `session.id`. |
| Claude Code compatibility, Anthropic Messages | Same Anthropic `request-id` join. | Same native session evidence. |
| Claude Code compatibility, translated OpenAI Responses | Ingress trace and parent span matched OTLP. Provider request ID was absent at the client. | Same native session evidence. |
| Pi v2 Anthropic Messages | Saved `responseId` matched the scoped `provider_response_ref` after transformation. | `X-Subrouter-Session` survived reopening the saved session. |

All 18 public request IDs matched the feed. The independent reader
reproduced the provider request reference for all 19 physical attempts.
It also reproduced the provider response reference for the 18 attempts
that emitted a message or response ID. Claude Code's
`X-Claude-Code-Session-Id` and session in `metadata.user_id` both matched
the collector. The feed used the native header.

On this custom base URL, Claude Code emitted neither an ingress
`X-Client-Request-Id` nor OTLP `client_request_id`. `traceparent` appeared
only with `CLAUDE_CODE_PROPAGATE_TRACEPARENT=1`. With propagation enabled,
the trace and parent span matched the feed and an exported OTLP span.
The API log carried the same trace ID with a different span ID. A
collector receiving only logs cannot use that trace ID as an exact
request join.

Claude Code's observed API logs and assistant entries omit
`X-Subrouter-Request-ID`. Pi saves the vendor SSE message ID in
`responseId`. The reader transformed both saved IDs from the resumed
session with the synthetic correlation key and `provider_response`
namespace and matched two distinct attempt records. The join uses the
saved message ID. Child run attribution still needs Pi's run-to-session
evidence.

## Parallel work, retry and cancellation

| Case | Observed |
| --- | --- |
| Claude Code parallel and nested children | Two sibling provider requests overlapped. The nested child's `parent_agent_id` matched the left sibling's agent ID. |
| Claude Code child resume | The advertised `Agent` schema lacked `resume`. A `SendMessage` attempt did not produce a resumed child request. |
| Pi session resume | Two successful real-client calls, two counted calls, and one explicit session across CLI restart. |
| Pi children | Pi registered and activated `subagent` locally. The request sent no matching tool declaration and the fixture produced zero child calls. |
| Subrouter retries a Claude request | One ingress, two attempts with HTTP 500 then 200, and one counted call. Claude Code recorded the final provider ID. |
| Claude Code interrupts after HTTP 200 | The client and provider disconnected. The feed recorded one counted call and a cancelled request. The client collector received zero API events. |

All nine calls in the Claude Code child fixture joined to API logs and
assistant entries by provider ID. Four calls carried a child agent ID.

The retry's HTTP 500 and HTTP 200 responses had distinct provider
request references. The successful attempt carried the provider response
reference. The reader also matched the native session reference.

Provider and operating-system coverage here is limited to the Linux fixture
and the two installed client versions. Production accounts, vendor APIs,
and the independent consumer's deployed collector were outside this run.

## Reproduce on Linux

Build Subrouter with the repository's pinned Go toolchain. Supply that
binary, the native Claude executable, and the pi-harness checkout with its
dependencies installed. The launcher below projects just the required
programs and fixture files into the private namespace. Use a dedicated
directory under the worktree for disposable output.

```sh
subrouter_binary=/absolute/path/to/subrouter
claude_binary=/absolute/path/to/native/claude
pi_checkout=/absolute/path/to/pi-harness
mkdir -p .cache/telemetry

bwrap --unshare-all --die-with-parent --clearenv \
  --setenv PATH /usr/bin:/bin \
  --ro-bind /usr /usr --symlink usr/bin /bin \
  --symlink usr/lib /lib --symlink usr/lib64 /lib64 \
  --proc /proc --dev /dev \
  --ro-bind "$subrouter_binary" /fixture/subrouter \
  --ro-bind "$claude_binary" /fixture/claude \
  --ro-bind "$PWD/tools/telemetry-client-probe.py" /fixture/probe.py \
  --ro-bind "$pi_checkout/package.json" /pi/package.json \
  --ro-bind "$pi_checkout/src" /pi/src \
  --ro-bind "$pi_checkout/vendor" /pi/vendor \
  --ro-bind "$pi_checkout/node_modules" /pi/node_modules \
  --bind "$PWD/.cache/telemetry" /scratch --chdir /fixture \
  /usr/bin/python3 -B /fixture/probe.py --accounting \
  --subrouter /fixture/subrouter --claude /fixture/claude \
  --pi-checkout /pi --scratch /scratch

python3 -B tools/telemetry-client-probe.test.py
```

Use `--case` to select one or more scenarios. Omit `--accounting` to compare
client and wire behavior against a router build without the accounting feed.
