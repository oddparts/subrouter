# Build, install, and release

Install the client with Go:

```sh
go install oddparts.dev/subrouter/cmd/subrouter@latest
subrouter version
```

Use a version tag in place of `latest` to install a particular release. Go
writes the executable to `GOBIN` or, by default, `$(go env GOPATH)/bin`.
Commands such as `subrouter status` and `subrouter server` work directly.

Without Go, download the matching macOS or Linux binary and `SHA256SUMS` from
the [release page](https://github.com/oddparts/subrouter/releases). Verify the
file against its entry before installing it. For example, on an Apple Silicon
Mac, from the download directory:

```sh
shasum -a 256 subrouter_2026.11.28_darwin_arm64
mkdir -p ~/.local/bin
install -m 0755 subrouter_2026.11.28_darwin_arm64 ~/.local/bin/subrouter
```

Reinstall with the same Go command to update a Go-managed install. Release
binaries can use `subrouter update --check`, `subrouter update` and
`subrouter rollback`. Forgejo release binaries use their private repository.
For authenticated updates, use a repository read credential in
`~/.config/subrouter/release-token` with mode `0600`. To select a different
repository, set `SUBROUTER_RELEASE_SOURCE` and, if needed, set
`SUBROUTER_RELEASE_TOKEN_FILE` to its read credential path. Existing users with
the old per-user macOS updater can unload
`ai.manaflow.subrouter-cli-autoupdate` and switch to the Go updater.

Configure the client with `subrouter server add <name> --url <server-url>`.
Run this on the client machine. Install or update the shared server through its
Ansible role.

## Build from a checkout

Install Go and Make. Go selects the preferred compiler from `go.mod`. Install
GoReleaser v2.17.0 for the build, snapshot, and release targets.

| Command | Result |
| --- | --- |
| `make build` | Local binary in `bin/subrouter` |
| `make install` | Install the current checkout with Go |
| `make test` | Go test suite |
| `make check` | Formatting, vet, and tests |
| `make snapshot` | Four test binaries, checksums, and a smoke-tested image |
| `make release` | Publish the tag using the selected forge's job credentials |

The image targets build the existing `Dockerfile`. The snapshot also requires
`jq`.

## Release from a tag

Push a version tag from the maintained `oddparts-fork` branch to Forgejo. The shared
tag workflow publishes the internal release, and the mirrored tag runs the
same workflow on GitHub for the public release. The version is the Git tag.
On either forge, CI builds the client binaries, verifies their checksums, and
smoke-tests the server image. CI uploads the client binaries and checksums.

The Forgejo job builds and tests the server image from the tagged checkout.
It publishes the release with the immutable
image digest in its notes. The GitHub job publishes client binaries and
checksums. Ansible uses the digest from the internal release for a rollout.
