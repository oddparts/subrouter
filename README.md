# Subrouter

Subrouter is a self-hosted model router for coding harnesses. Use subscription
accounts and API keys across clients. Subrouter balances quota across eligible
accounts, keeps the model the client requested, and isolates workloads in
separate pools.

## Run a server

Start the [Compose example](deploy/docker/README.md) from a checkout:

```sh
./deploy/docker/init-secrets.sh
./deploy/docker/compose.sh local up --build -d
```

This starts a server on `http://127.0.0.1:31415` with persistent state and
file-backed access credentials. For shared deployments, use the release
container and see [server operation](docs/production.md).

To run the binary directly, use `subrouter serve --addr 127.0.0.1:31415`.
Get the binary from [releases](https://github.com/oddparts/subrouter/releases)
or see [build and install instructions](docs/releases.md).

## Connect a client

Configure the harness with the server URL and a pool key, then start the
harness as usual.

- [Claude Code](docs/claude-code-models.md) for Messages and model discovery
- [Codex](docs/codex.md) for Responses
- [Pi](docs/pi.md) for model discovery, inference, and usage
- [Provider routes](docs/provider-adapters.md) for OpenCode and other clients

## Operate pools

Use `sr` for server selection, account enrollment, key management, and status.
The `subrouter` binary accepts the same commands. Enroll provider logins
explicitly into the pool that should use them. Give harnesses inference keys
and keep enrollment and administration credentials scoped separately.

Use `sr status`, `sr sessions`, and `sr errors` to inspect quota,
assignments, and failures. See [server operation](docs/production.md) for the
available controls and reporting endpoints.

## Contribute

Read the [product design](docs/product-design.md) before changing supported
client or deployment workflows. Run `go test ./...` and use the
[native client canaries](tools/native-client-canary.md) for client-facing
routing changes.

Subrouter is available under the [MIT license](LICENSE).
