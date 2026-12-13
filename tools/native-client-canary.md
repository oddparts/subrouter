# Check native clients through Subrouter

On Linux, use Python 3, Podman, and the actual Claude Code, Codex, and
OpenCode binaries. Build Subrouter from the checkout you want to check.

```sh
mkdir -p bin
go build -o bin/subrouter ./cmd/subrouter
podman pull docker.io/library/golang:1.26.11
python3 tools/native-client-canary.py \
  --subscriptions \
  --subrouter bin/subrouter \
  --claude /path/to/claude \
  --codex /path/to/codex \
  --opencode /path/to/opencode
```

Use executable paths that bypass shell wrappers. The canary runs the three
clients, Subrouter, and the synthetic provider in a container with only
loopback networking. It creates fresh client homes and a tenant with a
restricted inference key under `bin/native-config`, then removes the run
directory. It checks that the inference key cannot upload accounts and that
Subrouter replaces it with the fixture's upstream credential. The subscription
run seeds a synthetic Claude setup token and a synthetic Codex OAuth account.
OpenCode uses a synthetic OpenAI API key. Omit `--subscriptions` to run all
three clients against API-key accounts.

The canary checks Messages through `/claude-code`, Responses over SSE, and
Chat Completions. Each client streams a prompt, reads a local fixture through
its own tool, and resumes with the same session ID. The resume request must
still include the tool result. Codex uses the outer container for isolation
during this local file read.

The fixture also returns HTTP 429. Codex reports the error with request
retries disabled. Claude Code and OpenCode report a retry and complete the
prompt when the fixture next succeeds.

## Check Pi

Use a Pi harness checkout with its dependencies installed. The runner loads
the full Pi package from that checkout and uses the Subrouter binary built
above.

```sh
pi_canary_checkout=/path/to/pi-harness
mkdir -p bin/pi-canary
podman pull docker.io/library/node:22-bookworm-slim
podman run --rm --pull=never --network none \
  --volume "$pi_canary_checkout:/pi-harness:ro" \
  --volume "$PWD/bin/subrouter:/bin/subrouter-canary:ro" \
  --volume "$PWD/tools/pi-client-canary.mjs:/run/pi-client-canary.mjs:ro" \
  --volume "$PWD/bin/pi-canary:/scratch:rw" \
  docker.io/library/node:22-bookworm-slim \
  node /run/pi-client-canary.mjs --pi-checkout /pi-harness \
  --subrouter /bin/subrouter-canary --scratch /scratch
```

Pi discovers the unified Subrouter model, backed by a synthetic Claude setup
token. Add `--account api-key` to use the route-qualified Claude model backed by
a synthetic Anthropic API key. Both runs check discovery, streaming, a Fabric
tool round trip, session resume, and scheduling a retry after quota exhaustion.
