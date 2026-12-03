# Shared admission layout

`SUBROUTER_ADMISSION_DIR` shares physical request slots across worker
processes. The default layout is unchanged for rolling compatibility with
existing installations.

`SUBROUTER_ADMISSION_LAYOUT=tenant-v2` opts into separate queues and caps for
tenants whose account labels happen to match. A tenant's immutable ID selects
its directory. Generations of that same tenant still share one cap. Default
pool slots retain their existing directory.

The layout is a state-schema migration. The first v2 process must obtain the
existing policy lifetime lock exclusively before changing its version. It
refuses startup readiness while any legacy generation still holds that lock.
A legacy process likewise cannot rejoin while a v2 generation is active.
There is no interval in which independent old and new caps are accepted.

Enable the setting only at an explicitly planned boundary after all legacy
workers have finished and exited. Do not enable it during an ordinary rolling
release with retained streams. Refusal is intentional: keep serving on the
existing layout until the boundary is safe. Reverting the setting also
requires all workers using the current layout to exit first.
