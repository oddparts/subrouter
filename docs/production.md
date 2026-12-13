# Production readiness

Run the released container with persistent state and mounted credentials. See
the [Compose example](../deploy/docker/README.md) for a working deployment on
one host. Configure client access at your HTTPS ingress or on a private
network.

## Client access

- Use a proxy credential for inference.
- Use an admin credential for account management and sensitive status
  endpoints.
- Use a separate account-import credential for enrollment. It authorizes the
  import endpoint and gives no access to inference or admin operations.
- Enroll accounts from the client over the authenticated server interface.

Keep provider credentials and account state on the serving instance. Mount
the same state when replacing a container.

## Codex account host claims

OAuth refresh tokens are single use. If the same account state is copied to a second live server, both hosts redeem the same token and the account is burned with `refresh_token_reused` until someone signs in again.

To guard against that, give each server a stable, unique name in the container environment:

```bash
SUBROUTER_HOST_ID=router-a
```

On startup the server stamps that name onto every Codex OAuth account. From then on, any process whose `SUBROUTER_HOST_ID` differs, or is unset, refuses to refresh those accounts or export them with `sr switch`. The server fails over to other accounts instead of racing the owner.

- Export the same value in shells that run `sr` against this host's account store, or those commands are refused too.
- Keep the name stable. Renaming the host or removing the variable locks every claimed account until the old name is restored or each account is signed in again.
- To move an account, stop serving it on the old host and add it again on the new one with `sr add codex`, `sr server sync --email <email>` or `sr server login`. A fresh login starts a new chain, and the claim moves with it.

Nothing is stamped while `SUBROUTER_HOST_ID` is unset, so hosts that never set it are unaffected.

## Health and upgrades

Use `/_subrouter/health` for liveness and `/_subrouter/ready` for readiness.
The readiness endpoint returns 503 while draining. Both checks work without
an operator credential.

From a client that can reach the service, run:

```sh
subrouter probe --url https://subrouter.example --ready
sr server status <name>
```

Readiness should pass, and status should show the expected account pool after
the server is registered. Stream a request from an ordinary harness to check
the inference path. See [container upgrades](upgrades.md) for replacement and
rollback.

## Reporting

Use account quota status and token usage for routine monitoring. Enable local
transcript capture with `--transcripts DIR` when debugging conversations.
Transcripts contain request and response bodies. Keep the directory and the
dashboard and transcript endpoints behind operator access.
