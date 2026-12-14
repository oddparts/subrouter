.DEFAULT_GOAL := build

GORELEASER ?= goreleaser
IMAGE ?= subrouter:local
IMAGE_PLATFORM ?= linux/$(shell go env GOARCH)
GO_TEST ?= go test
export CGO_ENABLED := 0

.PHONY: build install test check integration-check snapshot artifacts image image-check release run accounts mock-upstream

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

integration-check:
	./ci/integration/check.sh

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
	docker build --platform "$(IMAGE_PLATFORM)" -t "$(IMAGE)" \
	  --build-arg SUBROUTER_BUILD_VERSION --build-arg SUBROUTER_BUILD_COMMIT \
	  --build-arg SUBROUTER_BUILD_DATE --build-arg SUBROUTER_BUILD_MAINLINE .

image-check: image
	@set -eu; \
	  container=$$(docker create --read-only --cap-drop ALL --security-opt no-new-privileges \
	    --tmpfs /tmp:rw,nosuid,size=16m --tmpfs /var/lib/subrouter:rw,nosuid,uid=65532,gid=65532,mode=0700 \
	    -e SUBROUTER_ACCOUNTING=1 -e SUBROUTER_PROXY_TOKEN=ci-proxy -e SUBROUTER_PROXY_TOKEN_FILE= \
	    -e SUBROUTER_ADMIN_TOKEN=ci-admin -e SUBROUTER_ADMIN_TOKEN_FILE= \
	    -e SUBROUTER_ACCOUNT_IMPORT_TOKEN=ci-import -e SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE= "$(IMAGE)"); \
	  trap 'docker rm -f "$$container" >/dev/null' EXIT; \
	  docker start "$$container" >/dev/null; \
	  for attempt in $$(seq 1 30); do \
	    if docker exec "$$container" /usr/local/bin/subrouter probe --ready; then exit 0; fi; \
	    sleep 1; \
	  done; \
	  docker logs "$$container"; exit 1

release:
	git merge-base --is-ancestor HEAD origin/oddparts-fork
ifeq ($(strip $(RELEASE_IMAGE)),)
	$(GORELEASER) release --clean
else
	@$(MAKE) release-forgejo
endif

.PHONY: release-forgejo
release-forgejo:
	@set -eu; \
	  api="$$GITHUB_SERVER_URL/api/v1/repos/$$GITHUB_REPOSITORY/releases"; \
	  auth=$$(mktemp); response=$$(mktemp); \
	  trap 'rm -f "$$auth" "$$response"' EXIT; \
	  test -n "$$GITEA_TOKEN"; printf 'Authorization: token %s\n' "$$GITEA_TOKEN" > "$$auth"; \
	  code=$$(curl -sS --max-time 30 --header "@$$auth" -o "$$response" -w '%{http_code}' "$$api/tags/$$GITHUB_REF_NAME"); \
	  case "$$code" in \
	    404) ;; \
	    200) jq -e --arg commit "$$(git rev-parse HEAD)" '.draft and .target_commitish == $$commit' "$$response" >/dev/null ;; \
	    *) printf 'Release lookup failed with HTTP %s\n' "$$code" >&2; exit 1 ;; \
	  esac; \
	  $(GORELEASER) release --clean --draft; \
	  commit=$$(git rev-parse HEAD); \
  build_date=$$(git show -s --format=%cI HEAD); \
  SUBROUTER_BUILD_VERSION="$${GITHUB_REF_NAME#v}" SUBROUTER_BUILD_COMMIT="$$commit" \
    SUBROUTER_BUILD_DATE="$$build_date" SUBROUTER_BUILD_MAINLINE=origin/oddparts-fork \
    $(MAKE) artifacts image-check IMAGE="$(RELEASE_IMAGE):$$GITHUB_REF_NAME"; \
	  docker push "$(RELEASE_IMAGE):$$GITHUB_REF_NAME"; \
	  digest=$$(docker inspect "$(RELEASE_IMAGE):$$GITHUB_REF_NAME" | jq -er --arg image "$(RELEASE_IMAGE)@" '.[0].RepoDigests[] | select(startswith($$image))'); \
	  curl -fsS --max-time 30 --header "@$$auth" "$$api/tags/$$GITHUB_REF_NAME" > "$$response"; \
	  id=$$(jq -er --arg commit "$$(git rev-parse HEAD)" 'select(.draft and .target_commitish == $$commit).id' "$$response"); \
	  jq --arg digest "$$digest" '{draft: false, body: (.body + "\n\nContainer: " + $$digest)}' "$$response" | \
	    curl -fsS --max-time 30 -X PATCH --header "@$$auth" --header 'Content-Type: application/json' --data-binary @- "$$api/$$id" >/dev/null; \
	  printf '%s\n' "$$digest"

run:
	go run ./cmd/subrouter serve

accounts:
	go run ./cmd/subrouter accounts

mock-upstream:
	go run ./cmd/mockupstream
