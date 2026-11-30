# Build, install, and release

Install the client with Go:

```sh
go install oddparts.dev/subrouter/cmd/subrouter@v0.2.0-oddparts.1
subrouter version
```

Replace the example tag with the release you want. Go treats tags with an
`-oddparts.N` suffix as prereleases and can skip them when resolving `@latest`.
Go writes the executable to `GOBIN` or, by default, `$(go env GOPATH)/bin`.
Commands such as `subrouter status` and `subrouter server` work directly.

Without Go, download the matching macOS or Linux binary and `SHA256SUMS` from
the [release page](https://github.com/oddparts/subrouter/releases). Verify the
file against its entry before installing it. For example, on an Apple Silicon
Mac, from the download directory:

```sh
shasum -a 256 subrouter_0.2.0-oddparts.1_darwin_arm64
mkdir -p ~/.local/bin
install -m 0755 subrouter_0.2.0-oddparts.1_darwin_arm64 ~/.local/bin/subrouter
```

Reinstall with the same Go command to update a Go-managed install. Release
binaries can use `subrouter update --check`, `subrouter update` and
`subrouter rollback`. For an Odd Parts prerelease, select the tag explicitly:
`subrouter update --version v0.2.0-oddparts.1`. Forgejo release binaries use
their private repository.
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

Tag a reviewed commit on `oddparts-fork` after CI passes. Odd Parts uses
SemVer tags such as `v0.2.0-oddparts.1` on its own release line.

With `forgejo` pointing to the source repository and `github` pointing to
the public fork, push the same tag to both. Audit the commits before
publishing them to GitHub.

```sh
git tag -a v0.2.0-oddparts.1 -m 'Subrouter v0.2.0-oddparts.1' oddparts-fork
git push forgejo refs/tags/v0.2.0-oddparts.1
git push --atomic github refs/heads/oddparts-fork refs/tags/v0.2.0-oddparts.1
```

The shared workflow triggers on the tag at each forge.

The Forgejo job builds and tests the server image from the tagged checkout.
It publishes the release with the immutable
image digest in its notes. The GitHub job publishes client binaries and
checksums. Ansible uses the digest from the internal release for a rollout.
