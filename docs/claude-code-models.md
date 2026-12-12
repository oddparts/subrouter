# Use Subrouter models in Claude Code

Add `/claude-code` to your current `ANTHROPIC_BASE_URL`, set
`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`, and start Claude Code.
Keep your current authentication settings. A path-based tenant URL takes the
form `https://subrouter.example/t/<tenant-key>/claude-code`.

Open `/model` to choose a model available to your pool.

Claude models retain their IDs. Other models use `claude-sr.<route>.<id>` so
Claude Code includes them in the picker. The picker shows one current model per
family. You can still select a hidden variant by its full ID.

| Backend | Route | Upstream protocol |
|---|---|---|
| Claude | `claude` | Messages |
| Codex subscription | `codex` | Responses |
| OpenAI Platform | `openai` | Responses |
| Kimi | `kimi` | Messages |
| Qwen.ai subscription | `qwen-oauth` | Chat Completions |
| Alibaba Model Studio Token Plan | `qwen-token` | Messages |
| Other configured providers | provider name | Protocol from the provider registry |

Discovery uses the caller's account permissions and enabled backend credentials.
Discovery has a two-second catalog
deadline and limits background refresh time. Transient catalog failures can
keep last-good metadata for up to 24 hours. Credential and policy changes
invalidate cached results. Catalog reads skip inference quota collection.

The gateway translates non-Claude requests through the existing account router.
The selected route determines the credential pool. Retries stay in that pool
when providers list the same model ID. Account pins and no-retry restrictions
apply to translated requests. An interrupted stream reports an error before
an incomplete tool call can finish. A model's context window triggers Claude
Code compaction when the prompt reaches the limit.

Auto-mode classifier requests use the Claude model requested by the client.
An operator can set `SUBROUTER_CLAUDE_CODE_CLASSIFY_WITH_SESSION_MODEL=1` on
Subrouter to classify with the session's model. WebSearch uses an eligible
Claude model. Inference usage is recorded against the backend that answers.

## Claude Code updates

Run the integration suite with `make integration-check`. The Go test starts
Subrouter and a fixture backend inside a container with loopback networking.
It selects a model in the real Claude Code picker, checks the catalog's context
limit, and verifies that an overflow triggers compaction and a retry using the
returned summary.

The first run on a container engine builds the pinned Linux amd64 fixture
image. Subsequent runs on that engine reuse it. Set `CONTAINER_ENGINE=podman`
to use Podman or `INTEGRATION_FIXTURE_IMAGE` to use a prebuilt fixture already
in the container store. On ARM machines, the engine needs amd64 emulation.

The mount returns `X-Subrouter-Claude-Code-Compatibility: 2.1.332`, the version
used to identify the request and picker formats. Claude Code 2.1.332 can take
a snapshot of the picker before discovery ends. Close `/model` and open it
again if the initial picker shows only built-in models.

The [macOS update canary](../tools/claude-code-canary.md) checks cold discovery,
a warm start, and reopening the picker after delayed discovery. It uses a local
catalog and rejects inference. The Go suite tests provider routing, pool
checks, translation, and failure handling against fake upstreams.
