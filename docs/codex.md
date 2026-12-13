# Configure Codex

Add a custom Responses provider to Codex's own `config.toml`. Use the
Subrouter service URL and a pool key supplied in the client environment.

```toml
model_provider = "subrouter"

[model_providers.subrouter]
name = "Subrouter"
base_url = "https://subrouter.example/v1"
env_key = "SUBROUTER_POOL_KEY"
wire_api = "responses"
supports_websockets = false
http_headers = { "X-Subrouter-Agent" = "codex" }
```

Select a model available in the pool and run `codex` normally. The provider
configuration also applies when Codex resumes a session. The server accepts
Responses over HTTP and WebSocket. The
[native client canary](../tools/native-client-canary.md) checks HTTP streaming,
tool calls, and session resume.

Use `sr server add` and `sr server use` to select the server for Subrouter
administration. Apply Codex connection changes in Codex's settings.

## Routing controls

Subrouter normally selects an eligible Codex subscription or OpenAI API-key
account for the requested model. To use OpenAI Platform API keys for HTTP
Responses, add `X-Subrouter-OpenAI = "force"` to the provider's
`http_headers`. An `X-Subrouter-Account-ID` header pins a specific account
and takes a separate configuration.

Subrouter can retry a request before output reaches Codex. When the pool is
exhausted, it reports the next known quota reset so Codex can decide when
to retry.

## Codex Desktop

To send Desktop's app-server traffic to a local Subrouter, configure
`openai_base_url = "http://127.0.0.1:31415/v1"` in Desktop's Codex home.
Desktop's ChatGPT account paths can use
`chatgpt_base_url = "http://127.0.0.1:31415/backend-api"`.
The Electron shell reads `CODEX_API_BASE_URL` at startup. Configure it
with the same backend origin when using Desktop against Codex OAuth
accounts.
