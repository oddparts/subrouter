# Migrate clients to Subrouter v2

Use the v2 base for new integrations that can discover models, formats and
usage. The [Pi guide](pi.md) shows how to configure a harness against the v2
catalog. For vendor clients, use the base shown in the
[provider guide](provider-adapters.md).

The `sr` client checks capabilities and selects the available API before each
operation. Read [how sr chooses an API](sr-v2.md) before updating automation.
Compare status data for the same account and quota window on both APIs. If a
write returned an uncertain result, check its state before sending it again.

`/_subrouter/health`, `/_subrouter/ready` and the drain operations remain
available for deployments. The [production guide](production.md) describes
those controls and the permissions they require.

When migrating a client, run it with its ordinary pool key and exercise model
discovery, streaming, tool calls and session resume. Verify account management
with the appropriate operator credential. The
[API reference](api-v2.md) lists supported paths and their access requirements.
