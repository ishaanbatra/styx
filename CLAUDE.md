# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

# Styx

Go CLI that orchestrates dev work across five AI channels — claude, codex, agy
(Antigravity), ollama, and mlx. Bare `styx` launches a conductor (Claude Code
or Codex) with `styx mcp` attached as its toolbelt; the conductor dispatches
work to the channels while styx tracks budgets, memory, and agent threads.
The CLI surface is deliberately small: launch/resume, `ship`, `mcp`, and a
few admin verbs.

## Doc tree — navigate docs first, code second

Each doc declares `owns:` globs in its frontmatter and is the authority on
those files:

- `docs/ARCHITECTURE.md` — owns `cmd/styx/**`, `internal/**`, `testdata/**`,
  `e2e/**`: all subsystems (channels, agent threads, conductor MCP tools,
  budget, memory, guidance, ship, launcher) and the on-disk layout
- `README.md` — user-facing verb table, install, configuration paths

**Drift contract (the most important rule in this file):** before editing a
source file, load its owner doc. After editing code, update the owner doc **in
the same commit** and bump its `last_verified` date. Adding/removing/renaming
a verb also means updating README.md's verb table. Stale docs are worse than
no docs. A PostToolUse hook in `.claude/settings.json` reminds you after every
`.go` edit — do not dismiss it.

## Architecture

- **Verb dispatch** (`cmd/styx/dispatch.go`): two-tier verb switch; `loadApp()`
  wires routing + budget tracker + router + progress-decorated channels
- **Launcher** (`internal/launcher/` + `cmd/styx/launch.go`): starts the
  conductor host with the styx MCP config, guidance, and route-gate hooks
- **Conductor MCP tools** (`cmd/styx/mcp*.go` + `internal/mcpserver/`):
  `dispatch`, `dispatch_parallel`, `collect`, `thread_status`, `memory_save`,
  `pipeline_run ship`, `budget_status`, `channel_health`, `recall`; the
  background task registry lives in `cmd/styx/mcp_tasks.go`
- **Agent threads** (`internal/agent/`): persistent claude/codex/agy sessions
  with resume, distill-and-restart, and budget recording
- **Channels** (`internal/channel/` + claude/codex/agy/ollama/mlx adapters):
  the provider abstraction; subprocess CLIs or ollama HTTP, classified errors
- **Guidance** (`internal/guidance/`): the seeded, user-editable
  `guidance.md` that steers which channel the conductor picks
- **Budget** (`internal/budget/`): append-only sqlite usage log, 5h/weekly
  message windows, cooldowns, circuit-breaker query
- **Memory** (`internal/memory/`): per-project and global sqlite stores with
  embedding recall; saved preferences are folded into guidance at launch
- **Ship** (`cmd/styx/ship.go`, `cmd/styx/pr_draft.go`, `internal/execute/`,
  `internal/prdraft/`): validated PR publication with model-drafted,
  fact-checked title/body
- **Router** (`internal/router/` + `internal/signals/`): first-match rules
  from `~/.config/styx/routing.toml` with budget degradation down fallback
  chains; its only caller is PR drafting
- **Activity** (`internal/activity/` + `cmd/styx/watch.go`): live dispatch
  board, ollama stall watcher, disk mirror for `styx watch`
- **Graph** (`internal/graph/`): per-project graphify knowledge-graph
  freshness — wraps the external `graphify` CLI, artifacts in-repo at
  `graphify-out/`, HEAD-drift staleness, auto-built on conductor launch
- **Distribution** (`internal/onboard/`, `internal/update/`, `install.sh`,
  `install.ps1`, `.goreleaser.yaml`): first-run wizard, self-update, release
- **Progress** (`internal/progress/`): TTY-aware `[styx]` stage narration

Read `docs/ARCHITECTURE.md` for data flow and per-package detail before
touching any of these.

## Key tech decisions

- Channels are CLIs/HTTP, never SDKs — styx rides the user's existing
  subscriptions (claude/codex/agy CLIs, local ollama). Do not add API-key SDK
  clients.
- The conductor (a frontier model in Claude Code or Codex) decides which
  channel gets which work, steered by plain-text `guidance.md`. styx does not
  run its own LLM router; `routing.toml` holds settings plus the rules for
  styx's own PR-drafting calls.
- SQLite via `modernc.org/sqlite` (pure Go, no cgo). Don't switch drivers.
- Tiered platform support: macOS first-class (ollama auto-launch), Windows
  native, Linux best-effort. Platform code goes behind build tags
  or `runtime.GOOS` checks — never inline `exec` of OS-specific tools.
- State is files on disk (TOML/JSON/SQLite under `~/.config/styx/`), atomic
  tmp+rename writes. No daemons.

## Common commands

```bash
make build                              # go build -> ./bin/styx
make test                               # go test ./...
make install                            # build + copy to ~/bin/styx (backs up old)
go test ./internal/router/ -v           # one package
go test ./internal/agent/ -run TestRunner -v   # one test
go vet ./... && gofmt -w .              # before every commit
make e2e                                # hermetic JSON-RPC run against `styx mcp`
```

## Coding standards

- Table-driven tests with `t.Run`; fakes over mocks (httptest for ollama,
  scripted `testdata/fakeagent` for CLI agents, in-memory stubs for interfaces)
- Wrap errors with context: `fmt.Errorf("load registry: %w", err)`; channel
  errors as `channel.ClassifiedError` so the router can label them
- Status/narration to stderr via `logStatus`/`progress` (respect `--quiet`);
  results to stdout
- New packages get a doc comment explaining their role in the orchestration
- File writes are atomic (tmp + rename); follow `paths` helpers for locations

## Branches and releases

- `main` is the release branch. Every push to it runs
  `.github/workflows/release.yml`, which tags the next version and publishes
  binaries that `styx update` installs. Never push or merge to `main` unless
  the user asks for a release.
- `staging` is where finished work collects. Pushing to it only runs
  `.github/workflows/ci.yml` (vet, tests, GoReleaser snapshot) — the same job
  the release runs first — and publishes nothing. Branch from `staging` and
  merge or open pull requests into `staging`.
- `make promote` releases everything on staging in one go: it fast-forwards
  `main` to `origin/staging` after checking that ci passed on that commit.
  Run it only when the user asks. Because it is a fast-forward the two
  branches stay identical afterwards; never squash-merge staging into main,
  which would make them diverge.
- The version bump comes from the commit subjects since the last tag: `feat:`
  bumps the minor version, anything else the patch.

## What NOT to do

- Never call provider HTTP APIs directly for claude/codex/agy — always shell
  out to their CLIs (subscription auth lives there)
- Never swallow errors (`x, _ :=`) — surface them through progress stages or
  wrapped returns; silent fallback caused real bugs here
- Never write secrets to disk or env — styx stores none; it rides the CLIs'
  own subscription auth
- Never change `guidance.Seed` without appending the retired seed's SHA-256
  to `retiredSeedSums`, or unedited guidance files stop upgrading
- Never let a subprocess run unbounded — every exec gets a context with
  timeout or an interruptible signal context
- Don't edit `~/.config/styx/routing.toml` defaults without updating
  `cmd/styx/default_routing.go` (the seeded copy) and its upgrade path
