# Providers

Give the harness a pool key and the service endpoint for its protocol.
Subrouter supplies the enrolled provider credential. List models using the
chosen route, or use the [v2 catalog](pi.md) for clients that support it.

| Accounts | Client interface | Enrollment |
| --- | --- | --- |
| Codex OAuth and OpenAI API keys | Responses at `/v1` | `sr codex login` or `sr codex add-key`. See [Codex](codex.md). |
| Claude OAuth, setup tokens, and API keys | Messages at the server root or `/claude-code` | `sr claude login`, `sr claude add <name>` or `sr claude add-key`. See [Claude Code](claude-code-models.md). |
| Qwen.ai subscriptions and Alibaba plans | OpenAI-compatible at `/qwen/v1` | See [Qwen accounts and quota](qwen.md). |
| Kimi OAuth and API keys | Messages at `/kimi/v1/messages` | `sr kimi login <label>` or `sr kimi add-key`. |
| Antigravity Google OAuth | Cloud Code at `/antigravity` | `sr agy add <label> --credential-file <path>`. See [Antigravity](antigravity.md). |
| Grok OAuth and API keys | OpenAI-compatible at `/grok/v1` | `sr grok login` for local subscription enrollment or `sr grok add-key`. |
| OpenRouter, DeepSeek, Together, Fireworks, OpenCode Zen, and Z.AI API keys | OpenAI-compatible at `/<provider>/v1` | `sr <provider> add-key`. Use `opencode-zen` for OpenCode Zen. |

OpenCode can use an OpenAI-compatible provider configuration. For example,
choose `@ai-sdk/openai-compatible`, set its base URL to the desired Subrouter
route, and supply the pool key as its API key. See the
[native client canary](../tools/native-client-canary.md) for tested client paths.

## Choose a credential

Run `sr <provider> help` for supported methods. Add `--server NAME` to
enroll, list or inspect accounts on one server without changing the default.

- `sr codex login` and `sr codex add --oauth` open a browser. Choose
  `--device-auth` instead for a device code.
- `sr claude add work` defaults to `--setup-token`. Use `--token -` to read
  an existing token from stdin. `sr claude login work` and
  `sr claude add work --oauth` use browser OAuth.
- Kimi and local Grok accept `login` or `add --oauth`. Kimi takes a label.
- `sr qwen add work --oauth` and `sr qwen login work --oauth` enroll a
  Qwen.ai subscription. Use `sr qwen subscription list` and
  `sr qwen subscription remove work` to manage it. For Alibaba keys, use
  `sr qwen add-key work --backend token-plan` or `--backend coding-plan`.
  `sr qwen quota login ACCOUNT` and the older `sr qwen login ACCOUNT`
  authorize console quota access for an existing Token Plan account.
- `sr gemini add-key work` prompts for a Gemini Developer API key.
  Antigravity requires a credential file for subscription enrollment.

Use `sr <provider> list` for accounts and `sr <provider> status --json`
for usage. For example, `sr codex status --server work --refresh` requests
fresh usage and shows only Codex. A refresh can collect other providers too.

Use `remove ACCOUNT --api-key` for a local key. `sr claude remove NAME`
still removes a local profile. To delete a server account, specify the
target and account ID, for example `sr claude remove id:XXXXXXXX --server work`.
Only Codex and Claude support this server policy operation. Kimi, Qwen.ai
and Antigravity keep their managed subscription removal commands.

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
