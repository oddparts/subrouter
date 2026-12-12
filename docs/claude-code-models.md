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

CI runs Claude Code 2.1.332 on Linux against Subrouter with disposable client
settings and a local fixture backend. It opens and reopens `/model`, checks the
catalog's context limit, and verifies that Claude Code automatically compacts
and retries a turn with the returned summary after a context-limit error.

The mount returns `X-Subrouter-Claude-Code-Compatibility: 2.1.332`, the version
used to identify the request and picker formats. Claude Code 2.1.332 can take
a snapshot of the picker before discovery ends. Close `/model` and open it
again if the initial picker shows only built-in models.

The [macOS update canary](../tools/claude-code-canary.md) checks cold discovery,
a warm start, and reopening the picker after delayed discovery. It uses a local
catalog and rejects inference. The Go suite tests provider routing, pool
checks, translation, and failure handling against fake upstreams.
