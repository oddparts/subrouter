#!/bin/sh
set -eu

engine=${CONTAINER_ENGINE:-docker}
dockerfile=ci/integration/claude-code.Dockerfile
image=${INTEGRATION_FIXTURE_IMAGE:-}
if [ -z "$image" ]; then
    image="localhost/subrouter-claude-integration:$(git hash-object "$dockerfile")"
    if ! "$engine" image inspect "$image" >/dev/null 2>&1; then
        "$engine" build --platform linux/amd64 --file "$dockerfile" --tag "$image" ci/integration
    fi
fi

mkdir -p bin
fixture=$(mktemp -d "$PWD/bin/integration.XXXXXX")
trap 'rm -f "$fixture/proxy.test"; rmdir "$fixture"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -tags claudeintegration -c -o "$fixture/proxy.test" ./internal/proxy
# Both remote and local container engines receive the same test binary.
"$engine" run --rm -i --platform linux/amd64 --pull never --network none --read-only \
    --user 65532:65532 --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp:rw,exec,nosuid,nodev,mode=1777 \
    --entrypoint /bin/sh "$image" -ec '
        umask 077
        cat > /tmp/integration.test
        chmod 500 /tmp/integration.test
        test_name=TestClaudeCodeClientDiscoveryAndCompaction
        /tmp/integration.test -test.list "^$test_name$" | grep -qx "$test_name"
        exec /tmp/integration.test -test.v -test.timeout=2m -test.run "^$test_name$"
    ' < "$fixture/proxy.test"
