# Styx

[![latest release](https://img.shields.io/github/v/release/ishaanbatra/styx)](https://github.com/ishaanbatra/styx/releases/latest)

Personal multi-model dev orchestration CLI. Bare `styx` launches a conductor
(Claude Code or Codex) with an MCP toolbelt that dispatches work to Claude,
Codex, Antigravity (agy / Gemini), Ollama, and MLX, tracks each
subscription's budget, and keeps per-project memory and agent threads.

## Prerequisites

- **Go 1.25.12+** — to build (no cgo; sqlite is pure Go).
- **`claude` CLI** ([Claude Code](https://claude.com/claude-code)) with an
  active subscription — the only hard requirement at runtime; the default
  `styx` verb launches it as the conductor.
- **Optional channels** — `codex` (OpenAI), `agy` (Antigravity), `ollama`,
  and `mlx_lm.generate` (MLX) add dispatch targets; a missing one fails
  that dispatch with a classified error the conductor can route around. MLX models download
  on first use and its channel exits after each generation, leaving no model
  resident while idle. `gh` enables PR creation in `ship`; `graphify` enables
  knowledge graphs. Run `styx doctor` to see what's wired up.

styx rides your existing CLI subscriptions — there are no API keys to
configure. Platform support is tiered: macOS is the primary target (secrets
in the Keychain, ollama auto-launched); Windows is supported natively
(secrets in the Windows Credential Manager; start ollama yourself); Linux
works minus a secret store (no `migrate-secrets`) and ollama auto-launch.

## Install

macOS or Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/ishaanbatra/styx/main/install.sh | sh
```

Windows PowerShell:

```powershell
irm https://raw.githubusercontent.com/ishaanbatra/styx/main/install.ps1 | iex
```

With Go:

```sh
go install github.com/ishaanbatra/styx/cmd/styx@latest
```

Tagged releases are also available on the
[GitHub Releases page](https://github.com/ishaanbatra/styx/releases). Run
`styx update` to stay current when you installed a release directly.

### From source

Contributors can keep the local build-and-install workflow:

```sh
git clone https://github.com/ishaanbatra/styx.git
cd styx
./install.sh --from-source
```

Then migrate any plaintext secrets out of your shell rc:

    styx migrate-secrets

If you're upgrading from v0.1 with `gemini:*` references in routing.toml, styx
auto-rewrites them to `agy:default` on first v0.2 startup (with a backup).

## First run

On its first interactive terminal run, styx detects `claude`, `codex`, and
`agy` on `PATH` plus a reachable local Ollama server, then opens a short wizard.
Choose the subscriptions you have; styx writes a plain, hand-editable
`~/.config/styx/routing.toml` whose fallback chains avoid unavailable channels.
For a selected subscription whose CLI is missing, the wizard can run that
tool's official installer only after an explicit, default-off confirmation.
It never uses `sudo`.

The wizard runs only when stdin, stdout, and stderr are all terminals. CI,
pipes, redirected commands, and `STYX_NO_WIZARD=1` keep the previous behavior:
the standard routing file is seeded silently and unchanged. After setup, run
`styx doctor` to verify the selected tools and local models.

## Build manually

    make build       # produces ./bin/styx
    make test        # runs all tests
    make e2e         # hermetic JSON-RPC regression net against `styx mcp` (fake CLIs, no quota)
    make install     # builds and installs the local checkout to ~/bin/styx

## Verbs

### Global flags

| Flag | What it does |
|---|---|
| `--project <alias>` | Run the verb against a registered project, from anywhere (exact name or unique prefix) |
| `--dir <path>` | Run the verb against the repo at `<path>`, from anywhere |
| `--host claude\|codex` | Override `[conductor] host` for this conductor launch |

Without a project or directory flag, styx uses the current directory's repo.
An explicit target that can't be resolved is a clear error, never a silent
fallback.

### Conversational

| Verb | What it does |
|---|---|
| `styx` | Launch the configured Claude Code or Codex conductor with the styx MCP toolbelt — from any directory, git repo or not |
| `styx <repo...>` | Launch the conductor bound to one or more named repos (first is focus) |
| `styx launch [repo...]` | Same as the two rows above, explicit verb form |
| `styx resume [sessionID]` | Relaunch the configured conductor and rewire the styx toolbelt/guidance: Claude uses `--continue` / `--resume <id>`; Codex uses `resume --last` / `resume <id>` |

`styx`/`styx launch` starts `[conductor] host` (default `claude`, overridable
for one launch with `--host`). Claude Code receives a styx-owned MCP config and
appended system prompt; Codex receives equivalent per-invocation
`mcp_servers.styx.*` and TOML-encoded `developer_instructions` overrides, so
neither path mutates the host's user config. Both run in the project directory
with stdio passthrough. Extra repos are added directly with `--add-dir` and
noted in guidance so the brain also passes them as the `dispatch` tool's
`extra_roots`. Claude Code enforces non-`off` `route_gate` modes with hooks;
Codex currently degrades to guidance-only routing and narrates that limitation.


### Shipping

| Verb | What it does |
|---|---|
| `ship [--base <branch>] [goal...]` | Publish the current branch's committed work as a validated PR; `--base` targets a stacked branch instead of the default; refuses the selected base, dirty worktrees, and branches with no commits ahead |
| `ship --no-pr [goal...]` | Push committed work without drafting or opening a PR |
| `ship --no-push [goal...]` | Stop before drafting, pushing, or opening a PR |

`ship` (also reachable from the conductor as `pipeline_run ship`) derives a
grounded PR context from the branch diff, then drafts the title and body as two bounded prose
microtasks. Each starts on local
`mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit` and falls through to
`ollama:qwen2.5-coder:7b` when MLX is unavailable; the configured chain retains
`claude:haiku` after Ollama. Exhaustion uses deterministic text. Test/review
status is rendered from recorded facts; models cannot override it. Risky changes or repeated test/review
attempts create a draft PR, and allowlisted labels are applied best-effort
after creation. `--no-pr` and `--no-push` skip PR drafting entirely, so those
modes make no drafting calls. Complex goals, deterministic risk flags, or
unusually large diffs raise the drafting floor to Claude Sonnet with Codex
fallback instead of using local prose.

### Context + inspection

| Verb | What it does |
|---|---|
| `graphify <project> [--force]` | Build/refresh the graphify knowledge graph for a repo (wraps the external `graphify` CLI; errors if not installed; the conductor launch path skips instead) |
| `graphify ls` | List knowledge-graph freshness per registered project |
| `styx watch [repo]` | Live dispatch board — per-agent heartbeat + stall flags, refreshed from a running session or `styx mcp`, in a second terminal. Defaults to the current-directory project; an explicit `repo` resolves by registered name/prefix/path the same way `styx repl [repo]` does, so `styx watch otherRepo` follows a `styx repl otherRepo` session launched from anywhere |

Knowledge graphs write artifacts into each repo's working tree (`graphify-out/`); recommend adding `graphify-out/` to each repository's `.gitignore` or your global git excludes.

### Admin

| Verb | What it does |
|---|---|
| `budget` | Per-channel usage summary |
| `learn [--scorecard\|--dry-run\|--list\|--forget <id>]` | Digest dispatch outcomes + session retrospectives into learned routing/user preferences — plain-text memories with provenance, injected into conductor guidance; `--list` inspects, `--forget` reverses |
| `doctor [--fix]` | Preflight CLIs (including optional MLX presence), capability-card drift, callable Claude tiers, and required Ollama models; MLX model pre-download is deferred |
| `project ls/add/rm/rename/scan` | Manage project registry |
| `project scan [root] [--depth N]` | Walk down from `root` (default `~`), find git repos, bulk-register them (prunes node_modules/vendor; depth default 4) |
| `mcp` | Run styx as an MCP stdio server (JSON-RPC 2.0) exposing twelve tools to OpenClaw, Claude Code, and any MCP host (see [`docs/openclaw-integration.md`](docs/openclaw-integration.md)): `route` — pick a channel for a task (budget-aware, capability-floor-aware, with fallback chain); `budget_status` — per-channel usage/limits/cooldowns; `record_usage` — log usage a consumer ran outside styx; `channel_health` — circuit-breaker state, recent failures, error-kind buckets, cooldown; `recall` — semantic top-k recall over project + global long-term memory; plus the conductor dispatch surface: `dispatch` — send work to a persistent agent thread (claude/codex/agy) or a synchronous one-shot local Ollama/MLX task, awaited by default (or, for persistent agents only, with `background: true` as a task you `collect` later); `dispatch_parallel` — fan out an array of persistent-agent dispatches at once, awaited together, per-task results in input order; `thread_status` — list this project's persistent agent threads with turn counts and context usage, plus live/unclaimed background tasks; `collect` — fetch results by `task_id` or sweep everything finished, or set `wait: true` (optionally `timeout_s`) to block with live heartbeats until one task or all currently-outstanding tasks finish; `memory_save` — persist a durable fact, decision, todo, or routing preference to styx memory; `pipeline_run` — run the `ship` pipeline (validated PR), behind a confirm-token handshake; `rate_dispatch` — rate a recent dispatch outcome good/bad to feed styx's learning loop |
| `hook <event>` | Internal plumbing — the route-gate hook the launcher installs into conductor sessions (Claude Code invokes it, not you); denies inline WebSearch/WebFetch/Task/external-curl + MCP web tools and redirects to dispatch, per `[conductor] route_gate` |
| `migrate-secrets` | Move env-var secrets to the platform secret store (macOS Keychain / Windows Credential Manager) |
| `update` | Replace styx with the latest GitHub release after SHA-256 verification; Scoop/WinGet installs stay package-manager-owned |
| `upgrade` | Re-run routing migrations manually (including seeded conductor host/task settings) |
| `version` / `styx --version` | Print the styx version and exit |

Dispatches wait by default: while an agent works, live progress (tool-by-tool
activity plus the local-ollama watcher's narration) streams into the MCP
host's UI as progress notifications — no tokens, no polling — and the
findings return inline the moment the work finishes. `dispatch_parallel`
does the same for several agents at once. `background: true` detaches
instead; `styx watch` in a second terminal is live either way. Interrupting
an awaited call (Esc) detaches it — the agents keep working. When background
work is needed, call `collect` with `wait: true` instead of polling; it blocks,
streams the same heartbeats, and returns the result inline. A `timeout_s`
expiry or Esc detaches only the wait, leaving the tasks running and
collectible. For very long dispatches, raise your MCP client's tool-call
timeout (Claude Code: `MCP_TOOL_TIMEOUT`).

## Configuration

- `~/.config/styx/routing.toml` — budget caps, local models, conductor
  settings, and the routing rules for PR drafting; `[ollama].host`
  overrides `OLLAMA_HOST` (scheme-less `host:port` is accepted)
- `~/.config/styx/guidance.md` — the conductor's guidance (which channel
  suits which work); edit freely, an unedited file upgrades with styx
- `~/.config/styx/projects.toml` — registered projects (auto-managed)
- `~/.config/styx/state/usage.db` — append-only sqlite usage log
- `~/.config/styx/state/memory/<id>.db` — per-project memory, keyed by stable project id
- `~/.config/styx/state/threads/<id>.json` — agent thread state, keyed by stable project id
- Secrets live in the platform secret store (macOS Keychain service `styx` /
  Windows Credential Manager target prefix `styx/`).

The conductor host is configured in the routing file and defaults to Claude
Code. Existing configs receive the default key through the normal idempotent
routing upgrade without replacing a host already chosen by the user:

```toml
[conductor]
host = "claude" # claude | codex
```

The seeded routing table carries rules only for styx's own model calls: PR
title and body drafting in `ship`. Which CLI handles a dispatch is the
conductor's decision, steered by `guidance.md`. Rules for verbs styx no
longer has (`research`, `debug`, `grunt`, ...) are inert if your file still
carries them; delete them at will.
The `pr.title` and `pr.body` rules use local
`mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit` with
`ollama:qwen2.5-coder:7b` then `claude:haiku` in the configured fallback chain
for ordinary changes, plus a preceding `complex` rule using Claude Sonnet with
Codex fallback. A missing `mlx_lm.generate` fails through within the same call
rather than producing a dead draft. Startup and `styx upgrade` add missing PR
rule groups and promote only untouched prior seeded Ollama-primary PR shapes;
customized routes are preserved.

## Deps

- `claude` CLI (Anthropic) — required for Claude channels or conductor sessions
- `codex` CLI (OpenAI, signed in via ChatGPT Plus) — required for Codex channels or conductor sessions
- `agy` CLI (Antigravity, replaces gemini-cli): `curl -fsSL https://antigravity.google/cli/install.sh | bash`
- `ollama` (local)
- `mlx_lm.generate` from `mlx-lm` (optional local load-generate-exit channel)
- `gh` (for PR creation in `ship`)
