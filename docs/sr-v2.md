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

Ordinary pool views use API v2 account IDs in quota snapshots and exact
session lookups when advertised. An opaque ID identifies a session's
last observed account. Legacy Claude launch preferences require the
server's internal account selector.

Operator status reads its detailed account view for profile names,
grants and serving holds. `sr status --refresh` requests quota
collection through the established usage endpoint. `sr spend` and the
status spend sections use the legacy summary for all-time totals. The
v2 cost report covers time ranges up to 30 days.

The CLI checks legacy health for API v2 support and reads capabilities
under the current credentials. For commands that have both versions, an
unadvertised operation selects the legacy endpoint before sending.
An error from an advertised request ends that operation.
