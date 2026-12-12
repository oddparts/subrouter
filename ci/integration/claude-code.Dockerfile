FROM docker.io/library/node:24-trixie@sha256:770709aad57b8fdddbad76e76ce88139b9f8411eff7339bb0d923558498550b4 AS download

RUN set -eu; \
    curl -fsSL --retry 3 --max-time 180 -o /claude.tgz \
      https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-2.1.332.tgz; \
    printf '%s  %s\n' 7f8256873c18bad2481d2702eff75838f5fab36f2db7b6400e1b0e8bccf0387ab97c53c4b94782861d8d31f8a74a0d06ad472463169e79b0b88740ea88accb73 /claude.tgz | sha512sum --check --strict -; \
    tar -xOzf /claude.tgz package/claude > /claude; \
    chmod 0755 /claude; \
    rm /claude.tgz

FROM docker.io/library/debian:trixie-slim@sha256:ab3b3c8c5159eebfca4376430132d53c4d425f869c765ecbe47177a030da575d

COPY --from=download /claude /usr/local/bin/claude
ENV CLAUDE_CODE_TEST_BINARY=/usr/local/bin/claude
USER 65532:65532
