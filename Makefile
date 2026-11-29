.DEFAULT_GOAL := build

GORELEASER ?= goreleaser
IMAGE ?= subrouter:local
IMAGE_PLATFORM ?= linux/$(shell go env GOARCH)
GO_TEST ?= go test
export CGO_ENABLED := 0

.PHONY: build install test check snapshot artifacts image image-check run accounts mock-upstream

build:
	$(GORELEASER) build --snapshot --single-target --output bin/subrouter

install:
	go install ./cmd/subrouter

test:
	$(GO_TEST) ./...

check:
	@files=$$(gofmt -l .); test -z "$$files" || { printf '%s\n' "$$files"; exit 1; }
	go vet ./...
	$(MAKE) test

snapshot:
	$(GORELEASER) release --snapshot --clean
	$(MAKE) artifacts image-check

# GoReleaser records the upload names separately from the raw binary paths.
artifacts:
	mkdir -p dist/assets
	jq -r '.[] | select(.type == "Binary" and (.name | startswith("subrouter_"))) | [.path, .name] | @tsv' dist/artifacts.json | \
	  while read -r path name; do cp "$$path" "dist/assets/$$name" || exit; done
	cp dist/SHA256SUMS dist/metadata.json dist/assets/
	cd dist/assets && sha256sum -c SHA256SUMS

image:
	docker build --platform "$(IMAGE_PLATFORM)" -t "$(IMAGE)" .

image-check: image
	@set -eu; \
	  container=$$(docker create --read-only --cap-drop ALL --security-opt no-new-privileges \
	    --tmpfs /tmp:rw,nosuid,size=16m --tmpfs /var/lib/subrouter:rw,nosuid,uid=65532,gid=65532,mode=0700 \
	    -e SUBROUTER_PROXY_TOKEN=ci-proxy -e SUBROUTER_PROXY_TOKEN_FILE= \
	    -e SUBROUTER_ADMIN_TOKEN=ci-admin -e SUBROUTER_ADMIN_TOKEN_FILE= \
	    -e SUBROUTER_ACCOUNT_IMPORT_TOKEN=ci-import -e SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE= "$(IMAGE)"); \
	  trap 'docker rm -f "$$container" >/dev/null' EXIT; \
	  docker start "$$container" >/dev/null; \
	  for attempt in $$(seq 1 30); do \
	    if docker exec "$$container" /usr/local/bin/subrouter probe --ready; then exit 0; fi; \
	    sleep 1; \
	  done; \
	  docker logs "$$container"; exit 1

run:
	go run ./cmd/subrouter serve

accounts:
	go run ./cmd/subrouter accounts

mock-upstream:
	go run ./cmd/mockupstream
