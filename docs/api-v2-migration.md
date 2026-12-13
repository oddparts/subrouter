# Retiring legacy Subrouter routes

V2 adds a client contract. This release removes no endpoints. Check which
clients still use a route before withdrawing it. Some paths support deployment
and private services independently of the public API version.

## What can be separated today

`Server.Handler` in `internal/proxy/proxy.go` registers four groups.

| Entry point | Purpose | Retirement boundary |
| --- | --- | --- |
| `registerV2` | The versioned API under `/api/v2` | Can run on its own mux. Keep its authentication and per-operation permissions. |
| `registerLegacyAPI` | Older account, session, quota and reporting URLs | Retire one operation at a time after its callers migrate. Keep the `/_subrouter/` 404 handler so a missing control URL cannot reach an upstream. |
| `registerOperations` | Health, readiness, drain, private handshake, local reload, dashboard, transcript access and service leases | Keep until each operational consumer has a replacement. |
| Bedrock and the provider catch-all | Vendor CLI bases, explicit provider URLs, Claude Code compatibility and native traffic | Keep existing client configurations working. A vendor's `/v1` can remain valid after the old management API is gone. |

`MultiTenant.Handler` and `tenantScopedHandler` in `multitenant.go` also
intercept tenant, Stack, upload, migration and broker requests. Removing a
single-tenant registration alone will leave some tenant paths active. Check
both bearer and path-based tenant forms, with authorized and restricted keys.

Run the isolated registration test with Go 1.26.11.

```sh
go test ./internal/proxy -run '^TestV2WorksWithoutLegacyPublicRoutes$' -count=1
```

The test mounts only v2, verifies old URLs return 404 and exercises discovery,
usage, accounts and automatic and scoped Kimi chat against a controlled
upstream. It does not prove that every launcher, dashboard or external
consumer has moved.

## What still shares code

Account mutations and reports use the store, policy, scheduler and accounting
functions directly. Keep revision checks inside the same locks as the
mutation. Never expose a raw legacy account response as a v2 response.

The method and path table in `v2_router.go` drives Go's HTTP mux,
permission checks, capability discovery and protocol selection. Tenant
management runs on the registry mux before tenant lookup. The worker mux
serves requests within one account pool. Both reserve the registered
operations for their intended callers.

Native model discovery and inference pass the selected transport provider
to `serveProvider`. The legacy entry point resolves the provider from the
client path and agent. Both use `dispatchProvider` for account selection,
lease checks, retries and accounting. Keep those checks in one place.

The shared transports still use provider paths to construct upstream URLs.
Claude Code and Antigravity adapt their paths before entering the existing
client handler. Bedrock checks its gateway credential separately. Keep
these adapters when retiring the public aliases. Session leases also
validate the allowed provider operation against its transport path.

## Migration order

1. **Measure actual use.** Count external requests by method, registered
   route template, status and client version at ingress. Exclude internal
   dispatch. Never record raw URLs, tenant keys, account names, session IDs
   or bodies. Inventory infrequent automation and recovery commands directly.
   An empty recent traffic sample alone cannot clear a route for removal.
2. **Move pi.** Use the [pi guide](pi.md). Replace the legacy usage snapshot
   and per-provider probing with the v2 catalog and usage view. Confirm a
   normal startup and reload use only the new client calls. The optional
   canary registers separate providers and leaves the installed harness alone.
3. **Move sr reads.** See [sr migration](sr-v2.md). The client still checks
   `/_subrouter/health` first because an old server can forward unknown paths.
   Retain that probe until supported servers all reserve the v2 prefix.
   Preserve privileged status, explicit quota refresh, legacy account picks,
   private selectors, and all-time spend until their data has an equivalent.
   Compare complete results on the same snapshot, including missing data.
4. **Move writers.** Verify import, credit, account policy, reset and tenant
   commands against controlled accounts. Replace label-based browser renewal
   and balance uploads only when the client can prove which account it owns.
   Check partial failures, idempotency and revision conflicts. Choose the API
   before sending. Never retry an uncertain write on the other interface.
5. **Move operators and launchers.** Switch monitoring and dashboards with
   their own credentials. Update provider base URLs only after testing each
   SDK's appended suffix, including WebSockets and CLI-only operations.
   Keep private leases, cookie handling, service management and rollout probes
   outside the ordinary pool API. Loreland's switch helper still calls
   `/_subrouter/health`, `/_subrouter/ready` and `/_subrouter/drain-status`.
6. **Retire by route.** For each candidate, identify its last supported
   client, update the matching CLI fallback and deployment configuration,
   and verify usage over a representative cycle. Exercise the retired route
   in a staging mux. Require a local 404 or 410 with zero upstream sends.
   Retain a rollback build and its state format. Remove only the unused
   registrations, tests specific to the discontinued wire form and code
   with no other callers.
