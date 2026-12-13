---
owns:
  - "cmd/styx/**"
  - "internal/**"
  - "testdata/**"
  - "e2e/**"
last_verified: 2026-12-13 # unused-feature cleanup: conductor + ship surface
---

# Styx Architecture

As-built architecture of the styx CLI. This doc is the authority on every file
matched by the `owns:` globs above — read the relevant section before editing
those files, and update it (plus `last_verified`) in the same commit as any
code change that alters behavior described here.

## System overview

Styx is a Go CLI that puts a conductor — Claude Code or Codex, launched by
bare `styx` — in front of five AI channels: claude (Anthropic CLI), codex
(OpenAI CLI), agy (Google Antigravity CLI), ollama (local HTTP), and MLX
(local `mlx_lm.generate` subprocess). The conductor decides which channel
gets which work, steered by `guidance.md`; styx gives it the tools to act on
that decision (`styx mcp`), keeps the budget ledger, and holds per-project
memory and agent threads.

```
argv ──► cmd/styx/main.go (global flags: --quiet --verbose --project --dir --host)
              │ ensureFirstRun(): first-run onboard/seed
              │ ~/.config/styx/routing.toml, then routing upgrade checks
              ▼
        cmd/styx/dispatch.go
              │ no-app verbs (help, version, upgrade, update, project, budget,
              │               prefs, doctor, watch, hook)
              │ app verbs → loadApp(): routing.toml + budget.Tracker + router + channels
              │               (launch/resume/bare styx, mcp, ship, graphify)
              ▼
   bare `styx` ─► internal/launcher ─► host CLI (claude | codex)
                                          │ MCP stdio
                                          ▼
                                   `styx mcp` (cmd/styx/mcp*.go)
              dispatch / dispatch_parallel / collect / thread_status
              budget_status / channel_health / recall / memory_save / pipeline_run
                                          │
              ┌───────────────────────────┴──────────────────────┐
              ▼                                                  ▼
   internal/agent (persistent threads)              one-shot local task
              │                                                  │
              ▼                                                  ▼
        internal/channel (decorated: WithProgress → WithMemoryGuard → WithTimeout/raw)
              ├── channel/claude   exec `claude -p`
              ├── channel/codex    exec `codex exec`
              ├── channel/agy      exec `agy -p --dangerously-skip-permissions [--model <name>]`
              ├── channel/mlx      exec `mlx_lm.generate` (load → generate → exit)
              └── channel/ollama   configured HTTP endpoint (resident daemon; auto-launches the app)
```

Every send is recorded in the budget DB. `internal/router` and the rules in
`routing.toml` now serve one caller: the PR title/body drafting that `ship`
does itself.

## cmd/styx — verbs and app wiring

One file per verb (`launch.go`, `ship.go`, `mcp.go`, `budget.go`, `prefs.go`,
`doctor.go`, `project.go`, `graphify.go`, `watch.go`, `hook.go`, `update.go`,
`upgrade.go`). Shared pieces:

- `main.go` — `parseGlobalFlags` strips `--quiet`/`--verbose` plus
  `--project <alias>` / `--dir <path>` / `--host claude|codex`;
  help and version aliases dispatch before `ensureFirstRun`, so informational
  queries never create or migrate user configuration;
  `ensureFirstRun` seeds config; bare
  `styx` constructs the app and calls `cmdLaunch(a)`, handing off to the
  configured conductor host (see "Launcher" below); errors exit 1 with a `styx:`
  prefix. Declares the linker-stampable `var styxVersion = "0.4.0-dev"` and
  resolves its display value in this order: a non-development linker stamp,
  the Go build info's tagged module version (for `go install ...@latest`), a
  `dev-<short-revision>` value with an optional `-dirty` suffix, then the
  development default. Both bare-conductor and normal verb launch paths run
  the best-effort update hooks before doing command work; hook failures are
  visible only with `--verbose` and can never change the command result.
- `dispatch.go` — verb switch in two tiers: verbs that don't need the full app
  run first (including `help`/`-h`/`--help` and `version`/`--version`/`-V`,
  which print without first-run setup and return immediately — no app, no
  conductor); the rest construct `app{routing, tracker, router, channels,
  progress}` via `loadApp()`. `loadApp()` runs a best-effort model refresh when
  `models.json` is stale and reloads routing if a de-pin migration ran, then
  shares the budget tracker with the router for both cap checks and
  3-failures-in-10-minutes circuit breaking. `rawChannel()` unwraps the
  progress decorator for callers that narrate themselves, leaving
  memory-guard and timeout protection in place. `resolveGlobalTarget(arg)` combines a verb's
  positional target with global `--project` / `--dir` flags and routes every
  project-scoped verb through `internal/target.Resolve`; this replaces the old
  `resolveTarget` / `resolveProjectArg` split and removes the silent cwd
  fallback for failed explicit targets. `seedMessageLimits` applies
  routing.toml message caps (with built-in fallbacks) to the budget tracker.
  The verb switch has explicit `launch` (→ `cmdLaunch`) and `resume`
  (→ `cmdResume`, first positional arg as the optional session ID) cases.
  When no verb matches and every positional token resolves to a registered
  project (`allReposResolve`), the dispatcher launches the conductor bound to
  those repos (first becomes the focus, via `cmdLaunch`); otherwise it
  returns an `unknown verb or project` error pointing at `styx help` —
  free-form requests belong inside the conductor session. `mcp`, `ship`, and
  `graphify` are also app verbs (they need the full `app{router, tracker}`
  from `loadApp()`) and are dispatched in the second switch.
- `update.go` — the first-tier `styx update` verb rejects development builds
  and Scoop/WinGet-owned executables, then uses `go-selfupdate` to replace the
  current binary from `ishaanbatra/styx` releases after verifying its archive
  against `checksums.txt`. The hidden `--check-only` form is the detached
  launch-check entry point. The routing-migration `styx upgrade` verb remains
  separate and unchanged.
- `launch.go` — `cmdLaunch(a *app, repos ...string) error`, the conductor
  front door, and `cmdResume(a *app, sessionID string) error`, which
  relaunches the selected host's session: Claude maps to `--resume <id>` /
  `--continue`; Codex maps to `resume <id>` / `resume --last`. Both are thin
  wrappers over `launchConductor(a, repos, resumeSession)`. Resume takes no
  repo arguments (sessions are per-directory, so it is cwd-anchored like bare
  `styx`; extra repos are out of scope), and the selected `launcher.Host` maps
  the request through `ResumeArgs`. `launchConductor`'s first line is
  `ensureInteractiveTTY()`: it refuses to launch (returning an actionable
  error instead of letting an interactive host CLI fail later with a cryptic
  non-TTY error) whenever stdin isn't a character device, per the var-swappable
  `stdinIsTTY func() bool` (tests stub it; production stats `os.Stdin` and checks
  `os.ModeCharDevice`). It then resolves the focus project
  (first repo by alias, or `resolveGlobalTarget("")` for bare
  `styx` so cwd still works). Uniquely among verbs, bare `styx` outside any
  git repository does not error: `resolveLaunchTarget` catches
  `project.ErrNotInGitRepo` (implicit-cwd case only — explicit repo args and
  `--project`/`--dir` stay strict) and launches in the plain directory,
  synthesizing an unregistered `Project{Name: base(cwd), Path: cwd}` and
  narrating via `logStatus`; project-scoped MCP tools then require a
  registered repo per-call. Resolves any extra repos — passed to the
  launcher as `Opts.ExtraRepos` (rendered as `--add-dir` flags on either host)
  and folded into the guidance as a note telling the conductor to
  also pass them as the MCP `dispatch` tool's `extra_roots` so dispatched
  agent threads get the same access → fire background graph builds for stale bound repos
  (`ensureGraphsFresh`, see Graph section) → loads `internal/guidance.Load(project.Path)`,
  folds in the saved-preference sections from `recallRoutingPrefs()` and
  `recallUserPrefs()` when non-empty, resolves the running
  `styx` binary via `os.Executable()`, selects a host using global `--host` >
  `[conductor] host` > `claude` precedence, rejects unknown values with the
  supported host list, narrates Codex's guidance-only route-gate degradation,
  and calls that host's `Launch(ctx, launcher.Opts{...})`.
  Both recall helpers are `topLearnedPrefs(kind)`: open the global memory
  store, take `TopByKind(kind, 5)` (kind-exact, no embedder, so it works with
  ollama down), and join the texts. They are a pure enhancement: any failure
  is narrated via `logStatus` and yields `""` rather than blocking the launch.
- `default_routing.go` — the seeded `routing.toml` content (`defaultRoutingTOML`):
  budget caps, model tiers, local-model and conductor settings, and rules for
  `pr.title`/`pr.body` only. Its `[ollama]` block leaves `host` blank so `OLLAMA_HOST` and then the
  built-in loopback endpoint remain the runtime defaults, sets local-model
  residency to `keep_alive = "5m"`, and leaves startup model preloading off,
  prioritizing memory headroom for cloud CLI subprocesses; users with spare
  RAM can opt into an explicit endpoint, longer residency, or
  `preload_models = true`.
- `internal/onboard` — first-run routing setup called only from
  `ensureFirstRun`'s absent-`routing.toml` branch. It requires stdin, stdout,
  and stderr TTYs with `CI` and `STYX_NO_WIZARD` both unset; its Ollama probe
  uses the shared host resolver (environment then built-in default, because no
  routing file exists yet); every other path
  atomically writes `defaultRoutingTOML` byte-for-byte, preserving scripted
  and e2e behavior. `SeedRouting` reports which branch ran so `ensureFirstRun`
  can distinguish a completed wizard from the fallback and tell fallback users
  to review the seeded file and run `styx doctor`. The interactive path probes
  `claude`/`codex`/`agy` via
  `exec.LookPath` and Ollama via its local `/api/tags` endpoint, preselects a
  `huh` subscription multi-select, and atomically writes a comment-preserving,
  hand-editable tailored routing file. Its pure `TailorRouting` filters or
  promotes targets around unavailable channels (including parallel review
  synthesis); seeded MLX primaries stay optimistic because missing binaries
  fall through at runtime, while their fallback lists are limited to selected
  subscriptions (or replenished from those subscriptions if filtering would
  leave none). Installer confirms are default-off and use bounded
  `exec.CommandContext` argument vectors with streamed I/O, never shell
  interpolation or `sudo`. Routing migrations remain owned exclusively by
  `config.UpgradeRoutingFile` and run afterward unchanged.
- `doctor.go` — `cmdDoctor` runs model refresh/de-pin migration, preflights
  local CLIs against the flag cards in `cli_cards.go` (the flags styx passes
  to each CLI, so an upstream rename shows up as drift), reports whether each CLI runs
  with native resume or styx-maintained continuity, checks distinct configured
  Claude tier aliases with a cheap one-shot call, detects the optional
  `mlx_lm.generate` binary on PATH without making absence unhealthy, and
  verifies that Ollama has both the local chat model (`[brain] model`,
  `qwen2.5-coder:7b` by default) and the embedding model pulled. `--fix` pulls missing Ollama models; MLX cache
  inspection and model pre-download are explicitly deferred.
- `prefs.go` — `cmdPrefs(args []string) error`, the `styx prefs` verb.
  `ls` (the default) renders `KindRoutingPreference` + `KindUserPreference`
  items from the global store via `memory.Store.TopByKind`, with
  id/source/date/confidence so entries are addressable; `forget <id>`
  hard-deletes one via `memory.Store.Delete`. Both go through
  `openGlobalMemory()`, which opens (creating if needed)
  `~/.config/styx/state/memory/global.db` — the same store the launcher's
  `recallRoutingPrefs`/`recallUserPrefs` read for guidance injection. The
  verb needs no routing or budget wiring, so it is dispatched before the
  app is built. Unknown subcommands and a missing/non-numeric id error
  immediately.
- `mcp.go` — the budget/health/recall tool handlers, their JSON schemas, and
  the `styx mcp` command entry point. Defines `budgetStatusArgs` (Channel),
  `budgetSnapshot` (Channel, SessionCount/Limit, WeeklyCount/Limit,
  percentages, CooldownUntil, Stale flag), `channelHealthArgs`/
  `channelHealthResult`, and `recallArgs`/`recallResult`; handler functions
  `handleBudgetStatus()`, `handleChannelHealth()`, `handleRecall()`, and
  `budgetSnapshotFor()` (package main). Handler logic is kept simple: a
  budget snapshot for one or all five channels, health/failure/cooldown per
  channel, and decayed top-k memory recall. `recall` resolves its `project`
  argument via `resolveProjectStrict`, which never falls back to the server's
  own cwd and returns a `channel.ClassifiedError` for an empty or unknown
  project. `budgetStatusSchema`, `channelHealthSchema`, and `recallSchema`
  are `map[string]any` JSON Schema objects passed as `Tool.InputSchema`.
  `mcpTools(a *app)` assembles the three handlers into `[]mcpserver.Tool`,
  unmarshaling raw JSON arguments before each dispatch.
  `cmdMCP(a *app, args []string)` derives a cancellable root context
  (`ctx, cancel := context.WithCancel(...)`, `defer cancel()`), builds
  `d := newConductorDeps(a, ctx)` (rooting the background-task registry on that
  ctx — no daemons), and constructs the server via `mcpserver.New("styx",
  mcpServerVersion, withBackgroundStatus(append(mcpTools(a),
  conductorTools(d)...), d.reg))` — the full tool set is wrapped so every
  object-shaped successful result can carry live background status and a
  distinct loud `background_done` completion notice (see the Piggyback note
  under "Conductor MCP tools"). It
  logs readiness to stderr via `logStatus` (naming every registered tool), and runs
  `srv.Serve(ctx, os.Stdin, protocolOut)` where `protocolOut` is the real
  stdout captured before `os.Stdout` is pointed at `os.Stderr` for the
  server's lifetime — stdout carries the JSON-RPC protocol only, and the
  redirect makes that structural: a stray `fmt.Printf` in any reused
  CLI code path lands on stderr instead of the wire.
  `const mcpServerVersion = "0.1.0"`. See the "MCP server" and "Conductor MCP
  tools" sections below for the value-shape decisions consumers must know.

- `logStatus()` writes `[styx]` status lines to stderr unless `--quiet`;
  final results go to stdout and are never suppressed.

## Channels (internal/channel + adapters)

`channel.Channel` is the provider abstraction: `Name()`, `Send(ctx, Request)`,
`BudgetState(ctx)`. `Request` carries model, optional pass-through reasoning
effort, system, prompt, attachments, `Interactive` (hand the TTY to the
child; no current caller sets it), `WorkingDir`, `Write` (let the channel
edit files / run commands autonomously), and `ExtraRoots []string` (additional repo
roots for cross-repo work: claude, codex, and agy each emit `--add-dir <root>`
per non-empty entry; the process cwd stays `WorkingDir` — ExtraRoots is purely
additive; for codex, `--add-dir` flags sit after the `exec` subcommand). Token
counts in `Response` are `len/4` estimates.

- Channel Sends classify failures into
  `channel.ClassifiedError{Kind: timeout|killed|mem-pressure|429|5xx|other}` so
  the router/budget can label them. The subprocess adapters (claude, codex,
  agy, mlx) share
  `channel.ClassifyExecError`: SIGKILL/SIGTERM detection lives in build-tagged
  `internal/channel/exit_unix.go` / `exit_other.go`
  (`channel.KilledBySignal`); a signal kill after the request context expires
  is a timeout, while the same signal against a live context is an external
  kill (for example jetsam, a user, or a supervisor) and is labeled `killed`.
  On Windows, where POSIX signals are unavailable, a dead context remains the
  timeout signature. Non-signal subprocess failures are classified as `429`
  when captured stderr contains a case-insensitive rate-limit phrase or a
  standalone `429` token; this matcher is best-effort pending capture of real
  provider CLI stderr. agy is headless-only and always passes
  `--dangerously-skip-permissions`.
- `Write` requests grant autonomous file access: claude prepends
  `--dangerously-skip-permissions`; codex runs `exec --sandbox workspace-write`.
  This is what lets an edit-risk dispatch hand work to codex.
- Codex one-shot requests omit `--model` when routing supplies an empty model,
  deferring to the Codex CLI default; when `Request.Effort` is set, the adapter
  passes `-c model_reasoning_effort=<effort>`.
- Claude one-shot requests keep `--model <alias>` when routed to a class alias
  and pass `--effort <effort>` when `Request.Effort` is set.
- `ollama` speaks `/api/chat` at the resolved `[ollama].host`, pings
  `/api/tags`, and auto-launches the Ollama
  app (`open -a Ollama`, then a 20s poll) only on darwin, gated by a stubable
  package `goos` variable. Off-macOS, a down ollama fails fast with a "start it
  manually" `ClassifiedError` instead of waiting 20s; an already-cancelled
  context wins over that message on every platform. Every chat request carries
  the configured `[ollama].keep_alive` value (default `"5m"`), passed into the
  adapter when app wiring constructs it; when the estimated prompt tokens
  (`len(prompt+system)/4`) plus 1024 headroom exceed ollama's 4096-token
  default, `Send` also sets `options.num_ctx` to the estimate plus 2048 so
  large prompts aren't silently truncated.
- `mlx` runs `mlx_lm.generate` via `exec.CommandContext` for every Send. It
  passes the routing model through (defaulting to
  `mlx-community/Qwen2.5-Coder-7B-Instruct-4bit`), sends every user prompt on
  stdin with `--prompt -` so large prompts never hit argv limits, and uses
  `--system-prompt`, `--max-tokens 1024`, and `--verbose false`. Stderr is
  streamed while also being captured for classified failures, so first-use
  Hugging Face download progress is visible during the active progress stage.
  Its stdout parser defensively removes `==========` framing and trailing
  prompt/generation/peak-memory statistics. Interactive and write-capable
  requests are unsupported `other` classified errors; budget state is the
  zero-value unlimited posture used by local channels.
- The local-channel lifecycles are intentionally different: Ollama keeps a
  resident daemon and retains models according to `[ollama].keep_alive`; MLX
  loads the model in a subprocess, generates once, and exits, releasing its
  process and Metal allocations instead of holding idle residency.
- `decorator.go` defines three decorators. `WithProgress` narrates each Send as
  a progress stage and is skipped for interactive sends (a spinner would fight
  the child for the TTY). `WithMemoryGuard` checks the injected
  `func() memguard.Level` for every non-interactive Send: Critical returns a
  `mem-pressure` `ClassifiedError` without calling the adapter, while Warn and
  Normal pass through; interactive handoffs always pass through.
  `WithTimeout` gives non-interactive sends a deadline while leaving
  interactive handoffs unbounded. `defaultChannels` applies the memory guard
  to every registered channel when `[memory] guard = true` (the default),
  between the outer progress decorator and any channel timeout. MLX uses a
  15-minute `WithTimeout`, matching Ollama's local-generation timeout default.
- `gemini` is a registered alias for agy (v0.1 routing-rule compat).

## Memory guard (internal/memguard)

Standalone host memory-pressure probe: `type Level int` (`Normal`, `Warn`,
`Critical`) and `func Current() Level`. Darwin (build-tagged
`memguard_darwin.go`) reads `kern.memorystatus_vm_pressure_level` via
`golang.org/x/sys/unix.SysctlUint32` — pure Go, no cgo, no exec — mapping
1→Normal, 2→Warn, 4→Critical; any sysctl error or unrecognized value fails
open to Normal, since a broken probe must never block dispatch. Non-darwin
(`memguard_other.go`) always reports Normal; there is no equivalent probe for
Linux/Windows yet. No probe thresholds by design — the kernel's own pressure
level is the signal. `channel.WithMemoryGuard` consumes the probe before
non-interactive channel Sends, and the conductor background-task registry
consumes it before promoting queued work. Both retain a `func() memguard.Level`
injection seam for deterministic tests. The routing-level `[memory] guard`
boolean defaults to true when the section is absent; false disables the
channel decorator, while the conductor queue safety gate remains active.

## Routing (internal/router, internal/signals, internal/config/routing.go)

`routing.toml` (`~/.config/styx/`) parses into `config.Routing{Budget, Rules,
Models, Brain, Ollama, Memory, Conductor, Watch, Tiers}`. Most of that file is
settings (budget caps, local models, conductor behavior). The rules, and the
router that evaluates them, now have exactly one consumer: the PR title/body
drafting in `ship` (`cmd/styx/pr_draft.go`). Which CLI a conductor dispatch
goes to is the conductor's decision, steered by `guidance.md`, and never
passes through the router.

Rules match on `verb` + required `signals`; **first match wins**. A rule is
either `use = "channel:model"` with an ordered `fallback` chain, or a parallel
rule (`parallel` + `synthesize_with`; the router still supports it, no seeded
rule uses it). No match defaults to `ollama:qwen2.5-coder:7b`. Rules may also
carry an optional pass-through `effort` string; styx stores it without
validating provider-specific values and the router copies it onto
`Decision.Effort`. Bare channel tokens such as `codex` are valid and mean "let
that CLI choose its current default model." `[models].refresh_interval_hours`
controls the model-refresh staleness threshold and defaults to 24 hours.

The seeded table (`default_routing.go`) carries four rules. `pr.title` and
`pr.body` each seed a `complex` rule using Claude Sonnet with Codex fallback
before the ordinary `mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit` rule
with `ollama:qwen2.5-coder:7b` and then `claude:haiku` in its fallback chain.
Complex goal language, deterministic risk flags, or diffs over 50 files /
2,000 changed lines raise the drafting floor. This is runtime-safe when MLX is
absent: the PR microtask ladder advances to its lazily resolved Ollama
fallback. Bounded microtask callers use `Router.NextAvailableFallback` at the
moment escalation is needed; it filters to the decision's capability-floor
candidates and rechecks both caps and the circuit breaker, so
validation-driven fallback cannot bypass routing safety.

Routing files written by earlier versions carry rules for verbs styx no
longer has (`research`, `debug`, `implement`, `grunt`, `dead-code`, ...).
They still parse and are simply never matched; no migration removes them.

`config.UpgradeRoutingFile` runs on startup (and on `styx upgrade`) and keeps
existing files compatible with the current settings. Every step is idempotent
and preserves visibly customized values:

- `RewriteRoutingGeminiToAgy` — the v0.1 `gemini:*` → `agy:*` rewrite, with a
  shared `routing.v0.1.toml.bak` backup.
- `EnsureAgyModelPin` — upgrades unpinned `agy:default` targets to
  `Gemini 3.1 Pro (High)` (the subscription CLI otherwise reuses the user's
  last interactive model choice), leaving explicit custom agy models alone.
- `RewriteSeededOllamaModel` — rewrites exact old seeded 14b target lines to
  `qwen2.5-coder:7b`, and elements exactly equal to the old 14b target inside
  single-line `fallback = [...]` arrays.
- `EnsurePRDraftRules` — appends either missing PR rule group.
- `RewriteSeededMLXPrimaries` — promotes only the exact prior Ollama-primary
  seeded shapes to the MLX primary, leaving customized targets, fallback
  chains, signals, and spacing untouched.
- `EnsureFableTier`, `EnsureOllamaHost`, `EnsureConductorTaskCap`,
  `EnsureConductorHost`, `EnsureWatchSection` — add settings keys introduced
  after a file was written (described with their settings below).

`signals.Extract` is a pure tagger: `lang:<x>` from the project record,
`trivial` (≤50 chars), `complex` (architecture/refactor/migrate/redesign/
rewrite keywords), and `debug` for debug-verb inputs containing panic/crash/
stack/failing-test vocabulary. Its remaining caller is `prDraftSignals`.

Budget/reliability degradation: if the chosen channel's `UsedPct` (max of
5h/weekly message percentages) ≥ its `cap_pct`, or its failure circuit is open,
the router walks the fallback chain and marks the Decision `Degraded`.
Parallel rules apply the same check to each target. An unavailable slot takes
the first available rule fallback whose channel is not already used by another
slot; substitutions mark the Decision `Degraded` and name the slot and cause in
`Reason`. If no non-colliding fallback is available, the configured target is
kept, but the degraded reason makes that condition visible.
Per-channel caps also carry optional `timeout_minutes` for non-interactive
subprocess sends; unset claude/codex/agy timeouts default to 10 minutes in app
wiring. `Brain` names the local ollama model used for the stall watcher,
thread distillation, and local one-shot dispatches, plus the memory
embedding model and the thread context threshold. `Ollama` configures the
endpoint with `host` and local-model residency with `keep_alive` (default `"5m"` even
when upgraded files have no `[ollama]` section), plus startup warming with
`preload_models` (default `false`). `config.ResolveOllamaHost` is the single
resolution path: a non-empty TOML `host` wins, then `OLLAMA_HOST` (a
scheme-less `host:port` gains `http://`), then the built-in loopback default.
The seeded and idempotently upgraded knob is blank so the environment remains
effective; `config.EnsureOllamaHost` preserves any existing value. App wiring
passes the resolved endpoint and residency string into leaf packages rather
than making them depend on config. `Conductor` configures the frontier-brain
launcher and MCP toolbelt (`host`: claude | codex, default claude, selecting the interactive
conductor CLI; `ship_gate`: handshake | tty | off, default handshake, controlling
ship-risk confirmation for `dispatch(risk=ship)` and `pipeline_run ship`;
`route_gate`: block | audit | off, default block, controlling the host-hook
enforcement of dispatch-over-inline routing — see the `styx hook` section below; and
`max_background_tasks`, the concurrent background-dispatch cap for the task
registry, default 4, seeded in `default_routing.go` and injected into
pre-B1 configs by `config.EnsureConductorTaskCap` — idempotent, respects an
already-customized `max_background_tasks` at any value, and appends a whole
`[conductor]` section when none exists). `config.EnsureConductorHost` likewise
injects `host = "claude"` into existing configs on upgrade, while preserving
any configured host;
`Tiers` maps the tier names the conductor uses to claude CLI model aliases; `fable` maps to `fable`
again (the top tier, callable since mid-2026 after the 2026-06-12 suspension —
`config.EnsureFableTier` migrates suspension-era configs that still pin the seeded
`fable = "opus"`, leaving user-customized mappings alone).

`[watch]` (`config.WatchCap{StallThresholdSeconds, IntervalSeconds,
OllamaEnabled}`) configures live dispatch observability for `styx watch`
(`internal/activity`, see below): `StallThreshold()` returns the idle
duration past which an agent is flagged stalled (default 90s when
`StallThresholdSeconds <= 0`), `Interval()` returns the ollama-watcher poll
cadence (default 15s when `IntervalSeconds <= 0`), and `OllamaEnabled` gates
whether the watcher starts at all. Seeded into new installs by
`default_routing.go` (`stall_threshold_seconds = 90`, `interval_seconds =
15`, `ollama_enabled = true`) and injected into pre-C5 configs by
`config.EnsureWatchSection` — idempotent, appends the whole `[watch]` block
only when no `[watch]` section exists yet, leaving any existing section
(default or user-customized) untouched.

**Capability floor (v2).** `internal/signals/floor.go` defines `Tier`
(`TierLocal < TierHaiku < TierSonnet < TierOpus`), `TierOf(channel, model)`
(hand-curated channel/model → tier map, biased toward inclusion — an unknown
cloud channel is treated as sonnet-class so it's never wrongly excluded), and
`Floor(sigs []string)`, which looks up each signal in a `signalFloor` map kept
beside the signal definitions (currently `complex`, `deep`, and `debug` → `TierSonnet`)
and returns the highest tier any signal requires (`TierLocal` = no floor).
`Router.Route` computes `floor := signals.Floor(req.Signals)` and restricts
fallback-chain degradation to floor-clearing candidates only — a request with
a `complex`/`deep` signal will never degrade down to an ollama/local target,
even under budget pressure. `Decision` carries three additive v2 fields:
`Floor` (the tier keyword string), `TierPlan{Acceptable, Chosen, EscalateTo}`
(the floor-clearing candidates, the one actually chosen within budget, and the
next higher tier to escalate to if all floor-clearing targets are exhausted),
and `BlockedByBudget` — set true, with `Decision` still populated with its
best-effort chosen channel, when every floor-clearing target is over budget or
circuit-open. This replaces the old silent-return-first-degraded-target
behavior on chain exhaustion with a loud refusal signal a caller can check
before dispatching.

## Guidance (internal/guidance)

The text that tells the conductor which channel suits which work. A global
guidance file is seeded at `~/.config/styx/guidance.md` on first call to
`Load()` and is user-editable. User edits are never overwritten, but a file
that is byte-for-byte a previously shipped seed is recognized as unmodified
and replaced with the current `Seed` on load. Recognition is by hash:
`retiredSeedSums` holds the SHA-256 of each of the eight seeds shipped before
the current one (v1 through v8), and `isRetiredSeed` checks a file against it.
The old seed texts themselves are no longer compiled in; the last one is kept
as `testdata/seed_v8.md` so the upgrade path is tested against real shipped
bytes. When `Seed` changes, the hash of the seed being retired is appended.

`Load(projectPath string)` returns the global guidance with an optional
per-repo override appended from `<repo>/styx/guidance.md` if it exists. The
`Seed` constant contains the default shipped guidance: a dispatch-by-default
rule (substantive work — implementation, research, review, large
summarization — goes through `dispatch` rather than the host's built-in
Agent/Task subagents, which burn the interactive session's Claude quota
invisibly to styx's budget ledger; built-ins are reserved for work too small
to brief), a gated-tools section (WebSearch, WebFetch, Task subagents, and
external-fetch Bash/MCP tools are blocked by route-gate design, not a bug —
redirect to dispatch), a research-task mapping (`dispatch cli=agy` or
`cli=codex` for web-flavored or multi-source research with a written brief,
`dispatch cli=claude` for repo-focused investigation), channel best purposes
(codex as primary implementer for well-scoped work, claude for
ambiguous/architectural/refactor work, agy for large-file explains, ollama
for trivial one-shots), model tier guidance, a background dispatch section
(fire independent multi-minute work with `background: true` for an immediate
`task_id` and keep working; never set timers or poll; either dispatch
synchronously when the next step needs the result or call `collect` with
`wait:true` and optional `task_id`/`timeout_s` for a blocking read that
streams heartbeats; heed the distinct `background_done: "DONE: ... — call
collect"` notice on later tool results; same-thread/same-project edit-risk
tasks queue rather than parallelize; `risk=ship` never backgrounds; orphaned
tasks are reported if the mcp session ends), working style conventions (plan
before dispatch, reuse threads, consult memory, check budget, `memory_save`
an explicit durable statement of the user's as kind=user-preference or a
channel lesson as kind=routing-preference — both are folded into guidance at
the next launch — and a 2-line what-worked/what-didn't note as
kind=retrospective at natural session endpoints, which later sessions can
recall), and ship policy (`pipeline_run ship` and the confirmation token
handoff).

## Model Sync (internal/modelsync)

`modelsync` owns model discovery state that keeps routing in the
defer-to-latest form. The package defines a small `Discoverer` interface and
per-channel `Result` records. The shipped discoverers are `CodexDiscoverer`,
which reads the top-level `model` setting from the Codex CLI config for
transparency, and `ClaudeDiscoverer`, which reports the stable class aliases
`opus`, `sonnet`, `haiku`, and `fable`. Discovery output is persisted in an
atomic `models.json` cache with a `refreshed_at` timestamp so callers can skip
refresh work until `[models].refresh_interval_hours` says the cache is stale.
Its migration pass is a surgical, idempotent text rewrite of legacy routing
tokens: `codex:<version>` becomes bare `codex`, and pinned Claude versions such
as `claude:opus-4-7` collapse to their class alias. Interactive entries,
`agy`, and `ollama` routes are left untouched. `Refresh` orchestrates discovery,
migration, cache writes, and global routing-correction memories; each
discoverer is isolated with a short timeout so one failed channel only logs a
warning and the rest of the refresh continues. `styx doctor` runs this refresh
on every invocation and prints the applied routing de-pins as status output;
`loadApp()` runs it only when the cache is stale, covering every app verb,
and re-reads routing only when a migration actually
rewrote the file. Both call sites pass a lazy `correctionStoreOpener` so each
de-pin is recorded as a `routing-preference` memory in the global store; the
store and ollama embedder are opened only on the stale/refresh path, keeping the
common fresh-cache hot path free of any sqlite or embedder setup. Effort remains a separate dispatch-time axis:
`Rule.Effort` flows through `Decision.Effort` into `channel.Request.Effort`,
where codex maps it to `model_reasoning_effort` and claude maps it to
`--effort` without styx validating provider-specific values. agy already
ignores routed model ids and ollama uses explicit local model names that doctor
validates, so neither participates in auto-discovery.

## Agent threads (internal/agent)

Agent threads are the durable conversation layer behind the conductor's
`dispatch`. Adapters encode how styx invokes each CLI. Claude runs in
headless `stream-json` mode with native session resume (`--resume`), verbose
JSON output, and pre-granted permissions.
`ClaudeAdapter.ContextWindow()` defaults to the real 1M-token window that
Opus/Sonnet/Fable run on the API and Max plans, honoring Claude Code's own
`CLAUDE_CODE_DISABLE_1M_CONTEXT=1` opt-out (200k when set); the adapter's
`Window` field still overrides both for tests. `CodexAdapter` is a
resume-capable stream adapter: it drives `codex exec --json` with native
session resume (`codex exec resume <thread_id>`), captures exact per-turn token
usage from `turn.completed` events (never len/4 estimates), and defaults to a
400k-token window (`Window` overrides for tests). Edit-risk turns add
`--sandbox workspace-write` (codex exec is read-only by default); read-risk
turns keep the default. Agy remains a plain adapter with no native
resume/stream support: it runs `agy -p --dangerously-skip-permissions`, adds
`--model <name>` when the routed model is non-empty and not `default`, and
maintains continuity through styx summaries (agy exposes `--continue`/
`--conversation <id>` but never surfaces conversation IDs in `--print` output,
so headless resume stays impossible).

The package defines the shared event shape and parses both Claude's and Codex's
stream protocols. Events carry a `Type` (`EventInit`/`EventText`/`EventTool`/
`EventResult`) plus a `Tool` field set only for `EventTool`. For claude:
`system/init` captures session IDs, assistant text chunks stream intermediate
output, `assistant` messages whose content is a `tool_use` block surface as
`EventTool` (`Tool` = the tool name, e.g. `Bash`/`Read`; `Text` = a best-effort
target pulled from the tool's `input` — command first line, file path, path,
URL, or search pattern, via `claudeToolTarget`/`firstLine`), and final `result`
events carry the answer plus real usage (normal input, cache creation input,
and cache-read input tokens). For codex (`ParseCodexEvent`): `thread.started`
captures the resumable `thread_id`, `item.completed` `agent_message` items
stream assistant text, any other non-empty `item.completed` type (e.g.
`command_execution`, `file_change`, `mcp_tool_call`) surfaces as `EventTool`.
Known command items normalize to `Tool: "Bash"` with the command's first line;
known file changes normalize to `Tool: "Edit"` and take the target from
`item.path`, `item.file_path`, or the first `changes[].path` emitted by
different codex versions. Other item types retain their raw type plus a
best-effort command target. This shared `"<tool>: <target>"` vocabulary makes
board state and MCP await heartbeats name the actual command or file.
`turn.completed` carries exact usage (`input_tokens` +
`cached_input_tokens`, and `output_tokens`) but no text, and `turn.failed`
surfaces an error result. Context size is metered against each adapter's real
context window rather than rough character estimates. Hook and malformed
stream lines are still ignored.

Each project has a JSON thread store under
`~/.config/styx/state/threads/<id>.json`, keyed by the stable project ID rather
than the mutable registry name. Threads are named durable
conversations with a CLI, optional Claude session ID, rolling summary for
non-resume CLIs, last distillation checkpoint, context-token meter, turn count,
and update timestamp. Stores are created lazily and saved with tmp+rename.

`Runner` executes one turn by spawning the adapter's CLI with an optional
timeout and working directory. For stream-capable adapters it scans stdout
line-by-line, emits parsed events to the caller, captures session IDs, and
records real input/output token counts from the final result. Because codex's
`turn.completed` carries usage but no text (the text arrived in a prior
`item.completed`), the runner remembers the last streamed `EventText` and uses
it as the result text when the final event's text is empty. For plain adapters
(agy) it treats full stdout as the result and falls back to len/4 token
estimates until those CLIs expose structured usage. Every successful turn
updates the thread's context meter, turn count, and timestamp in memory; callers
persist the store after lifecycle decisions. `Runner.Board *activity.Board` and
`Runner.Label string` (both optional; `Label == ""` disables recording) let the
streaming loop write every parsed event to the shared liveness board via
`summarize(ev)` — a small switch rendering `EventInit` as "session started",
`EventTool` as `"<tool>: <target>"` (or just the tool name if there's no
target), `EventText` as "thinking", and `EventResult` as "finishing". This call
sits right after the existing `OnEvent` callback in the loop but does not
depend on it: `OnEvent` is nil on background dispatch (the conductor's async
path), so recording liveness in the Runner rather than in callers' `OnEvent`
handlers is what makes both sync and background dispatch observable through
one code path. `testdata/fakeagent` is an
executable stream-json fixture for runner and manager lifecycle tests, including
resume argument assertions and dead-session simulation; its `FAKEAGENT_SLEEP`
knob (seconds) sleeps once, before either protocol block emits, so tests can
hold a dispatch "running" long enough to observe it mid-flight (e.g. the B1
background-dispatch roundtrip in `cmd/styx/mcp_conductor_test.go`).

`Thread` and `ThreadStore` guard against the concurrency B1 background
dispatch introduces: a background task's goroutine can call `Manager.Dispatch`
on a thread while a synchronous `thread_status` call, or a second background
dispatch on a *different* thread of the same project, concurrently reads or
persists the same `*Manager`/`*ThreadStore` (they share one cached instance
per project — see "Conductor MCP tools" `managed`/`managerFor`; the
registry's ordering rules (`conflictLocked`) only serialize same-thread
tasks, so two different-thread dispatches on one project can run at once).
`Thread.mu` guards its own mutable fields (every
read/write outside construction takes it, including a `MarshalJSON` override
so `ThreadStore.Save` never reads a torn thread) and `ThreadStore.mu` guards
the `Threads` map structure (`Get`, `Save`, `StatusLines`).
`ThreadStore.Save` holds `ts.mu` across its entire body — the marshal, the
`os.WriteFile` to its fixed `path+".tmp"`, and the `os.Rename` — so that
concurrent background-dispatch `Save` calls on one project's store serialize
their disk writes instead of interleaving on the same tmp path (which could
corrupt the tmp file or race the final rename). Locks are always released
before an external CLI subprocess call (`Runner.Send`) — never held across
it; the file write in `Save` is a local, millisecond-scale operation, not a
subprocess call, so holding `ts.mu` across it does not violate that rule.

`Manager` owns a project's thread lifecycle. `DispatchSpec` carries an
`ExtraRoots []string` field (absolute repo roots for multi-repo dispatch);
`Manager.Dispatch` renders them via `addDirArgs` into `--add-dir <root>` pairs,
merges them once into the `extra` slice, and passes that same merged slice at
both the first-attempt and crash-recovery `run.Send` sites. `CodexAdapter.
BuildArgs` places the merged `--add-dir` flags (and any caller-supplied extras)
after `exec [resume <id>] --json [--sandbox workspace-write]` and before the
message — the same arg-order rule as the channel layer (the installed Codex CLI
exposes `exec`, `resume`, `--json`, `--sandbox`, `--model`, and `--add-dir`).
`Dispatch` resolves the adapter,
creates the thread on first use, seeds fresh/restarted sessions with a project
role line or last distillation, runs the turn, records real token usage and the
routed model to the budget log under verb `thread`, maintains rolling summaries
for plain adapters, and saves the thread store. Budget-record failures are sent
to the nil-safe `Manager.Logf` hook; the conductor wires it to its
status logger, while callers that omit it retain best-effort behavior.
`Manager.Board *activity.Board`
(nil ok) is threaded into the per-dispatch `Runner` as `Board: m.Board, Label:
BoardLabel(m.ProjectID, name)` so every turn's events land on the shared
liveness board regardless of whether the caller passed an `onEvent` callback.
`BoardLabel(projectID, thread)` (exported) namespaces the board key as
`"<projectID>/<thread>"` so the single board a conductor server
shares across every bound project never cross-attributes two projects' like-named
threads (e.g. both running a `codex` task); renderers strip the `"<projectID>/"`
prefix for display (`activity.Render`). `Dispatch` stamps `start :=
time.Now()` on entry and, immediately after `m.record(...)` and before the
`err != nil` branch, calls `m.Board.Done(label, time.Since(start))` — one
placement that covers both the error and success return paths, so a failed
turn still clears the agent's "in flight" state on the board. A codex thread that predates
native resume (rolling `Summary`, no `SessionID`) seeds that summary into its
first resume-capable turn as a one-time transition. If a resume-capable CLI
reports a dead session, the manager clears the session ID and retries once using
the last distillation as the handoff seed. When a resume-capable thread crosses its
configured context threshold, the manager asks the live session for a structured
handoff using the distill model, writes that distillation to memory when an
embedder/store are configured, clears the session ID, and starts the next turn
fresh. `StatusLines` renders compact thread state for `thread_status`.

## Budget (internal/budget)

Append-only SQLite log at `~/.config/styx/state/usage.db` (`usage` table:
ts/channel/verb/model/tokens/success/error_kind/project/run_id; `cooldown`
table). `Tracker` opens the database with `journal_mode(WAL)` and
`busy_timeout(5000)` so multiple styx processes can append without immediate
`SQLITE_BUSY` failures. It computes `State` per channel: legacy token
percentages plus message counts in rolling 5h (`WindowSession`) and 168h
(`WindowWeek`) windows against limits from routing.toml. `ModelCount(channel,
model, window)` counts per-model rows for tier-aware degradation.
`ShouldCircuitBreak(channel, threshold, window)` counts recent failures; app
routing opens a channel circuit after 3 failures in 10 minutes — the shared
`BreakerThreshold`/`BreakerWindow` consts (used by both `dispatch.go`'s
`budgetSource.Broken` and the read snapshots below).

Two pure read methods expose that same posture without adding state.
`ChannelHealth(channel, threshold, window)` returns a `ChannelHealth` snapshot:
`CircuitOpen`, `FailuresRecent`, per-kind `ErrorKinds` buckets (raw
`error_kind`s folded into the friendly, zero-filled labels
timeout/killed/rate_limit/server/other via `healthKind`), and
`CooldownRemainingSeconds` — the failure count and the kind buckets share one
window cutoff. `RetryAfter(channel)` estimates seconds until a channel regains
capacity: an active cooldown's remaining seconds first, else (via `windowRetry`)
the time until the oldest in-window message ages out under a *hit* message cap,
else 0 (unknown / no limit). `ChannelHealth` backs the `channel_health` MCP
tool.

`Event` carries two attribution fields added in v0.4: `Project` (the resolved
stable project ID, "" if none) and `RunID` (a per-session/per-verb correlation
string, "" if none). Run-ids are minted via `pipeline.NewRunID` — once per
conductor project binding (`conductor-<name>`) and once per registry task
(`task-<id>-<cli>`); `ship` tags PR drafting with its run record's id. Both columns
are added via idempotent `ALTER TABLE` on open, so existing `usage.db` files are
migrated transparently on first access.

The other multi-terminal state surfaces were already hardened before the budget
WAL change: `projects.toml` is written via `config.SaveProjects` tmp+rename,
and the model cache is written via `modelsync.Cache.Save` tmp+rename.

Older `usage.db` files may still carry an `outcomes` table from the removed
dispatch-outcome ledger (`styx learn`, `rate_dispatch`). Nothing creates,
reads, or writes it any more; it is left in place rather than dropped.

## Projects & paths (internal/project, internal/config/projects.go, internal/paths)

`project.CurrentFrom(dir)` walks up to the git root and auto-registers unknown
repos into `~/.config/styx/projects.toml` (stable `id`, slugged name, sniffed
language; the `research_dir`/`debug_dir`/`plans_dir` fields it still writes
are read by nothing since the pipelines that used them were removed).
`config.Project.ID` is
a stable 12-hex-character hash of the absolute project path, produced by
`config.ProjectID(path)`. `LoadProjects` backfills missing IDs for legacy
registry entries, so old `projects.toml` files remain loadable while new
per-project state keys stop depending on mutable project names.

`styx project scan [root] [--depth N]` bulk-discovers repositories by walking
down from `root` (default `~`) to a bounded depth (default 4), pruning
`node_modules`, `vendor`, `.git`, virtualenv, and build-output directories. Once
it finds a git root, it registers that repo and does not descend into it, so
nested or vendored repos are not accidentally imported.

`paths` resolves XDG-style locations: ConfigDir, StateDir, RoutingPath,
GuidancePath, ProjectsPath, ModelsCachePath, UsageDBPath, MemoryDir,
ThreadsDir, and TasksDir. Config and state writes use atomic tmp+rename.

`config.MigrateProjectState` is an idempotent startup and `doctor` migration
that renames legacy name-keyed memory DBs and thread files to stable
ID-keyed paths. It only renames when the old path exists and the
new path does not; if both exist, it leaves the legacy copy in place and warns
rather than deleting user data.

## Target resolution (internal/target)

`target.Resolve(Spec{Alias, Dir, Cwd})` is the single seam every verb and
MCP tool uses to turn a `--project alias` / `--dir path` / cwd into a `Project`.
Precedence is Alias -> Dir -> Cwd; alias resolution is exact-name -> unique
prefix -> existing-path -> error listing candidates. The existing-path step is
existence-gated: only an alias that resolves to a real on-disk path (a directory
via its git root, or a file/subpath under a registered project's tree) matches;
a non-existent alias errors rather than resolving via lexical containment. This
matters for `styx mcp` launched inside a registered project, where a typo'd
relative alias would otherwise silently resolve to the cwd project. It never
silently falls back to the cwd when an explicit target was given and failed.
`cmd/styx` wraps
it as `resolveGlobalTarget(arg)`, combining a verb's positional target with the
global flags.

## Graph (`internal/graph/`)

Keeps per-project **graphify** knowledge graphs fresh. Wraps the external
`graphify` CLI (tree-sitter code knowledge graph; `uv tool install graphifyy`)
— styx never parses code itself. Active iff `graphify` is on PATH; disable
with `STYX_GRAPHIFY=off`. No routing.toml surface.

- **Artifacts:** in-repo `graphify-out/graph.json` (graphify's only output
  location, and where graphify's own Claude Code skill/hook expect it).
- **State:** `~/.config/styx/state/graph/<project-id>/` — `meta.json`
  (schema_version, built_at, git_head; atomic write), `build.log`,
  `build.lock` (O_EXCL; expired after BuildTimeout=10m and reclaimed).
- **Staleness:** HEAD-exact — stale iff meta or artifact missing, or current
  git HEAD != recorded head. No age/commit-count tolerance: `graphify update .`
  is an incremental SHA256-cached pass, so rebuilds are cheap. Empty-ID projects (unregistered plain dirs) are never
  stale.
- **Build:** `graphify update .` in the repo, ctx-bounded, output to
  build.log; this command bootstraps the initial build via pure AST parsing
  (no LLM/API key needed) and runs incremental updates on subsequent calls.
  graph.json must parse with ≥1 node before meta is recorded, so a failed
  build re-triggers on the next check.
- **Entry points:** `styx graphify <target> [--force]` / `styx graphify ls`
  (cmd/styx/graphify.go, synchronous); conductor launch auto-build
  (cmd/styx/launch.go `ensureGraphsFresh`, background goroutine, silent after
  the host owns the TTY — build output goes only to build.log). A build killed
  by session exit leaves stale meta and retries next launch.
  Graph artifacts land in the target repository's working tree (`graphify-out/`);
  users should add this directory to the repo's `.gitignore` or their global git excludes.

## Memory (internal/memory)

Long-term memory is stored in SQLite databases under
`~/.config/styx/state/memory/`: `<id>.db` for per-project memory and
`global.db` for shared cross-project memory. Each store has a `memory` table of
typed items (`decision`, `todo`, `distillation`, `fact`,
`routing-preference`, `user-preference`, or `retrospective`; `brief` remains
a valid kind for rows written by the removed research pipeline) with source
metadata, provenance columns (`project`, `scope`, `confidence`, `last_used_at`),
creation time, and a float32 embedding packed as a little-endian blob.
`routing-preference` and `user-preference` items are what the conductor
saves with `memory_save` and what the launcher folds into guidance;
`retrospective` holds end-of-session notes that are recallable but never
injected. Old memory DBs are migrated additively on open (the schema keeps an
unused `consumed_at` column from the removed digest so existing files need no
rewrite); unset confidence defaults to `1`, while one-off routing preferences enter at
lower confidence and may carry a scope hint such as `reviews`. The store API
supports open, close, insert, and newest-first full scans (`Add`, `All`), plus
`TopByKind(kind, k)`, which ranks same-kind items by the recall decay curve
with similarity fixed at 1 (`confidence * 0.5^(age/90d)`), so the top
preferences are the newest, most confident ones, and `Delete(id)`, which
errors loudly on an unknown id (it backs `styx prefs forget`). `Recall` embeds a query and ranks
items across one or more stores by brute-force cosine similarity weighted by
confidence and recency (`confidence * 0.5^(age/90d)`), so stale or
low-confidence corrections fade at personal scale. The `recall` tool searches
the project's store plus the global store. `Embedder` abstracts text to
float32 vectors; the production `OllamaEmbedder` posts to `/api/embed` with a
30s HTTP client timeout and caller-provided context, carrying
`keep_alive: "30m"` on every request so the embed model isn't evicted between
calls. This is intentionally independent of `[ollama].keep_alive`: the
`nomic-embed-text` model is about 274 MB and keeping it resident protects
recall latency without the multi-GB pressure of chat models. Every `Embed`
call site embeds a single text per user action (recall
query, `memory_save`, distillation, model-sync correction) — no call site
batches, so there is no `EmbedBatch`.

## Ship (cmd/styx/ship.go, cmd/styx/pr_draft.go, internal/execute, internal/prdraft, internal/pipeline)

`styx ship` and the conductor's `pipeline_run ship` publish the current
branch's committed work. `runShip` parses flags (`--base`, `--no-pr`,
`--no-push`, free-form goal), resolves the project, runs `shipPreflight`
(clean tree, a branch that is not the base, commits ahead of it), drafts the
PR unless a skip flag makes the path model-free, and hands off to
`execute.Ship`.

- `internal/execute` is now only publication: `Ship(ctx, ShipOptions)` pushes
  the branch and creates the PR with `gh` (recovering an already-open PR's URL
  when creation reports one exists), applies allowlisted labels best-effort,
  and appends the styx attribution footer to the body. Failures after a
  successful push are surfaced as `MetadataErrors`, not swallowed.
- `internal/prdraft` builds the deterministic PR context packet from git
  facts (`BuildContext` / base-aware variant), validates model prose against
  the diff, and renders the final title/body with truth-rendered test/review
  status and a static fallback.
- `cmd/styx/pr_draft.go` runs the two bounded prose microtasks (`pr.title`,
  `pr.body`) through `internal/microtask`, routed by `internal/router` — the
  only remaining consumer of the routing rules — and records each attempt as
  a usage row.
- `internal/pipeline` is reduced to the run record those packages share:
  `State`/`Stage` (goal, branch, per-stage outcome), `NewState`, and
  `NewRunID` (also used to mint run-ids for conductor dispatch attribution).
  The staged `styx auto` runner, its lock, and `.styx/runs/` persistence are
  gone; `ship` builds a `State` in memory.

## Attribution (internal/attribution)

The single identity styx stamps onto work that lands in git, as three
constants: `Trailer` (the `Co-Authored-By: styx-thetrickster[bot] <…>`
line — the styx GitHub App's bot user, so each commit and the repo home
Contributors sidebar render the styx logo avatar; Insights → Contributors
and the contributors API are author-only and do not count co-authors),
`CommitInstruction` (the sentence
embedded in write-capable agent prompts so agents end every commit with
the trailer), and `PRFooter` (the "Generated with styx" link appended to
PR bodies). Three consumers: `execute.Ship` via `prBody` (PR bodies, default
and caller-supplied), the conductor's `dispatch`/`dispatch_parallel`
via `attributedMessage` (edit/ship-risk messages; read-risk dispatches
and local one-shots pass through untouched), and `conductorGuidance`,
which embeds `CommitInstruction` in the conductor guidance so
commits made directly by the conductor carry the styx trailer.

## Shipgate (internal/shipgate)

Server-side confirmation for ship-risk MCP actions — commit/push/PR — before the MCP server executes them. The gate is isolated from styx business logic (stdlib only) so it holds for any MCP host. Supports three modes: `handshake` (default) relays a single-use token through the brain for user confirmation; `tty` prompts on `/dev/tty` directly, bypassing the brain; `off` allows all actions (scripting). Tokens expire after 10 minutes, the handshake message states that TTL, and tokens are bound to their action — reuse is denied, and a token for one action does not unlock another.

## Route gate — `styx hook` (cmd/styx/hook.go)

Shipgate's sibling for the *routing* decision. The problem: the conductor
(Claude Code) keeps doing substantive/research work **inline** with its own
built-in tools (WebSearch, WebFetch, Task subagents, Bash-curl) instead of
dispatching, silently burning claude quota and forfeiting cross-CLI arbitrage.
The MCP server cannot gate this — it only sees tool calls the host routes to
it, and inline self-handling never crosses the MCP boundary (this is why
`ship`, a styx tool call, *can* be gated but inline research cannot from the
MCP side). The one seam that observes the host's native tools is Claude Code's
hook system, so the Claude launcher installs
`styx hook` as a shell-free exec-form hook (`command` is the styx binary path;
`args` is `["hook", "<event>"]`) scoped to conductor sessions only — the
settings file lives in styx's state dir, never the user's `~/.claude`.

`styx hook <event>` is dispatched **before `loadApp()`** (no SQLite/config load)
so it stays fast on the per-tool-call hot path. It reads Claude Code's hook JSON
from stdin and is **fail-open**: anything not explicitly denied is allowed, so a
hook bug or malformed payload can never brick a session (which always has
`dispatch` as the recorded escape hatch). Two events:

- **`pretooluse`** — denies the crisp "substantive work I'm doing myself"
  markers with a redirect to `dispatch`: `WebSearch`,
  `WebFetch`, `Task`; `Bash` **only** when it shells out to fetch a remote
  http(s) host (curl/wget to non-localhost — a chain like `curl URL | sed`);
  and `mcp__*` tools whose name matches `(web|search|fetch|research|scrape|crawl)`
  (catches `mcp__exa__web_search_exa` while preserving Gmail/Calendar/Drive/
  context7). Emits `{permissionDecision:"deny", permissionDecisionReason:...}`.
- **`posttooluse`** — emits a soft `additionalContext` reminder to prefer
  dispatch for the same high-signal tools. Only reachable in `audit` mode,
  since `block` denies those calls before they run. It records nothing: the
  `inline-activity.jsonl` log it used to append to had no reader and was
  removed (an existing file under the state dir is stale and can be deleted).

Controlled by `[conductor] route_gate` (block | audit | off, default block):
`block` installs both hooks; `audit` installs only the PostToolUse reminder
(never blocks); `off` installs no hooks. Both matchers cover
`WebSearch|WebFetch|Task|Bash|mcp__`. The launcher always writes its
settings file because it also disables Claude Code's built-in attribution;
route-gate mode controls only the hooks object. The launcher's
`buildConductorSettings` is fail-closed on an unrecognized mode — anything but
`audit`/`off` installs the full block gate. The gate flips the model's default
(inline now costs more than dispatch for high-signal cases) but cannot make a
determined `Read`+`curl`+`Grep` chain impossible — the `Bash` matcher narrows
the curl case, and guidance prose covers the fuzzy remainder.
Codex has no equivalent deny hook in this integration: any non-`off` mode
degrades to guidance-only routing, with a one-line `logStatus` notice before
the Codex TUI takes over.

## Launcher (internal/launcher)

The conductor front door opens either Claude Code or Codex with styx attached
as an MCP toolbelt. `Host` (`Name() string`, `ResumeArgs(sessionID) []string`,
`Launch(ctx, Opts) error`) isolates the CLI differences; everything downstream
is portable MCP surface (`internal/mcpserver` + the conductor tools).
`Opts{ProjectPath, StyxBin, Guidance, RouteGate, ExtraRepos, ResumeArgs}` is
everything a host needs. Empty `Bin` on either adapter means its normal
`claude`/`codex` executable on `PATH`.

`ClaudeHost.Launch`:

1. resolves `paths.StateDir()` and `paths.EnsureDir`s it;
2. writes `{"mcpServers": {"styx": {"command": StyxBin, "args": ["mcp"]}}}`
   to `<stateDir>/conductor-mcp.json` via atomic tmp+rename;
3. always writes `<stateDir>/conductor-settings.json` via atomic tmp+rename
   and passes it as `--settings`. The top-level `includeCoAuthoredBy: false`
   disables Claude Code's built-in Claude co-author trailer for this styx-owned
   session; `RouteGate` controls only the routing hooks (`off` omits `hooks`,
   `audit` installs PostToolUse, and block/unknown installs PreToolUse plus
   PostToolUse — see the `styx hook` section). Each command hook uses Claude Code's exec form:
   `command` is the styx binary path and `args` is `["hook", "<event>"]`, with
   no shell or quoting on any platform. Native-Windows shell-form hooks run
   under Git Bash with a PowerShell fallback, whose incompatible quoting rules
   make one portable command string impossible. We deliberately do NOT pass
   `--strict-mcp-config`: the user's other MCP servers stay available and the
   hook's matcher catches MCP web tools by name instead;
4. execs `claude --mcp-config <path> --settings <path> --append-system-prompt <Guidance>`
   (plus `--add-dir <repo>` per `ExtraRepos`, then `ResumeArgs` —
   `--resume <id>` or `--continue`) via
   `exec.CommandContext` with
   `cmd.Dir = ProjectPath` and stdio passed through directly (`cmd.Stdin`,
   `cmd.Stdout`, `cmd.Stderr` = the process's own), so the user drives the
   resulting Claude Code session interactively; the launch call returns only
   when that session exits.

`CodexHost.Launch` performs no file writes. It execs `codex` with
per-invocation `-c` overrides for
`mcp_servers.styx.command=<TOML-string(StyxBin)>`,
`mcp_servers.styx.args=["mcp"]`, and
`developer_instructions=<TOML-string(Guidance)>`, followed by `--add-dir
<repo>` per extra repo. `tomlBasicString` quotes and escapes the guidance so
Codex cannot reinterpret raw prompt text as another TOML type. Resume args are
subcommand-first (`resume --last` or `resume <id>`) before those overrides.
Like Claude, Codex uses `exec.CommandContext`, `cmd.Dir = ProjectPath`, and
direct stdio passthrough, and never mutates the user's host configuration.

**Conductor data flow.** `cmd/styx/launch.go`'s
`launchConductor(a, repos, resumeSession)` is the only caller (reached via
`cmdLaunch(a, repos...)` and `cmdResume(a, sessionID)`): it resolves the focus project
(`target.Resolve` on the
first repo, or `resolveGlobalTarget("")` for bare `styx`, falling back to
the plain cwd when that fails with `ErrNotInGitRepo` and no explicit
target was given), loads
`internal/guidance.Load(project.Path)` for the base system-prompt content,
then assembles the final guidance via the pure `conductorGuidance(base,
focusName, extraNote, prefs, userPrefs string) string`: it appends a "This
session's project" section naming the focus project's registry alias (so the
conductor knows what to pass as `project` on `dispatch`/`thread_status`/
`memory_save`; an empty `project` also resolves to this repo), then a note about any extra repos, then two learned-preference
sections — `## Routing preferences (learned)` from `recallRoutingPrefs()`
and, after it, `## User preferences (learned)` from `recallUserPrefs()` —
each omitted entirely when empty — followed by `## Commit attribution`,
which embeds `attribution.CommitInstruction` in the appended system prompt so
the conductor ends commits with the styx trailer after its built-in Claude
trailer has been disabled in the conductor settings. Both helpers call the shared
`topLearnedPrefs(kind memory.Kind) string`, which opens `global.db` and
renders `Store.TopByKind(ctx, kind, 5)` (confidence × recency ranking, no
embedding involved) as a bullet list. This replaced an earlier
embedding-based `recallRoutingPrefs(a *app)` that built an
`OllamaEmbedder` and called `memory.Recall` with the literal query string
"routing preference" — a similarity search that could cross-match
`user-preference` memory text into the routing section (and vice versa) and
depended on ollama being reachable at launch time. The kind-exact
`TopByKind` switch fixes both: it is exact per-kind (no cross-contamination
between the two sections) and embedder-free, so guidance injection still
works with ollama down; any store-open/read failure is
best-effort, narrated via `logStatus`, and yields `""` rather than blocking
the launch. It resolves the running binary via
`os.Executable()` (so the spawned Claude Code always shells back out to
*this* styx, not a stale `PATH` copy), and calls `ClaudeHost.Launch`. Once
Claude Code is running, it talks back to styx exclusively through the MCP
server it just configured (`styx mcp`, started as a subprocess by Claude
Code itself per the written config — see "MCP server" and "Conductor MCP
tools" below): `budget_status`/`channel_health`/`recall` for budget posture
and memory, `dispatch`/`dispatch_parallel`/`collect`/`thread_status` for
delegating to persistent claude/codex/agy threads or local ollama/MLX
one-shots, and `memory_save`/`pipeline_run` for writing memories and
shipping (gated by `internal/shipgate`). No code path in the launcher itself talks to a
provider API or the MCP protocol — it only shells out to the `claude` CLI
and writes a config file for it to read.

## MCP server (internal/mcpserver + cmd/styx/mcp.go + cmd/styx/mcp_conductor.go)

A transport-only JSON-RPC-over-stdio MCP server (`styx mcp`) exposing nine
tools to the conductor host: `budget_status`, `channel_health`, `recall`,
`dispatch`, `dispatch_parallel`, `thread_status`, `memory_save`,
`pipeline_run`, and `collect`. Pure stdlib, no provider SDK; stdout carries
the protocol, status stays on stderr. `cmd/styx/mcp.go` adapts tool args onto
`internal/budget` and `internal/memory`; `cmd/styx/mcp_conductor.go` owns the
dispatch surface.

**Cancellable root context (no daemons).** `cmdMCP` opens `ctx, cancel :=
context.WithCancel(context.Background())` and `defer cancel()` before doing
anything else, then builds `d := newConductorDeps(a, ctx)` — this is the same
`ctx` `srv.Serve(ctx, os.Stdin, os.Stdout)` runs on. `Serve` blocks until the
host closes stdin (EOF); the deferred `cancel()` then fires, which is what
tears down every background dispatch goroutine spawned off `d.reg` (see
"Background task registry" below) — there is no separate supervisor process,
matching the project's "no daemons" rule. Background work's context is
therefore always this one root, never a per-call context from the tool
invocation that spawned it.

**Startup task-state wiring.** Right after constructing `d`, `cmdMCP` resolves
`paths.TasksDir()`, `paths.EnsureDir`s it, and — narrating any failure via
`logStatus` and continuing without persistence rather than failing startup —
sets `d.reg.dir = dir` so `Spawn`/completion/`Claim` start mirroring task
state to disk. It then calls `adoptOrphanedTaskFiles(dir, 7*24*time.Hour)`
(see "Startup orphan adoption" below) and, when it finds unclaimed files from
a previous `styx mcp` lifetime, feeds them to `d.reg.adoptOrphans(orphans)`
and narrates the count via `logStatus` — a crashed or killed prior process's
in-flight/finished-but-uncollected background tasks resurface as `o1`, `o2`,
… entries in this session's `collect`/status line instead of vanishing
silently. Finally `cmdMCP` builds the full tool set as
`withBackgroundStatus(append(mcpTools(a), conductorTools(d)...), d.reg)`.
Before `srv.Serve`, `cmdMCP` starts `go preloadOllamaModels(a)` only when
`[ollama].preload_models = true` (default `false`). The fire-and-forget,
20s-timeout best-effort call warms `a.routing.Brain.Model` and
`a.routing.Brain.EmbedModel` through `/api/generate` using the configured
`[ollama].keep_alive`, overlapping with the host handshake. Failures are
narrated via `logStatus` (stderr) and never fatal — ollama may simply be down.

**Progress notifications (`_meta.progressToken`).** `Server` carries a
mutex-guarded `enc *json.Encoder` (`s.write(v any) error`, `s.mu`-serialized)
so every stdout write — protocol responses and out-of-band notifications
alike — goes through one lock; `Serve` sets `s.enc` before its read loop and
both former direct `enc.Encode` call sites now call `s.write`. `callTool`
reads `params._meta.progressToken` off the new `callParams.Meta` field; when
present (and not the literal `"null"`), it installs a progress-emitter
closure into the handler's `context.Context` under an unexported
`progressKey{}` before invoking `tool.Handler`. Handlers read it back via
`mcpserver.ProgressFn(ctx) (func(progress float64, message string), bool)` —
the bool is `false` when the client sent no token, so a handler can no-op
without a nil check. Calling the emitter writes a
`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken","progress","message"}}`
line via `s.write`, interleaved with (but never colliding with) the eventual
`tools/call` response — stdout carries JSON-RPC exclusively, so this is the
only channel for mid-call narration; `logStatus` stays on stderr.
`pipeline_run` also emits a progress heartbeat every 60 seconds while `ship`
is running, preventing host no-progress timeouts during a long silent step.
Heartbeats use a mutex-guarded monotonic counter (`progressNotifier`), stop
when the handler returns, and honor call context cancellation.

**Concurrent `tools/call`, cancellation, and the Serial lane.**
`tools/call` requests run concurrently, one goroutine per call, tracked by
request id; `notifications/cancelled` cancels the matching call's context
(this is how a host-side Esc reaches a long-running handler). Cancellation
is cause-tagged (`context.WithCancelCause`): a client cancel uses
`errClientCancelled`, EOF shutdown uses nil. A **client-cancelled call gets
no response** — the host forgot the request id when it cancelled, and
strict hosts (Claude Code) treat a late unknown-id response as a connection
error and drop the transport (this bit us live: a 20-minute `pipeline_run`
answered 4 minutes after its Esc and killed the styx connection). EOF-
cancelled calls still answer best-effort. `initialize` and `tools/list`
answer inline. On EOF the server cancels and drains every in-flight call
before returning. Tools whose handlers are not audited for concurrent use
set `Tool.Serial` and share a single lane (`pipeline_run`)
— a capacity-1 channel, not a mutex, so a queued call (a) narrates
"queued: waiting for the running serial tool to finish" via ProgressFn when
the host asked for progress, (b) honors cancellation while waiting, and
(c) re-checks `ctx.Err()` after acquiring (the select picks randomly when
the lane frees and the ctx fires together) so a cancelled retry never runs
long after the host gave up on it.

**Base tools.**
- `budget_status(channel?)` — per-channel (or all five) 5h and weekly message
  counts, limits, percentages, and cooldown. A read error on one channel
  yields a snapshot flagged `stale: true` rather than failing the call.
- `channel_health(channel?)` — per-channel (or all five) circuit-breaker
  state, recent failure count, error-kind buckets, and remaining cooldown
  seconds, read straight off the usage log (no new state). Backed by
  `budget.Tracker.ChannelHealth`. **`error_kinds` uses friendly, zero-filled
  keys** — `timeout`/`killed`/`rate_limit`/`server`/`other` — mapped from the
  raw stored `429`/`5xx`/etc. labels via `budget.healthKind`; a consumer can
  always index all five keys without a presence check.
- `recall(project, query, k?)` — returns decayed top-k project + global
  memory hits (`memory.Recall`, confidence × recency decay). Degrades loud:
  an unavailable local-Ollama embedder becomes a `channel.ClassifiedError`,
  never an empty result presented as success.

`recall` resolves its `project` argument through `resolveProjectStrict`,
which has no cwd fallback and turns an empty/unknown project into a
`channel.ClassifiedError` rather than a silent default. This differs
deliberately from the conductor tools' `managerFor` (see "Conductor MCP
tools" below): there, an empty `project` resolves to the server's launch-
directory project instead of erroring.

## Conductor MCP tools (cmd/styx/mcp_conductor.go)

The dispatch surface: these tools give the conductor (Claude Code or Codex)
access to the `internal/agent` thread machinery, local one-shot tasks,
memory writes, and `ship`.

- `conductorDeps` (`a *app`, `gate *shipgate.Gate`, `emb memory.Embedder`,
  `reg *taskRegistry` — the background dispatch registry, nil-safe on every
  read path — `board *activity.Board` — one shared liveness board fed by every
  managed `Manager` (`Board: d.board`), so sync and background dispatches alike
  record activity — `mirror func() error` — a debounced disk-mirror
  writer, nil if the state dir couldn't be prepared — a mutex-guarded
  `managers map[string]*managed` cache keyed by project ID, and a
  mutex-guarded `gmem *memory.Store` — lazy handle on the shared `global.db`,
  opened on first use via `globalMem()` and cached for the life of the
  process) is built once per `styx mcp` invocation via
  `newConductorDeps(a, rootCtx)`. The `rootCtx` parameter is `cmdMCP`'s
  cancellable root context (see "MCP server" above); it flows straight into
  `newTaskRegistry(rootCtx, a.routing.Conductor.MaxBackgroundTasks, board)` so
  every background task this server ever spawns is rooted on the server's own
  lifetime, not any single tool call's, and the registry can read each running
  task's last board action for its piggyback line. `newConductorDeps` also
  starts an `activity.Watcher` goroutine off `rootCtx` gated on
  `routing.Watch.OllamaEnabled`, with `Stall` sourced from the existing
  `routing.Watch.StallThreshold()` setting (dies with the server;
  best-effort), and wires
  `d.mirror` via `activity.MirrorThrottle(board, <StateDir>/watch/<projectID>.json,
  2*time.Second)`, keyed by `resolveGlobalTarget("")`'s project ID — the same
  cwd-based resolution `managerFor("")` and a `styx watch` process invoked
  alongside the server both use, so the mirror path always agrees with what
  `styx watch` reads (see the Activity section's disk-mirror write-up for the
  full path-consistency argument). `d.mirrorNow()` narrates (never swallows)
  a write failure via `logStatus` and is called from every dispatch's `runFn`
  closure — background and awaited spawns alike now route through the same
  `taskRegistry`, so both bracket `m.mgr.Dispatch` with `d.mirrorNow()` before
  and after; the mechanical pulse (`conductorDeps.pulse`, see the Activity
  section) covers mid-run freshness, so these brackets are just the
  start/end frames.
  `conductorTools(d)` returns six tools: `dispatch`, `dispatch_parallel`,
  `thread_status`, `memory_save`, `pipeline_run`, and
  `collect`. (The board lives on `conductorDeps`, not the per-project
  `managed` struct, because it must exist at `newConductorDeps` time to
  thread into the registry, which is created before any `managed`; it is
  shared into every Manager.)
- `conductorDeps.managerFor(alias)` lazily binds a project: opens
  `<memDir>/<projectID>.db`
  via `memory.Open`, loads `agent.LoadThreads(projectID)`, wires the
  claude/codex/agy adapters (`agent.NewClaudeAdapter/NewCodexAdapter/
  NewAgyAdapter`), the shared budget tracker, an ollama-backed `Summarize`
  closure for distill-and-restart, and the `[budget.claude].timeout_minutes`
  subprocess timeout (default 10m). Resolution: an **empty alias resolves to
  the server's cwd project** via `resolveGlobalTarget("")` — the launcher
  starts `styx mcp` in the launch directory, so cwd IS the caller's project
  for the conductor, matching `pipeline_run ship`'s own cwd resolution. A
  **named alias resolves strictly**, no fallback, via
  `target.Resolve(target.Spec{Alias: alias})`. Either way, a resolution
  failure is wrapped as `resolve project %q: %w (registered projects: %s)`
  via the `registeredProjectNames()` helper (`config.LoadProjects()` joined
  by name, or `"none"`) — unlike a CLI invocation, an MCP consumer can't
  "pass --dir" or "cd into a repo", so the error lists the registry instead
  of suggesting shell remedies.
- `dispatch(project?, thread?, cli, message, model?, risk, extra_roots?,
  confirm_token?, background?)` — `cli` is one of
  `claude|codex|agy|ollama|mlx`;
  `risk` is `read|edit|ship`. Validation (unknown cli, empty message, invalid
  risk) runs first and returns a plain error. For `risk: ship`, the
  **`internal/shipgate` check runs before project resolution** — a ship-risk
  call against an unbound project still gets gated, never silently resolved
  first. `cli: ollama` is a one-shot call through `a.channels["ollama"]`
  bypassing thread machinery entirely (no project needed); an empty `model`
  defaults to `a.routing.Brain.Model` (falling back to the hardcoded
  `qwen2.5-coder:7b` if that's also empty), so omitting `model` no longer
  hits `ollama 400: model is required`. It records a
  `{Channel: "ollama", Verb: "one-shot"}` event — with the resolved model,
  not the raw request field — on the budget tracker for
  success and failure alike (record errors are narrated via `logStatus`,
  never fail the dispatch), so local one-shots show up in `styx budget`
  like every other channel. Its result gains `model` (the resolved model
  string) and `duration_s` (wall-clock seconds since a `start := time.Now()`
  taken right after arg validation, rounded via
  `math.Round(time.Since(start).Seconds()*10)/10` to one decimal) alongside
  `{cli, text}`. `cli: mlx` follows the same synchronous one-shot accounting
  path through `a.channels["mlx"]`; an empty model resolves to the MLX
  adapter default. Neither local one-shot is accepted by `dispatch_parallel`
  or as a background dispatch.

  Otherwise the call routes through `managerFor` and builds one shared
  `spec := agent.DispatchSpec{Thread, CLI, Model, Message, ExtraRoots,
  ReadOnly}` consumed by both forks below.

- **Awaited by default — spawn + observe.** This is the governing behavior: `background` absent/`false`
  no longer calls `agent.Manager.Dispatch` directly. Instead the handler
  spawns an ordinary `taskRegistry` task — `runFn(bctx, id)` sets
  `ameta.TaskID = id`, brackets `m.mgr.Dispatch(bctx, spec, nil)` with
  `d.mirrorNow()`, and finishes through the shared `d.finishDispatch(bctx,
  ameta, res, derr)`, exactly like the background fork below — via
  `d.reg.Spawn(taskSpec{...}, runFn)`, then observes it with
  `(*conductorDeps).awaitTasks(ctx, []string{id}, notify)` (see "Awaiter"
  below) until it's terminal. Because the spawn goes through the same
  registry as `background: true`, the ordering rules apply uniformly: a
  thread or project-write collision **queues** the new dispatch behind the
  blocker instead of erroring — the old synchronous `Busy` guard is gone;
  queueing replaces it entirely. While the await runs,
  `mcpserver.ProgressFn(ctx)` (when the client sent a progress token)
  streams `awaitTasks`'s board-derived progress line (done count, per-task
  heartbeat, notices for unrelated completions) in place of the removed
  `onEvent` "streaming (N events)" chatter. On completion the claimed task's
  `collectOne` shape returns inline — `{task_id, status: "done", thread,
  cli, text, tokens_in, tokens_out, model, duration_s}`, a superset of the
  old sync result that now always carries `task_id` — or, on a task error,
  `finishDispatch`'s wrapped `dispatch <cli>: %w` string surfaces as the
  tool error. **Cancellation detaches.** If the call's `ctx` is cancelled
  mid-await (host Esc → `notifications/cancelled`, or the server's EOF drain), `awaitTasks` returns
  `{Detached: true}` without claiming anything, and the handler returns
  `{detached: true, task_id, note}` — the task keeps running unclaimed on
  the registry's root context and stays fetchable via `collect`; the work
  itself is never lost, only the in-call observation of it. A nil `d.reg`
  (registry unavailable) is rejected loudly rather than silently falling
  back to a direct `Dispatch` call.
  Usage is recorded inside `Manager.Dispatch` (one `budget.Event` per turn),
  so the handlers do no further bookkeeping: the shared
  `finishDispatch(dispatchMeta, res agent.TurnResult, dispatchErr error)`
  wraps a dispatch error as `dispatch %s: %w` or shapes the success result
  map from a `dispatchMeta{Thread, CLI, Model, Start}` assembled before
  either fork's `Manager.Dispatch` runs. Every task completion (awaited or
  background) goes through it.
- **`background: bool`** — `dispatch` takes an optional `background`
  argument. `true` spawns the same kind of `taskRegistry` task as the
  awaited path above (same `spec`, same `d.reg.Spawn` call) but skips the
  observer entirely, returning `{task_id, thread, cli, status}` immediately
  instead of waiting for the turn to finish; `collect` later
  fetches the result. Spawn-time work runs in this fixed order, deliberately
  front-loaded so failures are synchronous and cheap — nothing here touches
  the (potentially expensive) project/thread resolution that follows:
  1. The same arg validation as the awaited path (unknown cli, empty
     message, invalid risk).
  2. **Ship/ollama rejection**: `risk: ship` background dispatches are
     rejected — the confirm-token handshake is interactive and cannot
     survive a tool call returning immediately — as are `cli: ollama`
     background dispatches, since one-shots are already local and fast
     enough to run synchronously. Both are plain errors naming `"background"`
     / `"ollama"` respectively.
  3. A nil `d.reg` (registry unavailable) is rejected loudly rather than
     silently falling back to a direct dispatch.
  4. **`(*conductorDeps).spawnBudgetCheck(ctx, cli) error`** — refuses the
     spawn when `tracker.ShouldCircuitBreak(ctx, cli, budget.BreakerThreshold,
     budget.BreakerWindow)` reports the channel's circuit open, or when
     `tracker.UsedPct(ctx, cli)` is at or over that channel's `cap_pct`
     (`capPctFor(routing, cli)`, reading `Budget.{Claude,Codex,Agy}.CapPct`;
     ollama never reaches here). A background task that would immediately
     fail on budget/circuit grounds is refused at spawn time instead of
     burning a registry slot only to fail invisibly later.
  5. Only past all four checks does project/thread resolution happen, after
     which (right after `meta := dispatchMeta{...}` and `spec := agent.
     DispatchSpec{...}` are assembled) the background fork's `runFn(bctx,
     id)` closure — `bctx` is the registry's root context, not this call's
     `ctx` — sets `bmeta.Background = true; bmeta.TaskID = id`, brackets
     `m.mgr.Dispatch(bctx, spec, nil)` (no progress callback: this tool
     call's JSON-RPC exchange is long gone by the time it completes) with
     `d.mirrorNow()`, and finishes through the same `d.finishDispatch(bctx,
     bmeta, res, derr)` as the awaited fork. `d.reg.Spawn(taskSpec{...},
     runFn)` registers it and returns immediately with `{task_id, thread,
     cli, status}` (`status` is `"running"` or `"queued"` per the registry's
     cap/ordering rules — see "Background task registry" below).
- `thread_status(project?)` — resolves the project via the same
  `managerFor` and returns `{threads: []string, tasks: []string}`. `threads`
  comes from `agent.Manager.StatusLines()` (name, CLI, turn count,
  context-window percent per thread); `StatusLines()` guarantees a non-nil
  `[]string{}` when a project has no threads, so the JSON shape is always
  `{"threads": []}`, never `{"threads": null}` — MCP consumers can rely on
  the key always being an array. `tasks` is built fresh each call from
  `d.reg.Snapshot()` (not project-scoped — it lists every background task
  this server knows about): one `taskLine(tk)` entry per task that is
  `taskQueued`/`taskRunning` OR terminal-and-unclaimed, so a caller sees
  live and not-yet-collected work without a separate call. Always
  initialized to `[]string{}`, never nil, so `tasks` is likewise always a
  JSON array (`[]`, never `null`) even when nothing is outstanding.
- `memory_save(project?, kind, text, scope?)` — validates `kind` against
  `memory.KindFact/KindDecision/KindTodo` plus the three user/session kinds
  `KindRoutingPreference` ("routing-preference"), `KindUserPreference`
  ("user-preference"), and `KindRetrospective` ("retrospective") (any other
  value errors loudly) and requires non-empty `text`, then embeds via
  `d.emb.Embed`. Routing forks on kind: the three user/session kinds describe
  the user/session, not one repo, so they write through `d.globalMem()` — a
  lazy, mutex-guarded, cached handle on a shared `global.db` under
  `paths.MemoryDir()` (opened once per
  `conductorDeps`, no project resolution needed) — with `Project: ""` and
  `scope` defaulting to `"global"`; the launch-time guidance injection
  reads this same store. All other kinds keep writing through
  `managerFor(project).mem.Add` with `scope` defaulting to `"project"`.
  Every write uses `Source: "conductor"`, `Confidence: 0.9`. Returns
  `{saved, id}`.
- `pipeline_run(pipeline, arg?, confirm_token?)` — `ship` is the only
  pipeline (the tool keeps its name and `pipeline` argument for
  compatibility with existing guidance and transcripts). Any other value is
  rejected **before** the ship gate with an error pointing at `dispatch`, so
  it errors loudly regardless of gate mode. `ship` then runs the same
  `internal/shipgate` handshake as `dispatch` risk=ship, keyed
  `"pipeline:ship"` — a denied gate returns the raw `shipgate.Result` for
  the conductor to relay. Once allowed, the handler calls the shared
  `runShip(ctx, d.a, []string{arg})` helper, publishing the cwd branch's
  committed work through the same validated drafting and publish path as the
  CLI verb (see "Ship"). It passes its per-call ctx, so a host cancel kills
  the drafting and `git`/`gh` subprocesses via `exec.CommandContext` instead
  of leaving them running with the Serial lane held. When the host sent a
  `progressToken`, a `progressNotifier` heartbeat narrates
  "ship: still running" every 60 seconds so a slow publish does not look
  like a hang. The project is the server's **cwd project** via
  `resolveGlobalTarget("")` (the launcher starts `styx mcp` in the project
  dir); the project-scoped tools (`dispatch`, `thread_status`,
  `memory_save`) match this through `managerFor("")`. Returns `{pipeline,
  done: true, pr_url, metadata_errors}` — `pr_url` is empty when no PR
  exists, and `metadata_errors` makes graceful publication degradation
  visible to the caller.
- `collect(task_id?, wait?, timeout_s?)` — the read side of async dispatch,
  backed by the shared `collectOne(reg *taskRegistry, tk bgTask)
  map[string]any` helper. The optional fields are additive; omitting `wait`
  preserves the original cheap read exactly:
  - **Non-waiting with `task_id`**: `d.reg.Get(task_id)` first — an unknown id
    is a loud `fmt.Errorf`, never a silent empty result. Live tasks
    (`taskQueued`/`taskRunning`) return `{task_id, status, elapsed_s}`
    (`elapsed_s` since `Created`, rounded to 0.1s) plus `queued_behind` when
    the task names a specific blocker; nothing is claimed. Terminal tasks
    are **claimed as a side effect of being collected**: `taskDone` returns a
    fresh map seeded with `task_id`/`status: "done"` and every key copied
    from `tk.Result`; `taskError`/`taskOrphaned` return `{task_id, status,
    error, thread, cli}` and likewise claim. Claimed tasks stop appearing in
    the unfiltered surfaces but remain fetchable by id for the process
    lifetime.
  - **Non-waiting without `task_id`**: iterates `d.reg.Snapshot()` once. Live
    tasks are summarized via `taskLine(tk)` into `pending`; every unclaimed
    terminal task is passed through `collectOne` into `results` and claimed.
    Both slices are initialized, so the minimum shape is always
    `{"results": [], "pending": []}`.
  - **`wait: true` with `task_id`**: validates the id, then reuses
    `awaitTasks` to block until that task is terminal while streaming the
    same board-derived MCP heartbeats as an awaited dispatch. Success returns
    the single `collectOne` result inline and claims it. A positive integer
    `timeout_s` bounds only the observation: expiry returns the task's current
    status plus `timed_out: true`; the task remains unclaimed and keeps
    running on the registry root context. Host cancellation returns
    `{detached: true, task_id, note}` with the same keep-running semantics.
  - **`wait: true` without `task_id`**: snapshots the ids of every queued or
    running task once and waits for that fixed set. Tasks spawned concurrently
    after the snapshot are deliberately outside this call. When the snapshot
    contains no live work, `collect` falls through to the ordinary bare sweep,
    returning finished-unclaimed results immediately instead of blocking.
    Successful waits return `{results: [...], pending: []}` and claim every
    awaited task. A timeout/cancel runs the ordinary sweep so work that did
    finish is returned while unfinished work stays in `pending`, then adds
    `timed_out: true` or `detached: true` respectively.
  - Blocking `collect` is not `Serial`: it only uses the registry's guarded
    `Get`/`Snapshot`/`Claim` operations, so it cannot hold the shared Serial
    lane for minutes. Two overlapping waits on the same id may both observe
    and deliver the result before either claims it; duplicate delivery is
    acceptable, while result loss is not.
  - `taskLine(t bgTask)` (`cmd/styx/mcp_tasks.go`) is the one-line renderer
    shared by `collect`'s `pending` list and `thread_status.tasks`:
    `taskRunning` → `"<id> running (<cli>, thread <thread>, <elapsed>)"`;
    `taskQueued` → `"<id> queued <behind X|at cap> (<cli>, thread
    <thread>, <elapsed>)"`; terminal states → `"<id> <state>[ unclaimed]
    (<cli>, thread <thread>)"`.
- `dispatch_parallel` — awaited N-agent fan-out: an array of {cli, message,
  risk, thread?, project?, model?, extra_roots?} specs, each spawned as a
  registry task (read risk runs concurrently; ordering rules queue
  collisions), observed by the same awaiter as `dispatch`. Per-task failures
  (validation, budget, agent error) are per-entry results — the call errors
  only on malformed arguments. Cancellation detaches all spawned tasks.
  read|edit only; ship and ollama stay single-dispatch.
- **Piggyback** — `withBackgroundStatus(tools []mcpserver.Tool, reg
  *taskRegistry) []mcpserver.Tool` (`cmd/styx/mcp_tasks.go`) is the single
  decoration point that keeps background work from being forgotten. It wraps
  the complete `append(mcpTools(a), conductorTools(d)...)` set and, after a
  successful handler call, attaches two deliberately separate fields:
  `liveStatusLine()` supplies routine queued/running summaries under `"bg"`,
  while `doneStatusLine()` supplies unclaimed terminal work under
  `"background_done"` as a loud block such as `DONE: t3 (codex, thread
  windows-impl) — call collect` (error/orphan states are named after the id).
  This dedicated key preserves `pipeline_run`'s existing boolean `"done"`
  result. Running entries are
  enriched with the last board action by matching the project-qualified
  `agent.BoardLabel(Spec.ProjectID, Spec.Thread)`, so the live line carries
  tool plus target rather than only an elapsed clock.

  `setKey` handles both native `map[string]any` results and JSON-object
  structs: structs marshal/unmarshal through a map, retaining the same public
  fields and gaining the sibling status key. Errors, nil/scalars, and bare
  JSON arrays pass through unchanged. The two base tools whose successful
  shape is a bare array (`budget_status` and `channel_health`) therefore
  remain the documented residual gap: adding a sibling `done` key would
  require a breaking wrapper-object change. When neither live nor unclaimed
  terminal work exists no keys are added, so the common response shape stays
  unchanged. The JSON-RPC transport itself is untouched; decoration only
  augments object-shaped handler results and never emits directly to stdout.

### Background task registry (cmd/styx/mcp_tasks.go)

`taskRegistry` is the in-memory, mutex-guarded heart of async dispatch:
it owns every background task of one `styx mcp` process and enforces the cap
and ordering rules that keep background work from racing a project's own
stateful sessions. It covers the registry itself (cap, ordering,
collect/claim), the state-file mirror (`writeTaskFile`), and startup orphan
adoption. `cmdMCP` constructs it on the server's cancellable root context,
registers `r.dir`, and calls `adoptOrphanedTaskFiles`/`adoptOrphans` before
serving (see "MCP server" above); `dispatch` spawns into it and `collect` is
the read side that surfaces `Get`/`Claim` results to the caller.

- **States** — `taskQueued` ("queued"), `taskRunning` ("running"),
  `taskDone` ("done"), `taskError` ("error"), `taskOrphaned` ("orphaned").
  Queued/running are "live"; done/error/orphaned are terminal and stay
  visible in `Snapshot` and `doneStatusLine` until claimed.
- **Monotonic ids** — `newTaskRegistry(rootCtx, limit)` builds an empty
  registry; `Spawn` assigns ids `t1`, `t2`, … in a mutex-guarded `r.seq`
  counter, monotonic within one server lifetime. Orphans adopted from a
  prior (crashed or exited) `styx mcp` lifetime get `o1`, `o2`, … ids instead
  (assigned by adoption order, not `r.seq`) — see the mirror/orphan-adoption
  paragraph below. `Spawn` returns `(id, state)` immediately — `state` is
  `taskRunning` if the task started inline or `taskQueued` if
  capacity/ordering deferred it.
- **Global concurrency cap** — `limit` (defaulting to 4 if `<= 0`), sourced
  from `[conductor] max_background_tasks` (`internal/config/routing.go`
  `Conductor.MaxBackgroundTasks`, default 4, seeded by
  `EnsureConductorTaskCap`). `startEligibleLocked` counts running tasks and
  promotes queued tasks in creation order while `running < limit` and no
  ordering rule blocks them.
- **Memory-pressure gate** — the registry stores an injected
  `func() memguard.Level` (default `memguard.Current`). Before
  `startEligibleLocked` promotes any queued task, Critical pressure stops the
  pass and leaves every task in the existing `queued` state; it emits one
  `logStatus` line for the whole continuous stall episode, not one per task or
  recheck. A later `Spawn` or running-task completion calls
  `startEligibleLocked` again, so a recovered Normal level drains eligible
  work without a timer or new task state.
- **Ordering rules** — both enforced by `conflictLocked`, checked in
  creation order against every currently-running task:
  1. **Per-thread serialization**: a task on the same `(ProjectID, Thread)`
     as a running task never runs concurrently with it — session resume is
     stateful, so two turns on one thread would corrupt each other's state.
  2. **Per-project write queue**: an edit-risk task (`Spec.Risk != "read"`)
     waits for any running edit-risk task on the same `ProjectID`; read-risk
     tasks run freely in parallel with each other and with edit-risk tasks
     on other threads. A queued task's `QueuedBehind` field names the
     blocking task id, or `""` when it is waiting on capacity alone (all
     slots full, no specific blocker).
- **Root-context lifetime (no daemons)** — every task's `run` goroutine
  (`go r.execute(t)`, spawned from `startEligibleLocked`) is invoked with
  `r.rootCtx`, the context passed into `newTaskRegistry` at server startup —
  never a per-call context from the tool invocation that spawned it. This
  means background tasks survive the `dispatch` tool call returning (the
  whole point of async dispatch) but are canceled the instant the `styx mcp`
  process's root context ends; there is no separate daemon or supervisor
  process, matching the project's "no daemons" rule.
- **Claim semantics** — a finished task (done/error/orphaned) stays
  unclaimed until `Claim(id)` sets `Claimed = true`; `doneStatusLine` lists
  only unclaimed terminal tasks as a distinct `DONE: ... — call collect`
  notice, so once the caller has read a result it stops resurfacing on every
  object-shaped tool response. `run` errors are never swallowed: a failed
  task's `Err` carries `err.Error()`, surfaced through `Get`, `Snapshot`,
  `collectOne`, and the error-labelled done notice.
- **No sync bypass — every dispatch goes through the registry.** The
  `Busy(projectID, thread, risk)` guard that used to let a *synchronous*
  `dispatch` call check for a colliding live background task and error
  loudly (`thread %q is busy with background task %s`) is gone: since `dispatch`
  awaits by default via `Spawn` + `awaitTasks` (see "Conductor MCP tools"
  above), a thread or project-write collision now hits the same
  `conflictLocked` ordering rules a `background: true` collision always
  did, and **queues** rather than erroring. There is no longer a
  synchronous caller that bypasses the registry to check.
- **Nil-safety** — `Get`, `Claim`, `Snapshot`, `liveStatusLine`, and
  `doneStatusLine` are all safe to call on a nil `*taskRegistry`
  (zero-value+false / no-op / nil slice / `""` respectively), so callers
  don't need a separate "is async enabled" check.
- **State-file mirror (crash honesty, never resumption)** —
  `persistLocked` mirrors task state to `r.dir` via `writeTaskFile` on every
  `Spawn`/completion/`Claim` when `r.dir != ""` (`""` in most unit tests, so
  persistence is skipped there). `writeTaskFile` writes
  `<dir>/<run-id>.json` atomically (tmp + rename under `os.Rename`) and is
  best-effort: a marshal/write/rename failure is narrated via `logStatus`
  and never fails the task — the in-memory task is always authoritative
  during a live process. Results themselves are never persisted to disk,
  only status metadata; a finished-but-uncollected task surviving a crash is
  a reported loss, not something to resume.
- **Startup orphan adoption** — `adoptOrphanedTaskFiles(dir, maxClaimedAge)`
  scans `dir` once at `styx mcp` startup (from `cmdMCP`, using
  `paths.TasksDir()`). Every UNCLAIMED file, regardless of the state it
  recorded (`queued`/`running`/`done`/`error`/already-`orphaned`), is a loss:
  the process that owned it is gone and its result — if any — lived only in
  that process's memory. Each such file is flipped to `taskOrphaned` on disk
  (best-effort tmp+rename, narrated via `logStatus` on failure — the orphan
  is still returned in-memory even if the on-disk flip can't be persisted,
  so the next scan simply retries the flip) and returned to the caller.
  `(*taskRegistry).adoptOrphans(files)` inserts the returned orphans into a
  fresh registry as `o1`, `o2`, … entries so `collect` and the
  status-line piggyback report them; an orphan's `Err` explains the loss
  (`"lost when styx mcp exited (state was ...); no result — re-dispatch if
  still needed"`) so the caller knows to re-run the work, never that it will
  silently resume. An unclaimed orphan file keeps resurfacing on every scan
  until something calls `Claim` on it; claiming re-persists the file so it
  stops. Claimed files whose `Finished` timestamp is older than
  `maxClaimedAge` (7 days) are pruned (`os.Remove`) during
  the same scan — claimed files are never orphans, only prune candidates.

**Awaiter (`cmd/styx/mcp_await.go`).** Awaited dispatches and blocking
`collect(wait:true)` calls share one observer: `awaitTasks` checks the
registry every second until every fixed awaited id is terminal, streaming one
compact progress line per change (per-task heartbeats from the activity board
in Render vocabulary — ▸ / ⚠ / ✓ — plus ✗ for an awaited task that finished
in `taskError` or `taskOrphaned`, one-time "tN done — collect" notices for
unrelated completions, and the ollama watcher note when present) through the
call's MCP progress emitter. Terminal awaited tasks are claimed and returned
inline. Context cancellation (host Esc → notifications/cancelled, server EOF
drain, or a blocking collect's private timeout context) detaches: nothing is
claimed by the observer and the tasks keep running as collectible background
work; the collect handler distinguishes timeout from host cancellation using
the still-live parent context.

## Activity (internal/activity)

- **Activity** (`internal/activity/`): live dispatch-observability board —
  per-agent heartbeat, stall detection, ollama watcher, and the cross-process
  disk mirror behind `styx watch`.

`Board` is the in-process, thread-safe (single `sync.Mutex`) liveness
substrate every later surface (TUI renderer, ollama watcher, disk mirror)
reads from. It holds only strings and timestamps — never `agent.Event` — so
`internal/activity` imports nothing from `internal/agent`; the dependency
runs one way, agent → activity. `NewBoard()` starts empty on the wall clock
(`SetClock` overrides it for tests). `Record(label, summary)` stamps a
one-line activity string for an agent label, marking it live and appending to
a per-agent ring buffer capped at `recentCap` (20) entries. Each in-memory
`recentEvent` stores both `At` and `Summary`, enabling deterministic idle/rate
signals while keeping the watcher's prompt small. `Recent(label)` derives a
plain `[]string` view (used by tests), while `RecentEvents(label)` returns a
copied timestamped view in oldest-first order. `Done(label, elapsed)` marks an
agent finished with its total elapsed time. `Snapshot()` returns an
`[]AgentState` (`Label`, `Last`, `LastAt`, `Done`, `Elapsed`, `Recent`) in
first-seen order and carries the timestamped events internally for
classification. The disk `mirrorFile` schema is unchanged: richer recent
events never leave memory, preserving old/new `styx watch` compatibility.
Labels are opaque keys: the
`agent.Manager` writes project-namespaced ones (`agent.BoardLabel` →
`"<projectID>/<thread>"`) so the single board shared across projects never
collides; `activity.Render` strips the `"<projectID>/"` prefix (via
`displayLabel`) so `styx watch` shows the bare thread name. `SetWatcherNote`/
`WatcherNote` hold the ollama watcher's latest health read as a single
string. **Wiring:** the conductor owns one `Board`, injected into every
`agent.Manager` (`Manager.Board`) so every turn records liveness; it exposes
the board through the piggyback bg line, awaited-dispatch progress, the disk
mirror, and its own watcher goroutine (see "Conductor MCP tools").

**Ollama watcher** (`Watcher`): a best-effort background goroutine that
periodically checks cross-agent activity and writes health observations back
to the board via `SetWatcherNote`. `Watcher{BaseURL, Model, KeepAlive, Board,
Interval, Stall}` configures the endpoint, chat model, construction-time
`[ollama].keep_alive`, target board, poll cadence (0
defaults to 15s), and mechanical idle threshold (0 defaults to
`DefaultStall`). The conductor wires `Stall` from the
`[watch].stall_threshold_seconds` setting. `Run(ctx)` polls until context
cancellation; poll errors are deliberately swallowed so a down ollama cannot
spam or crash the session.

Before any HTTP call, `classify` computes deterministic `signalSet` values per
live agent from the timestamped ring: trailing identical-action count,
trailing low-variety run (how far back the stream stays within two distinct
summaries — catches A,B,A,B ping-pong loops a strict identical run never
sees), distinct recent summaries, distinct file targets, idle duration, and
events per minute. Only an identical run of at least `loopRun` (4), a
low-variety run of at least `alternateRun` (8), or idle beyond
`Stall` is suspicious enough to reach ollama. Healthy cycles — including
changing edits/tests around one file and short edit-test alternations — skip
the model entirely and clear any
stale watcher alarm. For suspicious agents, `pollOnce` sends only the flagged
subset with timestamps, tool/target summaries, and all mechanical signals.
The system prompt explicitly treats repeated work on one file as normal and
defines a loop as the same action (or same two actions alternating) with no
state change. Ollama must return one
JSON object per line with `agent`, `healthy|watch|stuck`, and a short `reason`;
only `watch`/`stuck` lines render into the board note. A response with no
usable JSON verdict, an unreachable endpoint, or another transport/parse
failure leaves the previous note untouched. This gate, structured prompt,
verdict parser, and graceful degradation are covered by pure classification
tests plus `httptest` watcher tests.

**Disk mirror + `styx watch` (`mirror.go`, `cmd/styx/watch.go`):** a
throttled on-disk copy of the board so a *second, separate* `styx` process
can render the same live activity without sharing memory with the session
that's dispatching. `WriteMirror(path, states, note)` marshals a
`[]AgentState` + note to JSON and writes it atomically (tmp file + rename) so
a concurrent reader never observes a partial write. `ReadMirror(path)`
reverses this; when `path` doesn't exist it wraps `os.ReadFile`'s error with
`%w`, so callers detect absence with `errors.Is(err, fs.ErrNotExist)` (never a
bespoke sentinel). `MirrorThrottle(b *Board, path string, min time.Duration)`
returns a debounced writer closure: the first call always writes (leading
edge), later calls within `min` of the last write are no-ops, and every write
failure is returned to the caller — a mirror write is a best-effort side
channel, so it is narrated (`logStatus`), never fails the dispatch it rides
along with.

Mirror files live at `~/.config/styx/state/watch/<projectID>.json`
(`paths.StateDir()/watch/`, created with `paths.EnsureDir`), throttled to
roughly one write per 2s. **Path-consistency is the whole design constraint:**
the writer (the `styx mcp` conductor) and the reader (a `styx watch` process
in another terminal) must independently compute the same path, with no
message passed between them. `newConductorDeps` resolves the project once
via `resolveGlobalTarget("")` — the server's launch directory, which the
launcher sets to the focus repo — and keys the mirror on its ID.

`cmdWatch` (`cmd/styx/watch.go`) matches that through a small helper,
`watchProjectID(args []string)`: a non-empty first positional arg resolves
through `target.Resolve(target.Spec{Alias: args[0]})`, so `styx watch
otherRepo` agrees with a `styx otherRepo` session launched from *any*
directory; with no args it falls back to the same `resolveGlobalTarget("")`
cwd resolution as the conductor. `watchMirrorPath(args)` joins that ID onto
`paths.StateDir()/watch/<id>.json`. Both branches are covered by
`TestWatchProjectIDMatchesAliasResolution` /
`TestWatchProjectIDNoArgsMatchesCwdResolution` in `cmd/styx/watch_test.go`.

The conductor writes the mirror from every `dispatch` task's `runFn` closure —
awaited and background spawns alike route through the registry, and
each brackets its `Dispatch` call with explicit `d.mirrorNow()` calls before
and after. A mechanical pulse goroutine
in the conductor (`conductorDeps.pulse`, 1s tick) refreshes the throttled
mirror whenever any agent or task is live and writes one unthrottled final
frame on the live→idle transition — `styx watch` is live mid-run for
background and awaited dispatches alike, with no ollama dependency.
`cmdWatch` is a read-only loop:
resolve the project via `watchMirrorPath(args)`, `ReadMirror` it, clear the
screen, render via `activity.Render(states, note, stall, time.Now())`, sleep
~1s, repeat; a missing mirror (`errors.Is(err, fs.ErrNotExist)`) prints `(no
live activity …)` and returns nil rather than erroring. `stall` comes from
`watchStallThreshold()`, a pure `config.LoadRouting()` TOML parse (no
`loadApp()`/sqlite wiring) that returns `routing.Watch.StallThreshold()`, so
a cross-process `styx watch` flags stalls at the same configured threshold
as the conductor's watcher instead of always using
`activity.DefaultStall` (90s); a missing or unparsable routing.toml falls
back to `activity.DefaultStall` silently, since `watch` is a read-only viewer
that must keep working without a config. Because `cmdWatch` never calls
`loadApp()` (no routing/budget/sqlite wiring beyond that one pure TOML
parse), `watch` is registered in `cmd/styx/dispatch.go`'s pre-`loadApp`
switch.

**Mirror cleanup on session end:** the conductor removes its mirror file when
it stops, so a later `styx watch` shows the `(no live activity …)` nudge
instead of replaying the last session's final frame. `conductorDeps` carries
`mirrorPath` alongside `mirror`, and `cmdMCP` (`cmd/styx/mcp.go`) calls
`d.removeMirror()` right after `srv.Serve(...)` returns, before propagating
its error — so the file is gone whether the server exits cleanly or the host
closes stdin. `fs.ErrNotExist` is ignored; any other error is narrated via
`logStatus`.

## Updates (internal/update)

- **Update checks** (`internal/update/`): launch-time checks read only
  `$STYX_UPDATE_CACHE_DIR/latest.json` (or the platform user cache's
  `styx/latest.json`) and notify on stderr only when stdin, stdout, and stderr
  are all TTYs. `--quiet`, `STYX_NO_UPDATE_CHECK`, `DO_NOT_TRACK=1`, and
  development builds suppress notices. A stale or missing 24-hour cache starts
  a fully detached `styx update --check-only` child with null stdio and a
  recursion-guard environment variable; the child fetches the GitHub release
  CDN's `latest.json` with a two-second timeout. Atomic cache replacement is
  serialized by a non-blocking advisory `latest.lock`, with freshness checked
  again after lock acquisition. Scoop and WinGet path detection resolves
  executable symlinks before deciding that the package manager owns updates.
- **Self-update**: `SelfUpdate` rejects development builds (`-dev`/`dev-`
  strings, VCS pseudo-versions, and `+dirty` stamps — source builds are never
  nagged or replaced) and package-manager-owned builds, then asks
  `go-selfupdate` for the newest `ishaanbatra/styx` GitHub
  release and replaces the resolved executable only after the selected archive
  matches `checksums.txt`. `cmd/styx/update.go` gives explicit updates a
  five-minute context and the hidden cache-refresh child a two-second context.

## Progress (internal/progress)

TTY-aware narrator: animated braille spinner on a terminal, plain lines
otherwise, no-op when quiet. One `Tracker` per invocation; `Stage` lifecycle
is Done/Fail/Info, opening a stage implicitly closes the previous one. All
lines prefixed `[styx]` on stderr.

## On-disk layout

```
~/.config/styx/routing.toml                 caps, local models, conductor settings,
                                             PR-drafting rules (user-edited)
~/.config/styx/guidance.md                  conductor guidance (user-edited)
~/.config/styx/models.json                  model discovery cache timestamp + results
~/.config/styx/projects.toml                project registry (auto-managed)
~/.config/styx/state/usage.db               sqlite usage log (WAL + busy_timeout)
~/.config/styx/state/memory/<id>.db         per-project memory sqlite
~/.config/styx/state/memory/global.db       shared cross-project memory
~/.config/styx/state/threads/<id>.json      agent-thread state
~/.config/styx/state/tasks/<run-id>.json    background-task state mirrors (crash honesty)
~/.config/styx/state/watch/<id>.json        live dispatch-board mirror (removed on exit)
~/.config/styx/state/conductor-settings.json  Claude Code settings for conductor sessions
<project>/styx/guidance.md                  optional per-repo guidance override
<project>/graphify-out/                     knowledge-graph artifacts (when graphify is installed)
```

State left behind by removed features is not cleaned up automatically and
can be deleted: `state/intel/`, `state/audit/`, `state/inline-activity.jsonl`,
`<project>/.styx/runs/`, `<project>/.claude/context.md`, and the
`<project>/styx/{research,debug,plans,dead-code,map-impact,cross-repo}`
report directories.

## Testing conventions

Table-driven tests with `t.Run`; `httptest` fakes for ollama; channel/router
tests use in-memory stubs (`BudgetSource`, fake channels); `testdata/` holds
shared fixtures (`routing/`, and `fakeagent`, a scriptable stand-in for the
`claude`/`codex` CLIs). `make test` = `go test ./...`.

`e2e/` (build tag `e2e`, run via `make e2e`) is the regression net: it builds
`./bin/styx`, then drives a real `styx mcp` subprocess over stdio JSON-RPC
exactly as a conductor would — `initialize`, `tools/list`, `tools/call` for
`budget_status`/`dispatch`/`thread_status`/`collect` — with `testdata/fakeagent`
installed as both `claude` and `codex` on an isolated `PATH`, and `HOME`/
`XDG_CONFIG_HOME` pointed at a fresh `t.TempDir()` so no real config or
subscription quota is touched. The launch project is a throwaway git repo
created per test run. `startServer(t, extraEnv...)` is variadic so tests can
layer extra env (e.g. `FAKEAGENT_SLEEP=2`) onto the subprocess without
touching existing callers. `TestBackgroundDispatchRoundtrip` exercises the
full background-dispatch stack over the same real JSON-RPC subprocess: a
`dispatch` call with `background:true` returns an immediate `{task_id,
status:"running"}` handle; a subsequent `thread_status` call's `bg` piggyback
line names the live task; polling `collect({task_id})` observes the task
transition to `status:"done"` with the fakeagent's text once its
`FAKEAGENT_SLEEP` elapses; and a final `collect({})` shows nothing pending
and no `bg` line once the result is claimed. This is hermetic by default: no
Docker (a plain subprocess + fake-CLIs-on-PATH gives the same isolation for a
single-binary CLI without the image/build overhead), no network beyond a
possibly-absent local ollama, and no real AI-CLI calls. `TestLiveSmoke` is
skipped unless `STYX_E2E_LIVE=1`, in which case it runs `styx doctor` and a
live ollama one-shot dispatch through the configured local model — meant to
be run manually and rarely, since it consumes real quota/local resources.
