# test-bazaar-plugin

Shared offline verification and live end-to-end (E2E) acceptance testing GitHub Actions & reusable workflows for Bazaar Compute plugins.

## Actions & Reusable Workflows

- **`open-bazaar/test-bazaar-plugin/offline@v0`**: Cross-platform (`ubuntu-24.04`, `macos-15`, `windows-2025`) manifest validation, deterministic `plugin.zip` packaging, `bcn plugin install --approve` / `list` / `show`, and optional plugin-owned offline tests. Supports `channel`, `harness`, `starlink`, and data-only `locale` packages, including `[locales]` catalogs; BCN validates catalog contents during installation.
- **`open-bazaar/test-bazaar-plugin/harness@v0`**: Shared 8-scenario live Harness E2E acceptance suite (`mcp-once`, `mcp-session`, `mcp-always`, `bcc`, `full-access`, `recovery`, `refresh`, and a single-turn `background` contract check) with configurable `skip-scenarios`, declarative `tests/acceptance.json` profiles, zero arbitrary per-turn timeout, and optional exact llama.cpp KV prefix caching via `@actions/cache`.
- **`open-bazaar/test-bazaar-plugin/channel@v0`**: Shared live Channel E2E runner and `pkg/channeltest` capability-selected scenario suite, providing `bcn` setup, the canonical deterministic echo/attachment/quote/edit Lua fixture harness (`BCN_FIXTURE_HARNESS_DIR`), and `BCN_SKIP_SCENARIOS` forwarding.
- **`.github/workflows/harness-ci.yml`**: One-call reusable workflow combining Linux offline checks + dynamic scenario matrix (`ALL_8 - skip-scenarios`) + live E2E + artifact upload.
- **`.github/workflows/channel-ci.yml`**: One-call reusable workflow combining Linux offline checks + live Channel E2E + artifact upload.

This repository runs Go vet/tests/build and script syntax checks once on Linux.
The reusable workflows also default to Linux. Assess each plugin before adding
platforms: HTTP/API scenarios do not need a three-OS matrix; platform-dependent
CLI installation, process handling, filesystem behavior, or shell integration may
need targeted checks. Such plugins can set `check-runners` to a JSON runner list,
for example `'["ubuntu-24.04", "windows-2025"]'`.

The channel fixture harness accepts an optional `root_post_marker` string in its harness configuration. When set, a command-free message in a topic root (`#<name>:<id>`, without ` · `) makes the harness send `<marker> post` through real `bcc`, allowing WeCom E2E to start a bot-owned post. It defaults to empty (disabled); post threads, DMs, and existing E2E commands keep their normal behavior.

## Harness Acceptance Profile (`tests/acceptance.json`)

```json
{
  "skip_scenarios": ["mcp-session", "mcp-always"],
  "full_access_scenarios": ["full-access", "background"],
  "api_key_env": "ANTHROPIC_API_KEY",
  "command_approval_action": "Bash",
  "steer_input": "/cost",
  "process_match": ["--session-id=", "--resume="],
  "process_env_key": "CLAUDE_CONFIG_DIR",
  "instruction_files": ["AGENTS.md", "CLAUDE.md"],
  "refresh_file": "CLAUDE.md",
  "refresh_wait_seconds": 3,
  "prepare_script": "tests/prepare-e2e.sh"
}
```

## Example Harness Workflow

```yaml
name: CI
on:
  push:
    branches: [main]
  pull_request:
  workflow_dispatch:
  workflow_call:
    inputs:
      ref:
        required: true
        type: string

jobs:
  ci:
    uses: open-bazaar/test-bazaar-plugin/.github/workflows/harness-ci.yml@v0
    with:
      ref: ${{ inputs.ref || github.sha }}
      extra-test-dir: tests
      setup-cli-script: |
        npm install --global @openai/codex@latest
        codex --version
        sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
      artifact-prefix: codex-e2e
```

## Shared Channel scenarios

Channel plugins call `channeltest.Run(t, "acceptance.json", newDriver)` from their
live Go test. `pkg/channeltest` owns node installation/start/restart, review gates,
message polling, scenario steps, and assertions. A driver only sends/reads real
platform messages, translates receipts, downloads files, and performs supported
platform actions such as editing or interrupting a connection. Provider APIs are
never mocked.

Each plugin keeps `tests/acceptance.json` with `openings` (`root`, `topic`), enabled
`scenarios`, and an `unavailable` reason for every other scenario. These describe
**automated test coverage**, not whether the product supports the feature. For
example, a platform can support approval cards while its bot API cannot click one.
The suite prints enabled/unavailable/explicitly skipped coverage in its test log.
`BCN_SKIP_SCENARIOS` can disable scenarios or `opening=root`/`opening=topic`;
`opening=group` remains an alias for `opening=root`.

The shared scenarios cover replies, long-message order/completeness, outgoing and
incoming files, PNG and JPEG metadata, topic approval inheritance and replies,
edits, DMs, quoted messages/backfill, recoverable or terminal disconnections,
approval-card display and button interaction, and direct-secret restart. Topic
inheritance/reply and card display/action are separate coverage levels. Drivers
must provide the corresponding real operations before declaring a level enabled.
Card-interaction coverage is unavailable for the current three peer-bot drivers;
the suite never treats a synthetic callback or a skipped scenario as acceptance.
Card levels use `workspace-write` to avoid full-access automatic approval and
require a real human-origin driver: the agent rejects bot-origin approval requests
before sending a card to the channel.

All enabled cases run sequentially against the same real node and fixture harness
within each opening, preserving the existing single live CI job per channel.
Quoted parents are sent while the node is stopped. The backfill level additionally
requires a quiet received event, persistence, and the echoed quoted content; this
allows reconnect replay without mistaking it for proof of backfill.

Channel integrations always follow `offline@v0` and `channel@v0` without pinning
`github.com/open-bazaar/test-bazaar-plugin` in their `tests/go.mod`. Both Actions
wire a temporary `GOWORK` workspace pairing the checked-out `test-bazaar-plugin`
action root with the plugin's `tests/` module so fixtures and Go assertions stay in
lockstep. To run a channel plugin's Go tests locally against a checkout of this
repository:

```bash
work_tmp="$(mktemp -d)"
(cd "$work_tmp" && GOWORK=off go work init /path/to/test-bazaar-plugin /path/to/plugin/tests)
GOWORK="$work_tmp/go.work" go test -v -count=1 ./tests/...
rm -rf "$work_tmp"
```
