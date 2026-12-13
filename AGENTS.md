# Subrouter

Read [product design](docs/product-design.md) before changing client
compatibility, account routing, or deployment behavior.

## Development

- Use the Go toolchain pinned in `go.mod` and run `go test ./...` before handoff.
  Preserve the test command's exit status and report the checks you observed.
- For client-facing changes, exercise a supported native client with a scoped
  inference key through the authenticated server interface. Use the
  [native client canaries](tools/native-client-canary.md) for controlled checks.
  Report live provider and platform coverage separately.
- Keep tenant isolation and credential ownership intact. Update credentials
  only during explicit enrollment or server-owned refresh. Keep tokens,
  browser cookies, authorization headers, and request bodies out of logs.
- Keep each change focused and read the full diff before opening a PR.

## Integration

Verify the exact PR head with the repository's required CI checks. Land
changes through the fork's fast-forward workflow after those checks pass.
Resolve a failing base check before landing dependent changes.
