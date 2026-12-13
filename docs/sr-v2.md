# Using API v2 with sr

On a selected Subrouter server, run `sr list --opaque-ids` to see each
account's eight-character ID, pool, plan when known, and state. An older
server reports that it lacks API v2 account inventory.

For an account you manage, use the ID with the `id:` prefix.

```sh
sr account priority codex id:k7m4xp2n 10
sr reset id:k7m4xp2n --dry-run
sr key-credit show id:k7m4xp2n
```

Use a Codex account ID for the first two examples and a Claude API-key
account ID for the grant lookup. The first command sets routing priority.
The second shows which limits qualify for a reset. The third shows the
account's remaining credit and expiration. Each command requires the
corresponding permission on the selected server.

Pool status uses API v2 account IDs when available. Use `sr sessions`
to read assignments from the selected server.

Operator status shows profile names, grants and serving holds.
`sr status --refresh` requests fresh provider quota and can update the
prepaid Claude balance from a local Claude website session. The client
sends only the balance to the server.

The CLI checks legacy health for API v2 support and reads capabilities
under the current credentials. For commands that have both versions, an
unadvertised operation selects the legacy endpoint before sending.
An error from an advertised request ends that operation.
