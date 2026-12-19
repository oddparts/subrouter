# Subrouter upgrades

Use the released container image pinned by digest and keep the previous digest
available for rollback. Preserve the account, session, and admission state
when replacing a worker.

Start the candidate with the same persistent state. Verify readiness and build
identity from a client before sending traffic. Use the process manager and
ingress to direct new requests to the candidate. Verify the serving build
through the client endpoint, then drain the previous worker. The
[container rollout example](../deploy/containers/README.md) shows a two-slot
deployment, failed promotion recovery, and how to finish draining.

Keep rollback compatible with the stored credential schema. In particular, a
binary that predates Codex OAuth isolation can discard the credential origin
when it refreshes an account. Choose a rollback image that preserves the
origin. If an older image has already rewritten those accounts, stop it and
re-enroll the affected accounts before returning to an isolation-enforcing
build.

For client binaries, see [build, install, and release](releases.md).

Client installs that used `cx` should use `sr` or `subrouter` for the same
operator commands. Replace `--cx-switch-interval` with `--sr-switch-interval`
in any existing server command. If `cloud.json` is the only routing config,
run `sr server use <name>` or `sr server use local` to create current settings.
Selecting local creates a new proxy key. Update any client that used the
old local key when switching the server to the new settings.

## Server and account commands

`sr server` and `sr remote` share commands. Both lists now include the
built-in local server. `sr server current` shows environment overrides.
`sr server add NAME URL` also accepts `NAME --url URL`. Changing the URL
of a saved connection requires replacement credentials or explicit
`--reuse-credentials`. Use that flag only if the new endpoint is trusted
with every saved credential.

`sr server login NAME` and `sr server sync NAME` still work as
`sr codex login --server NAME` and `sr codex sync --server NAME`.
Use `sr server health` for reachability and `sr status --server NAME`
for usage. The flag takes precedence over the environment and saved server.

Scripts using bare `sr add` must name a provider, even on a selected server.
The existing `sr add PROVIDER` and `sr add-key --provider PROVIDER` forms
still work. See [provider commands](provider-adapters.md#choose-a-credential).

Use `sr server health` in place of `sr daemon status`. The CLI no longer
creates or removes local state bindings. Existing bindings still select
their saved state directory.
