# Check a Claude Code update on macOS

Use an installed or downloaded Claude Code executable. Set `--expected-version`
to the version you want to check. For a downloaded executable, pass the checksum
from the platform manifest linked by Anthropic's installer with `--sha256`.

```sh
uv run tools/claude-code-canary.py \
  --binary "$(command -v claude)" \
  --expected-version 2.1.332 \
  --output-dir "$PWD/.claude-canary"
```

The canary reads existing settings, plugins and hooks through read-only
references and gives the client a separate runtime and cache directory. Use
`--normal-config-dir` if your settings live outside `~/.claude`. Seatbelt
limits network access to one loopback port and restricts writes to the canary
workspace and terminal devices.

Three starts check a cold catalog, a warm start, and a catalog delayed by
2.25 seconds. The delayed run opens the picker early and reopens it after
discovery. Each start has a 20-second deadline. The report gives the result
for each start. Unexpected requests, version mismatches, and missing picker
evidence fail the check. Inference is rejected at the local gateway.

The offline harness tests run with `uv run tools/test_claude_code_canary.py`.
