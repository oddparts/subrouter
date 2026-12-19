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

## Operate a pool

Register a server and select it for operator commands:

```sh
sr server add work https://subrouter.example
sr server use work
sr status --server work
```

Configure the named server with the appropriate enrollment or admin
credential for changes. See [providers](provider-adapters.md) for enrollment
commands. Use `sr tenant create` and `sr tenant key` to manage pool keys.

`sr account list` shows account IDs and policy. Enable or disable accounts,
set priority, and record subscription end and renewal dates with
`sr account`. Routing selects the highest eligible priority tier before
balancing quota. A recorded renewal date is informational.

## Codex account host claims

OAuth refresh tokens are single use. If the same account state is copied to a second live server, both hosts redeem the same token and the account is burned with `refresh_token_reused` until someone signs in again.

To guard against that, give each server a stable, unique name in the container environment:

```bash
SUBROUTER_HOST_ID=router-a
```

On startup the server stamps that name onto every Codex OAuth account. From then on, any process whose `SUBROUTER_HOST_ID` differs, or is unset, refuses to refresh those accounts. The server fails over to other accounts instead of racing the owner.

- Export the same value in shells that run `sr` against this host's account store, or those commands are refused too.
- Keep the name stable. Renaming the host or removing the variable locks every claimed account until the old name is restored or each account is signed in again.
- To move an account, stop serving it on the old host and add it again on the new one with `sr codex login --server <name>` or `sr codex sync --server <name> --email <email>`. A fresh login starts a new chain, and the claim moves with it.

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

Use `sr status` for saved quota windows and reset times, and `sr sessions`
and `sr errors` to inspect assignments and failures. Add `--refresh` to
status for a live quota check.

| Endpoint | What it reports |
| --- | --- |
| `/_subrouter/usage-status?snapshot=1` | Saved account health, limits, and observations |
| `/_subrouter/token-usage` | Hourly request and token counters |
| `/_subrouter/device-usage` | Usage grouped by serving account, model, and client label |

Keep detailed account and client reports under operator access. Monitoring
works with transcript capture off. Enable `--transcripts DIR` for local
conversation capture and protect the resulting files as request and response
data.
