# test-bazaar-plugin

Shared offline verification and live end-to-end (E2E) acceptance testing GitHub Actions & reusable workflows for Bazaar Compute 0.4 plugins.

## Actions & Reusable Workflows

- **`open-bazaar/test-bazaar-plugin/offline@v0`**: Cross-platform (`ubuntu-24.04`, `macos-15`, `windows-2025`) manifest validation, deterministic `plugin.zip` packaging, `bcn plugin install --approve` / `list` / `show`, and optional plugin-owned offline tests. Supports `channel`, `harness`, `starlink`, and data-only `locale` packages, including `[locales]` catalogs; BCN validates catalog contents during installation.
- **`open-bazaar/test-bazaar-plugin/harness@v0`**: Shared 8-scenario live Harness E2E acceptance suite (`mcp-once`, `mcp-session`, `mcp-always`, `bcc`, `full-access`, `recovery`, `refresh`, `background`) with configurable `skip-scenarios`, declarative `tests/acceptance.json` profiles, zero arbitrary per-turn timeout, and optional exact llama.cpp KV prefix caching via `@actions/cache`.
- **`open-bazaar/test-bazaar-plugin/channel@v0`**: Shared live Channel E2E runner providing `bcn` setup, the canonical deterministic echo/attachment/quote/edit Lua fixture harness (`BCN_FIXTURE_HARNESS_DIR`), and `BCN_SKIP_SCENARIOS` forwarding.
- **`.github/workflows/harness-ci.yml`**: One-call reusable workflow combining 3-OS offline checks + dynamic scenario matrix (`ALL_8 - skip-scenarios`) + live E2E + artifact upload.
- **`.github/workflows/channel-ci.yml`**: One-call reusable workflow combining 3-OS offline checks + live Channel E2E + artifact upload.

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
