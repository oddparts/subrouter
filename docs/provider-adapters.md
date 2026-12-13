# Providers

Give the harness a pool key and the service endpoint for its protocol.
Subrouter supplies the enrolled provider credential. List models using the
chosen route, or use the [v2 catalog](pi.md) for clients that support it.

| Accounts | Client interface | Enrollment |
| --- | --- | --- |
| Codex OAuth and OpenAI API keys | Responses at `/v1` | `sr add codex` or `sr add-key`. See [Codex](codex.md). |
| Claude OAuth, setup tokens, and API keys | Messages at the server root or `/claude-code` | `sr add claude` or `sr add-key --provider claude`. See [Claude Code](claude-code-models.md). |
| Qwen.ai subscriptions and Alibaba plans | OpenAI-compatible at `/qwen/v1` | See [Qwen accounts and quota](qwen.md). |
| Kimi OAuth and API keys | Messages at `/kimi/v1/messages` | `sr kimi login <label>` or `sr add-key --provider kimi`. |
| Antigravity Google OAuth | Cloud Code at `/antigravity` | `sr agy add <label> --credential-file <path>`. See [Antigravity](antigravity.md). |
| Grok OAuth and API keys | OpenAI-compatible at `/grok/v1` | `sr add grok` for local subscription enrollment or `sr add-key --provider grok`. |
| OpenRouter, DeepSeek, Together, Fireworks, OpenCode Zen, and Z.AI API keys | OpenAI-compatible at `/<provider>/v1` | `sr add-key --provider <name>`. Use `opencode-zen` for OpenCode Zen. |

OpenCode can use an OpenAI-compatible provider configuration. For example,
choose `@ai-sdk/openai-compatible`, set its base URL to the desired Subrouter
route, and supply the pool key as its API key. See the
[native client canary](../tools/native-client-canary.md) for tested client paths.

## Account ownership and quota

Enroll OAuth accounts on the server that will refresh them. Kimi membership
can share quota across devices and API keys, so several keys may draw from
the same upstream allowance. Subrouter reports the quota windows, reset
times, and billing fields it can read for each credential.

## Add an OpenAI-compatible endpoint

Declare an endpoint when starting the server, then enroll an account for it:

```sh
subrouter serve --openai-compatible acme=https://gateway.example/v1
subrouter add-key --provider acme
```

Clients use `/acme/v1`. The server fixes its provider declarations at startup.
