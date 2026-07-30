---
owns:
  - "cmd/styx/**"
  - "internal/**"
  - "testdata/**"
  - "eval/**"
  - "e2e/**"
last_verified: 2026-07-30 # styx chat verb (cmd/styx/chat.go over internal/chat): TUI frontend, /switch, flagged /rc relay, [chat] config
---

# Styx Architecture

As-built architecture of the styx CLI. This doc is the authority on every file
matched by the `owns:` globs above — read the relevant section before editing
those files, and update it (plus `last_verified`) in the same commit as any
code change that alters behavior described here.

## System overview

Styx is a Go CLI that routes dev work between five AI channels — claude
(Anthropic CLI), codex (OpenAI CLI), agy (Google Antigravity CLI), ollama
(local HTTP), and MLX (local `mlx_lm.generate` subprocess) — using a
hand-curated rules table with budget-aware fallback.

```
argv ──► cmd/styx/main.go (global flags: --quiet --verbose --project --dir --host)
              │ bare `styx` launches the conductor (`styx repl` for the
              │ classic REPL); otherwise ensureFirstRun():
              │ first-run onboard/seed ~/.config/styx/routing.toml,
              │ then unchanged v0.1→v0.2 upgrade checks
              ▼
        cmd/styx/dispatch.go
              │ no-app verbs (help, doctor, project, route, budget, check, runs, execute…)
              │ app verbs → loadApp(): routing.toml + budget.Tracker + router + channels
              ▼
        internal/router.Route(verb, signals) ──► Decision{channel, model, fallback…}
              │                                       ▲
              │                          internal/signals.Extract (pure tagger)
              ▼
        internal/channel (decorated: WithProgress → WithMemoryGuard → WithTimeout/raw)
              ├── channel/claude   exec `claude -p` / interactive
              ├── channel/codex    exec `codex exec`
              ├── channel/agy      exec `agy -p --dangerously-skip-permissions [--model <name>]`
              ├── channel/mlx      exec `mlx_lm.generate` (load → generate → exit)
              └── channel/ollama   configured HTTP endpoint (resident daemon; auto-launches the app)
```

Every send is recorded in the budget DB; routing degrades down each rule's
fallback chain when a channel is over its message caps.

## cmd/styx — verbs and app wiring

One file per verb (`research.go`, `debug.go`, `dead_code.go`, `map_impact.go`, `cross_repo.go`, `plan.go`, `build.go`, `review.go`,
`auto.go`, `ship.go`, `grunt.go`, `intel.go`, `budget.go`, `check.go`, `doctor.go`,
`learn.go`, `repl.go`, `launch.go`, `runs.go`, …).
Shared pieces:

- `main.go` — `parseGlobalFlags` strips `--quiet`/`--verbose` plus
  `--project <alias>` / `--dir <path>` / `--host claude|codex`;
  help and version aliases dispatch before `ensureFirstRun`, so informational
  queries never create or migrate user configuration;
  `ensureFirstRun` seeds config; bare
  `styx` constructs the app and calls `cmdLaunch(a)`, handing off to the
  configured conductor host (see "Launcher" below) — `styx repl` is the only way
  to reach the classic v0.2 REPL loop now; errors exit 1 with a `styx:`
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
  progress decorator for orchestration verbs that narrate themselves, leaving
  memory-guard and timeout protection in place. `resolveGlobalTarget(arg)` combines a verb's
  positional target with global `--project` / `--dir` flags and routes every
  project-scoped verb through `internal/target.Resolve`; this replaces the old
  `resolveTarget` / `resolveProjectArg` split and removes the silent cwd
  fallback for failed explicit targets. `seedMessageLimits` applies
  routing.toml message caps (with built-in fallbacks) to the budget tracker.
  The verb switch has explicit `chat` (→ `cmdChat`, the host-sticky chat
  surface over `internal/chat`), `repl` (→ `cmdREPL`, the classic v0.2 loop),
  `launch` (→ `cmdLaunch`), and `resume` (→ `cmdResume`, first positional arg
  as the optional session ID) cases. When no verb matches and every positional
  token resolves to a registered project (`allReposResolve`), the dispatcher
  now launches the conductor bound to those repos (first becomes the focus,
  via `cmdLaunch`) rather than opening the REPL; otherwise the tokens are
  treated as a one-shot utterance (`styx "fix the flaky test"` is an
  utterance, not an error) handled by `cmdBrainTurn`. `mcp` and standalone
  `ship` are also app verbs (need the full `app{router, tracker}` from
  `loadApp()`) and are dispatched in the second switch alongside `auto`,
  `research`, etc.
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
  exactly like `newREPLSession`'s seed
  resolution (first repo by alias, or `resolveGlobalTarget("")` for bare
  `styx` so cwd still works). Uniquely among verbs, bare `styx` outside any
  git repository does not error: `resolveLaunchTarget` catches
  `project.ErrNotInGitRepo` (implicit-cwd case only — explicit repo args and
  `--project`/`--dir` stay strict) and launches in the plain directory,
  synthesizing an unregistered `Project{Name: base(cwd), Path: cwd}` and
  narrating via `logStatus`; project-scoped MCP tools then require a
  registered repo per-call. Resolves any extra repos — passed to the
  launcher as `Opts.ExtraRepos` (rendered as `--add-dir` flags on either host)
  and folded into the guidance as a note telling the brain to
  also pass them as the MCP `dispatch` tool's `extra_roots` so dispatched
  agent threads get the same access → fire background graph builds for stale bound repos
  (`ensureGraphsFresh`, see Graph section) → loads `internal/guidance.Load(project.Path)`,
  appends `recallRoutingPrefs(a)` output when non-empty, resolves the running
  `styx` binary via `os.Executable()`, selects a host using global `--host` >
  `[conductor] host` > `claude` precedence, rejects unknown values with the
  supported host list, narrates Codex's guidance-only route-gate degradation,
  and calls that host's `Launch(ctx, launcher.Opts{...})`.
  `recallRoutingPrefs(a *app) string` opens the global memory store + ollama
  embedder exactly as `newREPLSession` does (`repl.go`), calls
  `memory.Recall(ctx, emb, "routing preference", 5, glob)`, and joins hit text
  with `"\n- "`. It is a pure enhancement: any failure (store open, recall) is
  narrated via `logStatus` and yields `""` rather than blocking the launch.
- `default_routing.go` — the seeded `routing.toml` content (`defaultRoutingTOML`).
  Its `[ollama]` block leaves `host` blank so `OLLAMA_HOST` and then the
  built-in loopback endpoint remain the runtime defaults, sets chat/brain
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
- `grunt.go` — `cmdOneShot` serves grunt/think/explain/summarize/critique;
  `sendWithFallback` records each attempt in the budget DB with a classified
  error kind, then resolves the next fallback lazily through
  `Router.NextAvailableFallback` so every hop rechecks budget caps and the
  circuit breaker. A failed budget write is narrated without changing the
  channel result.
- `doctor.go` — `cmdDoctor` runs model refresh/de-pin migration, preflights
  local CLIs against the brain capability cards, reports whether each CLI runs
  with native resume or styx-maintained continuity, checks distinct configured
  Claude tier aliases with a cheap one-shot call, detects the optional
  `mlx_lm.generate` binary on PATH without making absence unhealthy, and
  verifies that Ollama has both the brain model (`qwen2.5-coder:7b` by default)
  and embedding model pulled. `--fix` pulls missing Ollama models; MLX cache
  inspection and model pre-download are explicitly deferred.
- `learn.go` — `cmdLearn(a *app, args []string) error`, the `styx learn`
  verb surface (second-tier switch, right after `intel`). Flags:
  `--scorecard` (renders `internal/learn.Build(rows, 30).Render()` over
  `a.tracker.OutcomesSince` for the trailing `scorecardWindow` = 30 days, no
  memory store touched), `--list` (renders `KindRoutingPreference` +
  `KindUserPreference` items via `memory.Store.TopByKind`, with id/source/
  date/confidence so entries are addressable), `--forget <id>` (hard-deletes
  via `memory.Store.Delete` — the reversibility guarantee), and bare
  `styx learn`/`--dry-run` which route to `runLearn`, a deliberate
  not-implemented stub (`"styx learn digest not implemented yet — use
  --scorecard, --list, or --forget"`) until the digest lands. `--list` and
  `--forget` share `openGlobalMemory()`, which opens (creating if needed)
  `~/.config/styx/state/memory/global.db` — the same global store the
  launcher's `recallRoutingPrefs` reads for guidance injection. Unknown
  flags and a missing/non-numeric `--forget` id error immediately, naming
  the bad flag/id.
- `chat.go` — `cmdChat(a, args...)`, the `styx chat` terminal frontend over
  `internal/chat` (all engine behavior lives in the library; this file only
  renders). Resolves its project like the launch path — explicit alias, then
  cwd, then (like the conductor) a plain non-git directory, whose thread
  store keys by a path slug (`chatStoreKey`; registered projects use their
  ID). Host precedence: `[chat] host` → `[conductor] host` → claude. Prints
  the welcome dashboard (chat command card) on a TTY, then a
  `chat›` loop: styx commands `/switch <host>` (state carried via summary),
  `/handoff` (forced), `/budget` (reuses `cmdBudget`), `/threads`
  (host/session/context line), `/rc` (gated on `[chat] rc_enabled`;
  promotes via `chat.RCRelay`, re-checks the threshold after the phone
  drove), `/quit`. Host slash handling per the mapping-table design:
  `hostOnlyCommands` maps interactive-only builtins to actionable notices
  (`/compact` maps to styx's own handoff — the empty-notice sentinel,
  test-pinned); unknown slash commands pass through as prompt text (custom
  commands work headlessly, verified). Every turn streams via
  `printChatEvent` (text + `· tool: target` lines; the result line prints
  nothing — both hosts already streamed the final text), then narrates
  `TurnResult.Denials` and runs the invisible threshold handoff with its
  one-line notice. Ctrl-C cancels the in-flight action, not the chat
  (`runInterruptible`).
- `repl.go` — the conversational frontend and session core, now reached via
  `styx repl` rather than bare `styx`. `cmdREPL` runs the persistent loop with
  `/status`, `/budget`, `/threads`, `/watch`, `/why`,
  `/audit`, `/repos`, `/focus`, and `/quit`; `cmdBrainTurn` runs a single utterance and exits. Each turn
  recalls project/global memory, asks the local brain for an action, then
  replies, dispatches to persistent agent threads, runs a wired pipeline,
  performs an interactive handoff, or stores explicit memory. If the brain is
  unavailable, the session asks the user for a manual thread choice instead of
  failing closed. It also resolves brain tier names through `[tiers]` and
  degrades hot fable usage to opus via `budget.Tracker.ModelCount`.
  `defaultModel` fills a dispatch the brain left unpinned per thread: claude
  gets `sonnet`, ollama/mlx their local defaults, and codex/agy get no model
  at all (their CLIs run their own defaults) — a claude tier the brain
  hallucinated onto them ("codex·sonnet") is dropped rather than passed to a
  CLI that would exit on it. `threadLabel` renders narration/audit tags
  without a trailing `·` when the model is the CLI's own default. Each
  session also opens a per-project audit log and `/audit` tails the last 20
  records. Session cleanup stores a best-effort distillation back to project
  memory and closes open stores/logs.
  Dispatch observability (Task 8): the session holds a `board *activity.Board`
  wired into every bound `Manager` (`Board: s.board`) so every agent turn —
  sync or background — records liveness. `/watch` renders
  `activity.Render(board.Snapshot(), board.WatcherNote(), watchStall(), now)`.
  On construction the session starts an `activity.Watcher` goroutine (off a
  session-lifetime `ctx`/`cancel`, cancelled in cleanup) gated on
  `routing.Watch.OllamaEnabled`, summarizing cross-agent liveness into the
  board note. `runDispatches` streams a single dispatch inline as before, but
  the parallel fan-out (>1 dispatch, board present) runs "quiet" — `printEvent`
  suppressed — under an inline `activity.LiveRenderer` so a TTY's in-place
  repaint never collides with streamed text; each agent's final `res.Text` is
  printed after `LiveRenderer.Stop()`. `runOneDispatch` gained a `quiet` param
  and returns that final text (empty when streaming inline). Watch config
  helpers (`watchModel`/`watchInterval`/`watchStall`) read pre-extracted
  routing fields with defaults so test sessions (no routing) fall back to
  `activity.DefaultStall`/15s.
  Disk mirror (Task 9): the session also holds `mirror func() error`, built in
  `newREPLSession` via `activity.MirrorThrottle(s.board,
  <StateDir>/watch/<seed.ID>.json, 2*time.Second)` — keyed by `seed.ID`, the
  project resolved from cwd at session construction, not the mutable
  `s.focus` (see the Activity section for why that's the path-consistency
  guarantee `styx watch` relies on). `mirrorNow()` calls it and narrates any
  write error via `logStatus`; it's called from `printEvent` (every streamed
  event) and, during the quiet parallel span where `printEvent` never fires,
  from a dedicated one-second `startMirrorTicker` goroutine bracketing the
  `LiveRenderer` span in `runDispatches`.
- `mcp.go` — MCP tool handlers, JSON schemas, tool assembly, and the `styx mcp`
  command entry point. Defines `routeArgs` (Task, Verb, Signals, Project),
  `routeResult` (Channel, Model, Effort, FallbackChain, Reasoning, Budget,
  Degraded, plus v2 additive `ClassifiedSignals`, `Floor`, `TierPlan`,
  `BlockedByBudget`, `RetryAfterS`), `budgetStatusArgs` (Channel),
  `recordUsageArgs` (Channel, Messages, TokensIn, TokensOut, Verb, Model,
  Success, Project, RunID), `recordResult` (Recorded, Budget), `budgetSnapshot`
  (Channel, SessionCount/Limit, WeeklyCount/Limit, percentages, CooldownUntil,
  Stale flag), `channelHealthArgs`/`channelHealthResult`, `getIntelArgs`/
  `refreshIntelArgs`/`intelResult`, and `recallArgs`/`recallResult`; handler
  functions `handleRoute()`, `handleBudgetStatus()`, `handleRecordUsage()`,
  `handleChannelHealth()`, `handleGetIntel()`, `handleRefreshIntel()`,
  `handleRecall()`, and `budgetSnapshotFor()` (package main). Handler logic is
  kept simple: route decision + snapshot for one task, budget snapshot for one
  or all five channels, record usage rows (Messages>1 appends N rows with
  token totals on the first), channel health/failure/cooldown per channel,
  intel read/rebuild per project, and decayed top-k memory recall. Project-
  scoped tools (`get_intel`, `refresh_intel`, `recall`) resolve their
  `project` argument via `resolveProjectStrict`, which never falls back to the
  server's own cwd and returns a `channel.ClassifiedError` for an empty or
  unknown project. `routeSchema`, `budgetStatusSchema`, `recordUsageSchema`,
  `channelHealthSchema`, `getIntelSchema`, `refreshIntelSchema`, and
  `recallSchema` are `map[string]any` JSON Schema objects passed as
  `Tool.InputSchema`. `mcpTools(a *app)` assembles all seven handlers into
  `[]mcpserver.Tool`, unmarshaling raw JSON arguments before each dispatch.
  `cmdMCP(a *app, args []string)` derives a cancellable root context
  (`ctx, cancel := context.WithCancel(...)`, `defer cancel()`), builds
  `d := newConductorDeps(a, ctx)` (rooting the background-task registry on that
  ctx — no daemons), and constructs the server via `mcpserver.New("styx",
  mcpServerVersion, withBackgroundStatus(append(mcpTools(a),
  conductorTools(d)...), d.reg))` — the full tool set is wrapped so every
  object-shaped successful result can carry live background status and a
  distinct loud `background_done` completion notice (see the Piggyback note
  under "Conductor MCP tools"). It
  logs readiness to stderr via `logStatus` (naming all fourteen tools), and runs
  `srv.Serve(ctx, os.Stdin, protocolOut)` where `protocolOut` is the real
  stdout captured before `os.Stdout` is pointed at `os.Stderr` for the
  server's lifetime — stdout carries the JSON-RPC protocol only, and the
  redirect makes that structural: a stray `fmt.Printf` in any reused
  REPL/CLI code path (a pipeline's "✓ Brief saved" line was being parsed by
  the host as protocol frames) lands on stderr instead of the wire. `const mcpServerVersion = "0.1.0"`. See the "MCP
  server" and "Conductor MCP tools" sections below for the
  route-v2 field shapes and value-shape decisions consumers must know.

### Multi-project session

A REPL session can be bound to more than one repo at a time. `replSession.bound` is
a map from stable project ID to a per-repo slot (agent `Manager`, memory store,
thread store) created on first reference by `bind(p)` — a lazy memoized helper
that initialises only what is needed for that repo. `s.focus` is a pointer into
`bound` naming the current primary repo; `proj()`, `mgr()`, and `mem()` are
accessors that delegate to the focus slot. One session-global embedder, budget
tracker, brain, run-id, and audit logger are shared across every bound repo.

**Per-dispatch repo routing.** When the brain emits a dispatch with a non-empty
`Dispatch.Project` field, the REPL resolves that name via `internal/target`,
lazily binds the resulting repo, and dispatches on that repo's `Manager` instead
of the focus repo's. Any `Dispatch.ExtraRoots` are forwarded through
`DispatchSpec.ExtraRoots` and rendered as `--add-dir` flags by the agent layer
(see `## Agent threads` and `## Channels`). An unresolvable name is wrapped in
`errUnresolvedRepo` and routed through `askUserRoute` — the same escalation path
as a brain `ErrNeedUser` — so the session surfaces the problem rather than
silently falling back to the focus repo.

**Cross-repo recall.** `Recall` spans every bound repo's memory store plus the
global store, so a fact learned while working in one repo surfaces when the focus
is elsewhere. Memory writes target the focus repo's store, tagged with its
project ID.

**Project-tagged audit.** A single audit logger is shared for the whole session;
each record carries a `Project` field (the stable project ID of the repo
actually touched) so one session audit stream can span repos and `/audit` can
render the per-record project tag.

**Slash commands.** `/repos` lists all bound repos, marking the current focus.
`/focus <name>` resolves the given name, lazily binds it if needed, and flips
`s.focus` to that repo. `/status` and `/threads` iterate all bound repos.

**Launch binding.** `styx <repo...>` with every token resolving to a registered
project opens the REPL bound to those repos (first becomes focus); see the
dispatch.go bullet above. Naming a repo mid-conversation binds it lazily without
restarting the session.

- `logStatus()` writes `[styx]` status lines to stderr unless `--quiet`;
  final results go to stdout and are never suppressed.

## Channels (internal/channel + adapters)

`channel.Channel` is the provider abstraction: `Name()`, `Send(ctx, Request)`,
`BudgetState(ctx)`. `Request` carries model, optional pass-through reasoning
effort, system, prompt, attachments, `Interactive` (hand the TTY to the child —
build verb), `WorkingDir`, `Write` (let the channel edit files / run commands
autonomously — the `implement` verb), and `ExtraRoots []string` (additional repo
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
  This is what lets the router send `implement` work to codex.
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
Models, Brain, Ollama, Memory, Conductor, Watch, Tiers}`. Rules match on `verb` + required `signals`; **first match
wins**. A rule is either `use = "channel:model"` with an ordered `fallback`
chain, or a parallel rule (`parallel` + `synthesize_with`, used by `review`).
No match defaults to `ollama:qwen2.5-coder:7b`. Rules may also carry an
optional pass-through `effort` string; styx stores it without validating
provider-specific values and the router copies it onto `Decision.Effort`.
Bare channel tokens such as `codex` are valid and mean "let that CLI choose its
current default model." `[models].refresh_interval_hours` controls the
model-refresh staleness threshold and defaults to 24 hours. The seeded
`default_routing.go` table de-pins Claude and Codex versions, with
`research.critic` showing `effort = "high"` as the pass-through example. Every
seeded Ollama primary and fallback target uses `qwen2.5-coder:7b`; the routing
upgrade rewrites exact old seeded 14b target lines and, within single-line
`fallback = [...]` arrays, elements exactly equal to the old 14b target (so a
line already rewritten by another upgrade — e.g. the agy pin — still sheds its
stale 14b fallback), preserving visibly customized values, and reports the
shared `routing.v0.1.toml.bak` backup. Agy is
deliberately different: its seeded rules pin `Gemini 3.1 Pro (High)` because
the subscription CLI otherwise reuses the user's last interactive model choice.

The `implement` verb routes autonomous plan application: codex is primary
(well-scoped execution), claude is the fallback, and the `complex` signal
(architecture/refactor/migrate/redesign/rewrite) keeps the work on claude.
`config.UpgradeRoutingFile` injects these rules into pre-v0.3 configs
(`EnsureImplementRules`) on next run, alongside the v0.2 gemini→agy rewrite.

The three ultraFerdDebug roles have dedicated rules: `debug.sweep` routes to
`agy:Gemini 3.1 Pro (High)` with only `claude:sonnet` as fallback,
`debug.review.codex` routes to Codex with high effort, and
`debug.review.claude` routes to Claude Sonnet. `EnsureDebugRules` injects only
missing rules into existing configs and preserves customized role targets.
`EnsureAgyModelPin` upgrades unpinned `agy:default` routing targets while
leaving explicit custom agy models alone; both first-run and `styx upgrade`
surface whether that migration changed the routing file.

The `dead-code` verb routes to `agy:Gemini 3.1 Pro (High)` with
`claude:sonnet` then `codex` fallbacks. `EnsureDeadCodeRule` appends that rule
to existing routing files only when absent, preserving a user's custom rule;
the startup and explicit-upgrade paths report the injection separately.

The `map-impact` verb uses the identical seeded agy pin and fallback chain.
`EnsureMapImpactRule` appends it to existing routing files when missing while
preserving any custom rule, and both startup and explicit upgrade report that
migration separately.

The `cross-repo` verb uses that same seeded agy pin and fallback chain.
`EnsureCrossRepoRule` appends it to existing routing files when missing while
preserving any custom rule; startup and `styx upgrade` report this migration
separately.

The `pr.title` and `pr.body` verbs seed a `complex` rule using Claude Sonnet
with Codex fallback before the ordinary
`mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit` rule with
`ollama:qwen2.5-coder:7b` and then `claude:haiku` in its fallback chain.
Complex goal language, deterministic risk flags, or diffs over 50 files /
2,000 changed lines raise the drafting floor. Both seeded `grunt` rules use
the same MLX primary with an Ollama 7B fallback. This is runtime-safe when MLX
is absent: `sendWithFallback` advances on any `Send` error for grunt and
re-resolves each hop against live budget and circuit state, while the PR
microtask ladder advances to its lazily resolved Ollama fallback.
`EnsurePRDraftRules` independently appends either missing rule group and
preserves customized routes. `RewriteSeededMLXPrimaries` promotes only the
four exact prior Ollama-primary seeded shapes, removes their obsolete burn-in
comments, and leaves customized targets, fallback chains, signals, and spacing
untouched. Bounded microtask callers use `Router.NextAvailableFallback` at the
moment escalation is needed; it filters to the decision's capability-floor
candidates and rechecks both caps and the circuit breaker, so
validation-driven fallback cannot bypass routing safety.

`signals.Extract` is a pure tagger: `lang:<x>` from the project record,
`trivial` (≤50 chars), `complex` (architecture/refactor/migrate/redesign/
rewrite keywords), and `debug` for debug-verb inputs containing panic/crash/
stack/failing-test vocabulary. `styx route --explain` prints the full trace via
`Router.Explain`.

Budget/reliability degradation: if the chosen channel's `UsedPct` (max of
5h/weekly message percentages) ≥ its `cap_pct`, or its failure circuit is open,
the router walks the fallback chain and marks the Decision `Degraded`.
Parallel rules apply the same check to each target. An unavailable slot takes
the first available rule fallback whose channel is not already used by another
slot; substitutions mark the Decision `Degraded` and name the slot and cause in
`Reason`. If no non-colliding fallback is available, the configured target is
kept, but the degraded reason makes that condition visible to review narration.
Per-channel caps also carry optional time-limit keys, split by consumer so
one key never silently means two things: `timeout_minutes` bounds CLI-verb
channel sends (`defaultChannels`; unset still defaults to 10 minutes), while
`turn_timeout_minutes` and `stall_minutes` bound agent turns (REPL +
conductor dispatch), resolved by `cmd/styx/agent_limits.go` with the
wrong-kill-avoiding defaults described in "Agent threads":
`turn_timeout_minutes` is a generous wall-clock *backstop* (default 120m for
claude/codex, 30m for agy) and `stall_minutes` (default 15m) is the
no-output kill for streaming CLIs — liveness, not the clock, is the primary
hang detector. Configs written before the split keep working:
`agent_limits.go` falls back to `timeout_minutes` for the turn backstop when
`turn_timeout_minutes` is unset. All three keys are documented (commented
out) in the seeded routing.toml's `[budget]` section
(`cmd/styx/default_routing.go`), and `EnsureTurnLimitDocs`
(`internal/config/upgrade.go`) injects the same comment block into existing
configs' `[budget]` sections on upgrade — a user's routing.toml is the only
user-facing documentation of these knobs. `Brain` configures the planned local ollama routing brain and memory
embedding model. `Ollama` configures chat/brain model residency with
`host` and chat/brain model residency with `keep_alive` (default `"5m"` even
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
ship-risk confirmation for `dispatch(risk=ship)` and `pipeline_run auto|ship`;
`route_gate`: block | audit | off, default block, controlling the host-hook
enforcement of dispatch-over-inline routing — see the `styx hook` section below; and
`max_background_tasks`, the concurrent background-dispatch cap for the task
registry, default 4, seeded in `default_routing.go` and injected into
pre-B1 configs by `config.EnsureConductorTaskCap` — idempotent, respects an
already-customized `max_background_tasks` at any value, and appends a whole
`[conductor]` section when none exists). `config.EnsureConductorHost` likewise
injects `host = "claude"` into existing configs on upgrade, while preserving
any configured host;
`Tiers` maps brain tier names to claude CLI model aliases; `fable` maps to `fable`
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
before dispatching. `Router.Explain` prints `floor: <tier>` (when not
`local`) and a `blocked: ...` line when `BlockedByBudget`.

## Guidance (internal/guidance)

Data-driven routing guidance replacing the v0.2 brain's compiled-in preamble.
A global guidance file is seeded at `~/.config/styx/guidance.md` on first call
to `Load()` and is user-editable. User edits are never overwritten, but a file
whose content exactly matches a previous seed version (the retained `seedV1`
through `seedV7` constants — `seedV3` is the pre-async-dispatch seed, shipped
2026-07-07, kept verbatim from the live `Seed` at the moment background
dispatch/collect/rate_dispatch were added; `seedV4` is the pre-route-gate seed,
kept verbatim from before the "## Gated tools" section; `seedV5` is the
route-gate-era seed, kept verbatim from before the learning-loop nudges;
`seedV6` is the learning-loop seed from before blocking collect and loud
completion notices; and `seedV7` is the pre-ship-pathway seed from before
the "## Shipping commits / PRs" section and the `pipeline_run ship` token
line in "## Ship policy")
is recognized as unmodified and transparently upgraded to the current `Seed`
on load. `Load(projectPath string)` returns the global guidance with an
optional per-repo override appended from `<repo>/styx/guidance.md` if it
exists. The `Seed` constant contains the default shipped guidance: a
dispatch-by-default rule (substantive work — implementation, research,
review, large summarization — goes through `dispatch`/`pipeline_run` rather
than the host's built-in Agent/Task subagents, which burn the interactive
session's Claude quota invisibly to styx's budget ledger; built-ins are
reserved for work too small to brief), a gated-tools section (WebSearch,
WebFetch, Task subagents, and external-fetch Bash/MCP tools are blocked by
route-gate design, not a bug — redirect to dispatch/pipeline_run), a
research-task mapping (`pipeline_run research` for brief-producing research,
`dispatch cli=claude` for repo-focused investigation, agy when very large),
channel best purposes (codex as primary implementer for well-scoped work,
claude for ambiguous/architectural/refactor work, agy for large-file explains,
ollama for trivial one-shots), model tier guidance, a background dispatch
section (fire independent multi-minute work with `background: true` for an
immediate `task_id` and keep working; never set timers or poll; either dispatch
synchronously when the next step needs the result or call `collect` with
`wait:true` and optional `task_id`/`timeout_s` for a blocking read that streams
heartbeats; heed the distinct `background_done: "DONE: ... — call collect"`
notice on later tool results; same-thread/same-project edit-risk tasks queue
rather than parallelize; `risk=ship` never backgrounds; background turns run
detached and survive server restarts — only never-started work is reported
orphaned), a rating-outcomes section (call
`rate_dispatch` with a thread/task id and one-line note on notably good or bad
outcomes, feeding styx's learning loop), working style conventions (plan
before dispatch, reuse threads, consult memory, check budget, and — new in
the learning-loop task — two explicit save nudges: memory_save an explicit
durable statement of the user's ("remember I prefer X") as kind=user-
preference immediately, no digest needed; and memory_save a 2-line what-
worked/what-didn't retrospective as kind=retrospective at natural session
endpoints, which is digest fuel for `styx learn` and is never injected into
guidance directly), and ship policy (confirmation token handoff).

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
`loadApp()` runs it only when the cache is stale, covering verbs, one-shot
turns, and the REPL, and re-reads routing only when a migration actually
rewrote the file. Both call sites pass a lazy `correctionStoreOpener` so each
de-pin is recorded as a `routing-preference` memory in the global store; the
store and ollama embedder are opened only on the stale/refresh path, keeping the
common fresh-cache hot path free of any sqlite or embedder setup. Effort remains a separate dispatch-time axis:
`Rule.Effort` flows through `Decision.Effort` into `channel.Request.Effort`,
where codex maps it to `model_reasoning_effort` and claude maps it to
`--effort` without styx validating provider-specific values. agy already
ignores routed model ids and ollama uses explicit local model names that doctor
validates, so neither participates in auto-discovery.

## Brain (internal/brain)

The REPL brain emits schema-constrained `Action` JSON from a small, fast,
non-reasoning local ollama instruct model (default `qwen2.5-coder:7b`; reasoning
models such as qwen3 are deliberately avoided — they add many seconds per turn).
`BuildPrompt`'s preamble is an example-led routing spec tuned for a small local model: it
defines each action, draws the high-confusion boundaries explicitly (pipeline
verbs are reserved for the five exact styx operations and never general code
work; well-scoped implementation from a clear plan/spec is `dispatch:codex` (codex is the primary implementer), while ambiguous/architectural/refactor work, debugging with repo context, plan/design critique, and "explain what X does" are `dispatch:claude`; `research` is for answers that
live *outside* the repo; `review` is the current diff/changes vs a PR/design;
`debug` is reserved for a repository-wide cited diagnosis and is forced to
read risk;
status questions are `reply`; "remember/note" facts are `remember`, not an
acknowledging `reply`; size routes large-file explains to `agy`), and carries
~40 few-shot examples (including codex-implementation, reply/review/intel/auto/debug, handoff, and `parallel_dispatch` anchors) that empirically
matter more than prose rules for steering a 3B. This preamble previously scored **96% on `TestRoutingAccuracy`** (up from 84.8%) on the original 99-utterance set under the prior code-work->claude policy. Adopting codex-as-implementer (2026-06-15) reworked the preamble/cards AND the labelled set: `testdata/brain/utterances.json` was expanded to **190 utterances** (well-scoped implementation fixtures relabelled to `codex`, plus new fixtures for how the user actually prompts -- exa/websearch/deep `research`, superpowers handoff-vs-plan -- and previously-untested `escalate` and internal-vs-external "find out" boundaries). On the expanded set the pre-rework prompt scored 80% (it routes the new/relabelled `codex` cases to claude by the old policy); the reworked-but-untuned preamble scored 83.7% (159/190). Re-tuning it with **few-shot example anchors only** (no model/dataset/code/label change, no new prose rules) brought the shipped preamble to **91% (173/190) on `TestRoutingAccuracy`**, stable across two runs with an identical 17-miss set. The re-tune was driven by the byte-faithful promptfoo harness in `eval/promptfoo/` (see its `README.md`/`RESULTS.md`), which reproduces the Go gate's request shape and match logic exactly and predicted the gate's miss set byte-for-byte -- but the Go test stays canonical. Residual misses are dominated by the codex/claude implementation frontier and a handful of documented-hard/contentious cases (the `cosine()` structured-output limit, the 2 `escalate` exemplars, compound terminal-intent, and label disputes); the 3B has a hard "example budget" where anchoring one bucket destabilizes another, so further accuracy needs a bigger brain or more fixtures, not more rules. Acting on that, the default brain was upgraded `llama3.2:3b` → `qwen2.5-coder:7b` (2026-06-16) and the set extended to **192** (adding 2 explicit-`ship` fixtures; 8 now carry a `want_risk` label). On the 7b, the shipped preamble (`v15`) scores **routing 178/192 (93%), risk-emission 6/8 (75%), folded gate 176/192 (92%)** on `TestRoutingAccuracy`, reproduced byte-for-byte by the promptfoo harness; adding the per-dispatch risk prose was routing-neutral (the no-risk `v14` baseline scored 177/192) while lifting risk emission from 2/8 to 6/8. Residual misses are the codex/claude implementation frontier, pipeline-`review`/`research` keyword leakage, and a few `reply`-vs-`claude` label disputes (is-this-sound / blast-radius); the 2 risk misses are `read`-class "explain … end to end" cases where the model omits `risk` and falls back to the safe `edit` default.
Task-level actions are structural decisions: direct reply, single or parallel
agent dispatch, pipeline invocation, interactive handoff, memory write, or
confidence escalation. Each dispatch carries two optional cross-repo fields:
`Project string` (json `project,omitempty`) names the primary repo the agent
should work in (empty = current focus repo), and `ExtraRoots []string` (json
`extra_roots,omitempty`) lists additional repo roots to attach (consumed by
the REPL's per-dispatch routing). Both are included in `ActionSchema` as
optional dispatch-item properties; `required` stays `["thread","message"]`.
Each dispatch also carries an optional coarse `RiskLevel`
(`read` | `edit` | `ship`) the brain proposes and the REPL enforces:
`Action.EffectiveRisk` takes the max across dispatches and forces the `auto`
pipeline to `ship`; the REPL confirms with the user before any `ship` action and
drops claude's pre-granted write permission for a `read` dispatch. Risk rides
**per-dispatch** in `ActionSchema` — a top-level risk scalar makes the model drop
the required `dispatches` array (routing collapsed to 51% in `llama3.2:3b` testing), so the
model-facing schema exposes risk only on dispatch items, taught via a few `read`/
`ship` few-shot anchors (`edit` is the omitted default); the top-level
`Action.Risk` exists but is code-derived (e.g. `auto` → ship), never model-set.
`Action.Valid` performs local structural validation (including the risk enum
and the `claude|codex|agy|ollama|mlx` dispatch whitelist) before the REPL
trusts a model response; `ActionSchema` is sent to ollama as the
structured-output format. Ollama and MLX brain dispatches run through the
REPL's synchronous one-shot channel branches; MLX defaults to the adapter's
Qwen 7B model rather than entering the persistent-agent manager. `chat()` sends the construction-time
`[ollama].keep_alive` value on every brain call and
sets `options.num_ctx` to `(len(system)+len(user))/4 + 2048` whenever that
estimate plus 1024 headroom would exceed ollama's 4096-token default — the
~40-exemplar preamble routinely sits near/over that default (measured ~3.3k
tokens for a minimal turn in `TestBrainPromptFitsDefaultContextOrSetsNumCtx`).
Capability cards describe claude, codex, agy, and
ollama on every brain turn; `styx doctor` uses the same cards as drift probes
for expected CLI flags and resume support. Drift probing checks each card's
`ExpectedFlags` against the CLI's `--help`; a non-dashed entry (e.g. `exec`) is
treated as a subcommand, so doctor also runs `<bin> <sub> --help` and searches
the union — this is how `codex exec --json` verifies even though `--json` never
appears in top-level `codex --help`. Cards without subcommand entries (claude,
agy) trigger no extra help invocation. `BuildPrompt` combines those cards
with the current user utterance, rolling summary, recent turns, live-thread
status, and memory hits; it also injects a project registry — `Turn.BoundProjects`
and `Turn.KnownProjects` (pre-rendered one-liners) are emitted as "Bound projects:" /
"Known projects:" blocks in the user prompt (after memory hits, before the utterance)
so the model can map repo names the user mentions onto the `project`/`extra_roots`
dispatch fields. The brain package stays free of `internal/config`/`internal/project`:
`cmd/styx/repl.go` renders the registry one-liners via `renderProject`,
`renderBoundProjects`, and `renderKnownProjects` and passes them in as plain `[]string`.
The installed Codex CLI exposes `exec`, `--model`,
`--add-dir`, and `resume`; styx v1 still presents codex to the brain as a
headless `codex exec` dispatch target rather than an interactive handoff target.
`Ollama.Decide` posts the prompt to `/api/chat` with `ActionSchema` as the
structured-output format and `think: false` (routing is schema-constrained
classification, not a reasoning task; reasoning-model thinking — qwen3, r1 —
adds many seconds per turn, blowing the sub-second target and the request
timeout, and bleeds into the structured output, mis-slotting fields). It
retries once on invalid JSON/action output, and returns `ErrNeedUser` when
local routing cannot produce a decision. Low
confidence or explicit `escalate` actions can route the same prompt through
`ClaudeEscalator` on the haiku tier; escalation failures fall back to the local
valid action so the REPL can keep moving.

## Agent threads (internal/agent)

Agent threads are the durable conversation layer for the planned REPL
orchestrator. Adapters encode how styx invokes each CLI. Claude runs in
headless `stream-json` mode with native session resume (`--resume`), verbose
JSON output, and pre-granted permissions matching the existing execute path.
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
and cache-read input tokens) and `Denials` — the result line's
`permission_denials` entries rendered `"<tool>: <target>"` (headless runs
deny un-preapproved tools instead of prompting; chat surfaces these, and
`TurnResult.Denials` carries them to callers). For codex (`ParseCodexEvent`): `thread.started`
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
`Thread.Snapshot()` returns a torn-free `ThreadState` copy of the scalar
fields under the thread lock for readers outside the package (chat, status
surfaces), and `Thread.Reseed(summary)` retires the live session — storing
the handoff summary in `LastDistillation` and clearing session id and
meters — for chat's handoff engine.

`Runner` executes one turn by spawning the adapter's CLI with an optional
working directory and a three-layer turn-limit policy designed so healthy
long-running dispatches are never wrongly killed (`internal/agent/timeout.go`):
`FirstEventTimeout` kills a spawn that produced no first *parsed* event,
`StallTimeout` kills a streaming turn whose output stopped (the primary
mid-run hang detector), and `Timeout` is a generous wall-clock backstop that
only catches active-but-looping agents (and is the sole limit for
non-streaming adapters like agy, which emit no events to watch). Liveness is
**any output line**, not just parsed protocol events — codex deltas and
unknown event types parse as not-ok but still prove the CLI is working, so
the stall watchdog stamps recency before the parse gate. The spawn watchdog
is stricter on purpose: it stays armed until a protocol event actually
parses, so a CLI whose stream format drifted trips it (with
`SawOutput: true` on the error — evidence that this was drift, not a hung
spawn; the flag is re-stamped after the drain so output flushed during the
kill grace also counts) instead of running blind. Once the result event
parses the turn is semantically complete and stall/spawn checks stop — a
CLI that lingers before exiting is not a stall — but the drain is bounded:
a process (or pipe-holding group straggler) still lingering a full kill
grace after the result is cut (`errPostResultCut`), and `Send` returns the
fully-parsed result as a *success*, since only the exit was missing. Watchdog kills
are graceful and *complete* (`configureKill` in
`kill_unix.go`/`kill_windows.go`): the CLI runs in its own process group,
cancellation sends SIGTERM to the whole group so the agent and its children —
test runs, builds — can flush and exit, and styx itself escalates to a
group-wide SIGKILL after the grace window (`KillGrace`, default 60s): a
timer armed in `Cancel` fires SIGKILL at the group at grace, and the reap
func the runner defers after `cmd.Wait` sweeps stragglers immediately. Go's
own `WaitDelay` escalation is NOT relied on for this — it hard-kills only
the direct child, which would leave a SIGTERM-ignoring grandchild running
forever; `WaitDelay` is kept slightly past grace purely so a pipe-holding
straggler cannot block `Wait`. (Windows keeps Go's default hard kill and
`WaitDelay` only; grandchild trees are orphaned there — a documented
tiered-platform asymmetry.) Every watchdog kill surfaces as a typed
`*TimeoutError{CLI, Phase: spawn|stall|deadline, Limit, LastActivity,
SawOutput}` (`AsTimeout` unwraps through fmt wrapping) so registry, watch,
collect, and budget rows report `timeout` instead of a bare `signal:
killed`. Attribution is by construction, not after-the-fact inspection: the
backstop is armed with `context.WithDeadlineCause` carrying the typed
deadline `TimeoutError` as its cause, and `timeoutCause` simply unwraps
`context.Cause` — only the runner mints `*TimeoutError` causes, so any
termination of the caller's own context (cancellation *or* a
caller-supplied deadline, whose causes are plain context errors) can never
masquerade as a timeout, even when it lands mid-teardown of a genuine one.
For stream-capable adapters it scans stdout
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
background-dispatch roundtrip in `cmd/styx/mcp_conductor_test.go`), and its
`FAKEAGENT_STALL` knob (seconds) sleeps *after* the init event so
stall-watchdog tests see a session id arrive and then silence. Further
lifecycle knobs: `FAKEAGENT_CHATTER` (N unparseable noise lines at 0.1s
intervals after init — liveness-not-events tests), `FAKEAGENT_LINGER`
(seconds to sleep after the result event — result-disarms-stall tests),
`FAKEAGENT_TRAP_TERM` (ignore SIGTERM — late-output and graceful-kill
tests), `FAKEAGENT_CHILD_PIDFILE` (spawn a SIGTERM-ignoring background
child and write its pid — the process-group SIGKILL escalation test kills
it and asserts it died), `FAKEAGENT_DENY_TOOL` (emit one
`permission_denials` entry on the result line — chat denial-surfacing
tests), and `FAKEAGENT_FORK_TEXT` (when `--fork-session` is among the args,
emit one plain-JSON result doc with this text and exit — chat handoff
fork-extraction tests).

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
the `Threads` map structure (`Get`, `Save`, `StatusLines`, `Handoff`).
`ThreadStore.Save` holds `ts.mu` across its entire body — the marshal, the
`os.WriteFile` to its fixed `path+".tmp"`, and the `os.Rename` — so that
concurrent background-dispatch `Save` calls on one project's store serialize
their disk writes instead of interleaving on the same tmp path (which could
corrupt the tmp file or race the final rename). Locks are always released
before an external CLI subprocess call (`Runner.Send`) — never held across
it; the file write in `Save` is a local, millisecond-scale operation, not a
subprocess call, so holding `ts.mu` across it does not violate that rule.

`Manager` owns a project's thread lifecycle. `DispatchSpec` carries an
`ExtraRoots []string` field (absolute repo roots for cross-repo dispatch);
`Manager.Dispatch` renders them via `addDirArgs` into `--add-dir <root>` pairs,
merges them once into the `extra` slice, and passes that same merged slice at
both the first-attempt and crash-recovery `run.Send` sites. `CodexAdapter.
BuildArgs` places the merged `--add-dir` flags (and any brain-supplied extras)
after `exec [resume <id>] --json [--sandbox workspace-write]` and before the
message — the same arg-order rule as the channel layer (the installed Codex CLI
exposes `exec`, `resume`, `--json`, `--sandbox`, `--model`, and `--add-dir`).
`Dispatch` resolves the adapter,
creates the thread on first use, seeds fresh/restarted sessions with a project
role line or last distillation, runs the turn, records real token usage and the
routed model to the budget log under verb `thread`, maintains rolling summaries
for plain adapters, and saves the thread store. Budget-record failures are sent
to the nil-safe `Manager.Logf` hook; the REPL and conductor wire it to their
status logger, while callers that omit it retain best-effort behavior.
`Manager.Board *activity.Board`
(nil ok) is threaded into the per-dispatch `Runner` as `Board: m.Board, Label:
BoardLabel(m.ProjectID, name)` so every turn's events land on the shared
liveness board regardless of whether the caller passed an `onEvent` callback.
`BoardLabel(projectID, thread)` (exported) namespaces the board key as
`"<projectID>/<thread>"` so the single board a conductor server or REPL session
shares across every bound project never cross-attributes two projects' like-named
threads (e.g. both running a `codex` task); renderers strip the `"<projectID>/"`
prefix for display (`activity.Render`). `Dispatch` stamps `start :=
time.Now()` on entry and, immediately after `m.record(...)` and before the
`err != nil` branch, calls `m.Board.Done(label, time.Since(start),
outcomeFor(err))` — one placement that covers both the error and success
return paths, so a failed turn still clears the agent's "in flight" state on
the board, and the outcome (`ok`/`error`/`timeout`) is what lets `styx watch`
render a killed dispatch as ✗/⏱ instead of a completion-identical ✓. Turn
limits resolve per dispatch: `Manager.Limits map[string]CLILimits` carries
each CLI's backstop + stall (wired from `cmd/styx/agent_limits.go` in the
REPL and conductor), `Manager.FirstEvent` arms the hung-spawn watchdog
(`agent.DefaultFirstEventTimeout`, 2m), `DispatchSpec.Timeout` overrides the
backstop for one dispatch (the MCP `timeout_minutes` arg),
`DispatchSpec.Stall` overrides the stall limit for one dispatch (the MCP
`stall_minutes` arg; negative disables stall detection for work that is
legitimately silent — the backstop still applies), and `Manager.Timeout`
remains the fallback for CLIs without a `Limits` entry.
A codex thread that predates
native resume (rolling `Summary`, no `SessionID`) seeds that summary into its
first resume-capable turn as a one-time transition. If a resume-capable CLI
reports a dead session, the manager clears the session ID and retries once
using the last distillation as the handoff seed — but **never for a
timeout**: timeout errors are gated out of crash recovery, because a
stall/deadline kill leaves real work and a live session behind, and silently
clearing the session and re-running the task from scratch was exactly the
double-cost failure observed in production (10m default timeout × silent
re-run = the "20m00s kills"). On stall/deadline timeout the session id is
preserved so the next dispatch to the thread *resumes* the interrupted work;
on spawn timeout `Dispatch` makes exactly one fresh attempt, but only with
evidence that nothing ran: no output was seen across the whole kill window
(`TimeoutError.SawOutput`, re-stamped after the drain so grace-time flushes
count) *and* no session id appeared (a late init event can land a session
after the watchdog fires — a blind retry would then `--resume` the killed
session and re-deliver the same message; protocol drift would blindly
re-run real work). Caller cancellation
(Ctrl-C, MCP server shutdown) is likewise gated out of crash recovery: it is
not a crash, the session is intact, and recovery would clear the id and
re-run on a dead context — destroying exactly the resumable state a restart
needs. When a resume-capable thread crosses its
configured context threshold, the manager asks the live session for a structured
handoff using the distill model (`distillModelFor`: the claude-tier
`DistillModel` only on claude threads — tier names like "haiku" don't
resolve on other CLIs, so codex/agy distill on their CLI's own default),
writes that distillation to memory when an
embedder/store are configured, clears the session ID, and starts the next turn
fresh. `StatusLines` renders compact thread state for the brain and `/status`.
`Handoff` opens an interactive Claude session for an existing Claude thread and
then best-effort ingests a summary back into thread state and memory.

**Host-session sensing (`internal/agent/hostsession.go`).** The host CLIs
keep their own on-disk session records — claude's project transcripts under
`~/.claude/projects/<munged-workdir>/<session-id>.jsonl` — the dir name
munges every non-alphanumeric rune of the (symlink-resolved) workdir to
`-`, with a session-id glob fallback for unpredictable names — where the
last assistant message's `message.model` + `usage` (input + cache creation
+ cache reads + output) is the context as the model sees it and codex's rollout
files under `~/.codex/sessions/YYYY/MM/DD/rollout-*-<session-id>.jsonl`
(`turn_context.model`, `token_count.last_token_usage`, `task_started.
model_context_window`). `HostSessionFor(cli, workdir, sessionID)` reads them
into a `HostSession{Model, ContextTokens, ContextWindow}`; the parsers
(`ClaudeHostSession`/`CodexHostSession`) take their base dirs as parameters
so tests use fixture files; a scan truncated by an oversized line reports
not-found rather than serving stale mid-file values. After every successful
turn `Manager.senseHost`
(via the `Manager.HostInfo` hook, wired to `HostSessionFor` by the REPL and
conductor; nil in unit tests) adopts the host's numbers: `TurnResult.Model`
is backfilled when the dispatch named no model — flowing into the result
map, the outcome row (`finishDispatch`), and the budget event (`record`) —
and the thread's `ContextTokens`/`ContextWindow` (new field, additive JSON)
replace styx's drift-prone per-turn token sums. `StatusLines` and
`maybeDistill` prefer the sensed window over the adapter's guess — the fix
for `thread_status` context percentages that once read >2000%.
`CodexRolloutMessages` extracts a rollout file's ordered
`user_message`/`agent_message` text (prefixed `user:`/`assistant:`) — the
raw material for chat's local-model codex handoff summary — and
`CodexSessionsDir` names the production rollout location.

**Detached turns (`internal/agent/detached.go`,
`detach_unix.go`/`detach_windows.go`).** The survival half of background
dispatch. `DetachedRunner` execs the CLI with stdout/stderr redirected to
files, in its own session/process group (`Setsid`; Windows: new process
group — children don't die with their parent there), deliberately NOT tied
to any context: the work outlives whichever styx spawned it. Observation is
separable from execution — `Send` tails the output file through the same
event parser, board recording, and watchdog policy as the attached Runner
(line-level liveness with the stall watchdog gated on first output — zero
output is a hung SPAWN, preserving the manager's free retry — spawn
tripwire, result-disarm with a grace-bounded drain, wall-clock backstop
measured from spawn or `AdoptStarted`; single lines are capped at 4MB,
oversized stretches discarded), kills via direct group signals by pid alone
(`killDetachedGroup`: TERM, grace, group KILL sweep, then bounded
confirmation of death so the post-kill drain sees the final flush and a
retry's O_TRUNC cannot race a dying writer; a reaper goroutine prevents
zombies while the spawner lives; Windows spawns with DETACHED_PROCESS so
closing the terminal cannot take the turn down, and kills terminate
immediately — nothing graceful exists to offer),
and treats its context's cancellation as **stop watching, never kill**:
`ErrWatchDetached` means the turn keeps running and stays adoptable.
`DispatchSpec.Detach *DetachedIO{OutputPath, ErrPath, OnStart(pid),
AdoptPID, AdoptStarted}` routes `Manager.Dispatch` through it with the full
lifecycle intact (seeding, evidence-gated retry — suppressed in adopt mode —
host sensing, budget, board); `AdoptPID > 0` switches to watch-only adoption
of a prior lifetime's turn, where the file replays the stream so far
(recovering the session id, or the entire result of a turn that finished
while nobody watched) before the tail goes live. `PIDAlive` and
`KillDetached` are the exported probes the cmd layer uses on persisted
pids (ownership checks; killing a pid whose adoption failed so it never
runs unsupervised). The subprocess-bounding
rule holds through supervision: whichever server is watching enforces the
limits, re-armed on adoption from the persisted start time.

**Codex sandbox pre-flight (`internal/agent/worktree.go`).** Codex's
workspace-write sandbox scopes writes to the working directory, but some git
layouts keep the repo's REAL git dir outside it — a linked worktree's in the
main repo's `.git`, a submodule's in the superproject's
`.git/modules/<name>`, `--separate-git-dir` anywhere — so commits from such
a project silently fail. `gitExternalGitDir` detects the layout
deterministically (a bounded `git rev-parse --git-common-dir` resolving
outside the project) and the grant is exactly that git dir — never its
parent, which for a submodule would hand the sandbox every submodule's
hooks and config. For edit-risk codex dispatches `Manager.Dispatch` widens
the sandbox with `--add-dir <git-dir>` (`codexSandboxRoots`, narrated via
`Logf`). Definitive answers cache per Manager; probe FAILURES (git timeout,
missing binary) are narrated and retried on the next dispatch, never
latched. Read-risk dispatches never widen the sandbox. The sandbox also has
no network — codex agents cannot `git push`; the dispatch tool description
points publication at the ship pathway.

## Chat (internal/chat)

The styx chat engine — Architecture A of
`docs/superpowers/specs/2026-07-24-styx-chat-cli-design.md`: the user talks
to styx, and styx drives ONE persistent host session (claude or codex)
underneath via short-lived headless resume turns. Processes are ephemeral;
the host CLI's own transcript on disk is the conversation. A library
package by design — the `styx chat` TUI and the planned desktop GUI are
both frontends over it.

`Conversation` is one chat: a host-sticky thread (name `chat` by default)
in the owning project's `agent.ThreadStore`. `New` respects host
stickiness — an existing thread's recorded CLI wins over the requested
host; only an explicit switch (fresh thread) moves a conversation between
hosts. `Turn(ctx, msg, onEvent)` runs one headless resume via
`agent.Runner` (per-turn `--resume`/`exec resume`, stream events to the
callback, watchdogs and kill handling inherited), serialized per
Conversation — one session has exactly ONE owner; concurrent appends would
interleave the host transcript. The store is saved after every turn so a
crash never loses the session id; a save failure is returned alongside the
still-valid result. Model and per-turn flags are pinned for the
conversation's lifetime so the host's prompt-cache prefix stays stable
(verified token-cost parity depends on identical settings every resume).

`ContextPct` (sensor.go) reports the live session's context fill after a
turn: the host's own on-disk records are ground truth
(`agent.HostSessionFor` — claude project transcript, codex rollout file,
both verified against the hosts' own meters), the thread's runner meter is
the fallback when records are unreadable, and the adapter's window fills a
missing denominator. No PTY anywhere — polling files is the verified
design. `Options.HostInfo` stubs the sensor in tests.

`Switch` (handoff.go) is the ONLY way a conversation changes hosts —
routing and budget signals never move a chat. It extracts a summary from
the live session (same per-host paths as Handoff), then
`Thread.SwitchCLI` re-homes the thread and the first turn on the new host
seeds from the carried summary. `RCRelay` (rc.go, gated behind `[chat]
rc_enabled`) promotes the live claude session to a Remote Control server —
`claude remote-control --session-id <sid> --name styx-chat`, Remote
Control's own resume surface (combining `--remote-control` with `--resume`
is not a documented path) — as a visible foreground child holding the
conversation's single-owner lock, so no turn interleaves with the phone's.
GATED WORK: whether a headless-built session shows history on the phone is
the one unverified assumption (manual phone test 2); the flag default
stays off until it passes. Config: `[chat]` in routing.toml
(`ChatConfig`: `host` defaulting to `[conductor] host`,
`handoff_threshold_pct` defaulting to the package's 80, `rc_enabled`).

Handoff (handoff.go): `NeedsHandoff` compares `ContextPct` against
`Options.HandoffPct` (default 80% — safely below both hosts' own
auto-compaction) after a turn completes, never mid-turn. `Handoff` extracts
a summary and retires the session: claude via
`claude -p --resume <sid> --fork-session --output-format json` (verified to
leave the original transcript byte-identical; the fork's session id is
discarded), codex via `Options.Summarize` (ollama) rendered over
`agent.CodexRolloutMessages` — no codex turn burned — falling back to one
appended summarization turn on the session being retired when the
transcript or the hook is unavailable. `Thread.Reseed` stores the summary
in `LastDistillation` and clears the session; the next `Turn` prepends a
"Handoff from the previous session" seed (plus working directory) so the
fresh session inherits state without a visible extra turn. The frontend
narrates the one-line notice; the engine is silent.

Chat turns never pre-grant permissions: claude runs WITHOUT
`--dangerously-skip-permissions` — un-preapproved tool calls are denied by
the headless host and surfaced via `TurnResult.Denials` — and codex keeps
its default read-only sandbox, always with `--skip-git-repo-check`
(verified: `codex exec` hard-fails outside a git repo without it).
Permission mediation (per-conversation `--settings` profile) is the
planned upgrade; until then chat is safe-by-default and denials are always
visible, never silent.

## Banner (internal/banner)

The welcome dashboard, inspired by the styx launch-screen mock: a
spaced `S T Y X` wordmark and tagline over a ◆-ruled divider, then a
two-column card layout — PROVIDERS (channel, active/missing, routed model),
QUICK COMMANDS, RECENT THREADS (ages from `ThreadStore.Ages`), TIPS — and a
`cwd ⎇ branch` footer. `Render(info, width, color)` is a pure function so
frames are deterministic and table-tested: two columns at ≥84 cols, stacked
below; rows clip with an ellipsis; color mode styles a red accent + dim
borders via raw ANSI (no TUI framework dependency) and plain mode emits no
escapes. `cmd/styx/banner_info.go` gathers the live data cheaply — binaries
via LookPath, claude/codex models from the tier map, the ollama row's model
from `[brain]` (the one model a styx process itself runs), branch by reading
`.git/HEAD` directly (worktree `.git` files followed one hop), width from
`$COLUMNS` — and both interactive front doors print it, TTY-only, keeping
piped output identical to before. The shared `dashboardInfo` core is
specialized per surface: the conductor launch (`launchBannerInfo`, printed
by `launchConductor` before any status narration) shows the MCP toolbelt
(`dispatch`, `dispatch_parallel`, `collect`, `budget_status`, `recall`) as
its command card and reads thread ages straight from each bound project's
on-disk store (`storedThreadAges`, no Manager); the classic REPL
(`bannerInfo`, printed by `cmdREPL`) shows verb + slash commands and reads
ages from its live bound Managers.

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
else 0 (unknown / no limit). Both are consumed by the MCP brain's
`channel_health` / `retry_after` tools.

`Event` carries two attribution fields added in v0.4: `Project` (the resolved
stable project ID, "" if none) and `RunID` (a per-session/per-verb correlation
string, "" if none). Run-ids are minted via `pipeline.NewRunID` — once per REPL
session (`repl-<name>`), once per `sendWithFallback` invocation (keyed by verb),
and the auto pipeline reuses its own `State.RunID` for the review stage. Every
budget `Record` call site now tags its event, making `project`/`run_id` the seam
the planned self-improvement tooling reads back to attribute usage. Both columns
are added via idempotent `ALTER TABLE` on open, so existing `usage.db` files are
migrated transparently on first access.

The other multi-terminal state surfaces were already hardened before the budget
WAL change: `projects.toml` is written via `config.SaveProjects` tmp+rename,
the model cache is written via `modelsync.Cache.Save` tmp+rename, and
same-repo pipeline runs are serialized by `internal/pipeline/lock.go`.

`internal/budget/outcome.go` adds a second append-only table, `outcomes`, in
the same `usage.db` — the learning substrate shared with the planned
self-improvement digest (`styx learn`, B1 async-dispatch spec). Its schema
(`id`, `ts`, `project`, `thread`, `task_id`, `cli`, `model`, `signals`,
`risk`, `duration_s`, `tokens_in`, `tokens_out`, `error_kind`, `background`,
`rating`, `note`) records one dispatch-completion row per call, independent
of the token-counting `usage` table. `RecordOutcome(ctx, Outcome)` appends a
row. The debug, dead-code, map-impact, and cross-repo command pipelines append
exactly one row after their inputs resolve, including routing blocks, missing
channels, send failures, safety aborts, and report-write failures. Their
failure rows carry the classified error kind and use a non-cancelable derivative
of the run context so a killed or timed-out run can still reach the ledger.
Tracker-write errors at command send/outcome sites are narrated and remain
non-fatal. `RateOutcome(ctx, ref, ok, note)` is the single sanctioned mutation: it
stamps `rating`/`note` onto the most-recent row whose `thread` or `task_id`
matches `ref` (`ORDER BY id DESC LIMIT 1`), erroring loudly on no match —
callers rate by handle, not by row id, and get last-dispatch semantics for
free. `OutcomesSince(ctx, since)` reads rows with `ts >= since.Unix()` newest
first (`time.Time{}` returns the full table, since its zero-value Unix
timestamp is far in the past). The `outcomesSchema` DDL runs idempotently in
`New`, right after the existing `usage`/`cooldown` schema exec and before the
v0.3/v0.4 `ALTER TABLE` migrations — additive, so it never touches existing
`usage.db` files' prior tables.

## Projects & paths (internal/project, internal/config/projects.go, internal/paths)

`project.Current()` walks up to the git root and auto-registers unknown repos
into `~/.config/styx/projects.toml` (stable `id`, slugged name, sniffed
language, default `styx/research` + `styx/debug` + `styx/plans` dirs).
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

`paths` resolves XDG-style locations: ConfigDir, StateDir, CacheDir, LogDir,
RoutingPath, ProjectsPath, UsageDBPath, MemoryDir, AuditDir, and ThreadsDir. All
file writes in config/brief/intel use atomic tmp+rename.

`config.MigrateProjectState` is an idempotent startup and `doctor` migration
that renames legacy name-keyed memory DBs, audit dirs, intel dirs, and thread
files to stable ID-keyed paths. It only renames when the old path exists and the
new path does not; if both exist, it leaves the legacy copy in place and warns
rather than deleting user data.

## Target resolution (internal/target)

`target.Resolve(Spec{Alias, Dir, Cwd})` is the single seam every verb and the
REPL use to turn a `--project alias` / `--dir path` / cwd into a `Project`.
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

## Intel (internal/intel)

Builds a per-project codebase index (`~/.config/styx/state/intel/<id>/
index.json`, schema-versioned): file tree, module map + purposes, conventions,
key symbols, recent commits, TODOs, external deps. Module summaries and key
symbols come from agy calls with per-call timeouts. Staleness: >5 commits or
>7 days triggers auto-refresh in plan/build flows. `Staleness(proj, idx)`
reports staleness for an already-loaded index without re-reading from disk
(same age-then-commits rule); `IsStale(proj)` wraps it for callers that only
have a project, loading the index first. `render.go` renders the
index to markdown and writes `<project>/.claude/context.md` (or
`context.styx.md` + `@import` when a user-authored context.md exists) so
Claude Code auto-loads project context.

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
  is an incremental SHA256-cached pass, so rebuilds are cheap (unlike intel's
  LLM-priced builds). Empty-ID projects (unregistered plain dirs) are never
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
typed items (`decision`, `todo`, `distillation`, `brief`, `fact`,
`routing-preference`, `user-preference`, or `retrospective`) with source
metadata, provenance columns (`project`, `scope`, `confidence`, `last_used_at`),
creation time, a `consumed_at` timestamp, and a float32 embedding packed as a
little-endian blob. `user-preference` captures how the user likes to work
(fed by `styx learn`); `retrospective` holds raw session notes that are
digest fuel only — never injected into recall or prompts, they exist purely
for a later summarization pass to consume. Old memory DBs are migrated
additively on open (including `consumed_at`, which defaults to `0` — zero
value = unconsumed — so pre-existing rows on upgrade read as never-consumed);
unset confidence defaults to `1`, while one-off routing preferences enter at
lower confidence and may carry a scope hint such as `reviews`. The store API
supports open, close, insert, and newest-first full scans (`Add`, `All`), plus
learning-loop methods: `TopByKind(kind, k)` ranks same-kind items by the
recall decay curve with similarity fixed at 1 (`confidence * 0.5^(age/90d)`),
so the top preferences are the newest, most confident ones and drift resolves
itself; `UnconsumedByKind(kind)` returns items with a zero `ConsumedAt`,
oldest first, for a digest to work through in order; `MarkConsumed(ids)`
stamps `consumed_at` on a batch (empty slice is a no-op); `Delete(id)` and
`UpdateEvidence(id, text)` both error loudly on an unknown id (Delete backs
`styx learn --forget`'s honesty; UpdateEvidence is the digest's dedupe path —
a re-learned memory gets fresher text and `created_at` instead of a duplicate
row); `MostSimilar(kind, vec)` returns the same-kind item with the highest
cosine similarity (zero `Item`, similarity `0` when the store holds no items
of that kind) — the seam a caller uses to decide "update existing evidence"
vs. "add a new memory" before writing. `Recall` embeds a query and ranks
items across one or more stores by brute-force cosine similarity weighted by
confidence and recency (`confidence * 0.5^(age/90d)`), so stale or
low-confidence corrections fade at personal scale. In a multi-project REPL
session, recall spans every bound repo's store plus the global store, giving
cross-repo recall without an explicit scope hint. `Embedder` abstracts text to
float32 vectors; the production `OllamaEmbedder` posts to `/api/embed` with a
30s HTTP client timeout and caller-provided context, carrying
`keep_alive: "30m"` on every request so the embed model isn't evicted between
calls. This is intentionally independent of `[ollama].keep_alive`: the
`nomic-embed-text` model is about 274 MB and keeping it resident protects
recall latency without the multi-GB pressure of chat models. Every `Embed`
call site embeds a single text per user action (recall
query, `memory_save`, distillation, brief indexing, routing-preference
correction, session-end summary) — no call site batches, so `EmbedBatch` stays
unimplemented pending bulk-embedding intel indexing.

## Learning (internal/learn)

**Application**: launch-time guidance injection (`cmd/styx/launch.go`,
documented under "Launcher" below) is the entire application mechanism for
what this package writes. No other code path reads `routing-preference` or
`user-preference` memories — the digest below and `styx learn` only produce
and manage them; the conductor's system prompt is where they take effect,
folded in as two sections (`## Routing preferences (learned)` and `##
User preferences (learned)`) each time the conductor launches.

Deterministic scorecard aggregation layer over dispatch outcomes — no LLM
involvement, read-only on routing.toml and code. `Scorecard` groups
`budget.Outcome` rows (seeded by real dispatch history) into `Cell` structs
(one per cli × signal pair), computing tallies (attempts, clean rate), medians
(duration, tokens), and rating counts. A row with N signals contributes to N
cells; a row with no signals lands in a `"(none)"` cell. Clean = no
classified error *and* not rated bad. The scorecard is the mechanical evidence
ground truth for digest citations (`scorecard:<cli>/<signal>`) and feeds both
the learning digest (Task 5-6: ollama-backed summarization of scorecard +
retrospectives into preference memories) and styx learn --scorecard human
inspection.

**Digest client** (`internal/learn/digest.go`): The `Digester` type wraps a
local ollama `/api/chat` endpoint and uses structured output to propose
candidate memories from a scorecard, unconsumed retrospectives, and rating
notes. Its chat shape (`Model`, `Stream`, `Think`, `Format`, `KeepAlive`,
`Options`, `Messages`) closely mirrors `internal/brain`'s shape to leverage
the same ollama tuning (configured `[ollama].keep_alive`, dynamic `num_ctx`
sizing based on system + user prompt length, temperature 0 for deterministic classification)
and the same local brain model (default `qwen2.5-coder:7b`). Unlike the brain
which is REPL-coupled and ships with the conductor, the digest client is
fully self-contained and invoked on demand by `styx learn` without requiring
a REPL or brain session. `Propose(ctx, scorecard, retros, ratingNotes)` fails
loudly when ollama is unreachable — never returns empty silently; any upstream
failure is surfaced wrapped with context.

**Candidate schema**: `Candidate{Kind, Text, Confidence, Evidence}`. `Kind`
is an enum (`routing-preference` or `user-preference`); `Text` is a standalone
plain sentence for injection into future guidance; `Confidence` is a float in
(0,1] indicating certainty; `Evidence` is exactly one citation — either
`scorecard:<cli>/<signal>` naming a real scorecard cell or `retro:<id>` naming
a gathered retrospective id shown to the model. The schema enforces these
constraints at the ollama structured-output layer.

**Evidence guard** (`FilterByEvidence`): Mechanical hallucination filter that
rejects candidates before any write, dropping those with:
- kind not in the whitelist (`routing-preference`, `user-preference`)
- empty or whitespace-only text
- confidence outside (0,1]
- evidence citations that do not name a real scorecard cell (parsed as
  `scorecard:<cli>/<signal>`, verified against `Scorecard.HasCell`)
  or a real retrospective id (parsed as `retro:<id>`, verified against the
  provided `[]RetroNote`)
- evidence in any other format (neither scorecard nor retro prefix)

Survivors are capped at `maxCandidates = 5` (a hallucination bound: at worst 5
bad sentences, each still evidence-checked and printed). Drop reasons are
human-readable, one per dropped candidate.

**Verb surface** (`cmd/styx/learn.go`, see above): `styx learn --scorecard`
renders the table above with no memory store touched; `styx learn --list`
and `styx learn --forget <id>` inspect/reverse the learned
`routing-preference`/`user-preference` memories the digest writes; bare
`styx learn` (with an optional `--dry-run`) now runs the full digest —
implemented as of Task 6. Manual only, by design: no daemon runs the digest
automatically.

**The digest pass** (`runLearnDigest` in `cmd/styx/learn.go`, called by the
thin production wrapper `runLearn` which wires a real `memory.NewOllamaEmbedder`
against `a.routing.Brain.EmbedModel` and a `learn.Digester` against
`a.routing.Brain.Model`, both pointed at the resolved
`a.routing.Ollama.Host`). One digest pass is six steps:

1. **Scorecard** — `learn.Build` over `a.tracker.OutcomesSince(now -
   scorecardWindow)`, same as `--scorecard`.
2. **Gather** — `store.UnconsumedByKind(KindRetrospective)` plus rated
   dispatch notes (`Rating`+`Note` on outcome rows) from the same window.
3. **Propose** — `dig.Propose(ctx, scorecard.Render(), retros, notes)`
   against the local ollama brain model; an unreachable/erroring ollama
   returns here and the whole pass aborts with a wrapped error — nothing
   downstream runs.
4. **Evidence guard** — `learn.FilterByEvidence` drops any candidate whose
   citation doesn't name a real scorecard cell or gathered retrospective;
   every drop is printed (`dropped: "<text>" — <reason>`), never silent.
5. **Dedupe** — see below.
6. **Write + consume** — see below.

**Plan-before-write (partial-failure safety)**: after the evidence guard,
*every* surviving candidate is embedded (`emb.Embed`) and dedupe-checked
(`store.MostSimilar`) into an in-memory `plannedWrite` list *before any
store write happens*. If ollama's embed call fails on any candidate midway
through planning, `runLearnDigest` returns a wrapped error immediately —
nothing has been written yet and no retrospective has been marked consumed,
so a flaky/ollama-down run never leaves partial state. This is the same
plan-then-commit discipline as `execute`'s apply step, applied to memory
writes instead of file writes.

**Dedupe**: for each planned candidate, `store.MostSimilar(ctx, candidate.Kind,
vec)` finds the closest same-kind existing memory. Cosine similarity ≥
`dedupeSimilarity` (`0.9`, `cmd/styx/learn.go`) means "refresh, don't
duplicate": the plan records the existing row's id instead of a new write.
Below threshold, the candidate becomes a new memory row.

**Write phase**: runs only after planning completes successfully (and is
skipped entirely in `--dry-run`, see below). For each planned write:
- **Dedupe hit** (`dupeID > 0`): `store.UpdateEvidence(ctx, dupeID, text)`
  overwrites the existing row's text with the refreshed provenance string —
  same row id, no new memory. Narrated as `refreshed <id> [<kind>]: <text>`.
- **New row**: `store.Add` with `Source: "styx-learn"`, `Scope: "global"`,
  `Confidence` carried verbatim from the candidate, and the embedding vector
  computed during planning. Narrated as `learned <id> [<kind>]: <text>`.

Written/refreshed text always has the provenance suffix appended to the
candidate's raw sentence: `<sentence> [learned-by styx-learn <YYYY-MM-DD>;
evidence: <citation>]` — e.g. `codex handles complex specced work well
[learned-by styx-learn 2026-07-07; evidence: scorecard:codex/complex]`. The
date is `time.Now()` at write time; the citation is the candidate's raw
`scorecard:<cli>/<signal>` or `retro:<id>` evidence string, preserved
verbatim so `--list` and future digest passes can trace it back.

**Consumed-marking timing**: retrospectives gathered in step 2 are marked
consumed (`store.MarkConsumed`) only *after* every planned write in the write
phase has succeeded — the very last step of a live (non-dry-run) pass. A
retrospective is never marked consumed by a dry run, and never marked
consumed if any write in the phase fails partway (the function returns the
wrapped error before reaching `MarkConsumed`).

**`--dry-run`**: stops immediately after the plan phase, before the write
phase. Narrates each planned action without doing it — `would learn [<kind>,
conf X.XX]: <text>` for new rows, `would refresh memory <id> [<kind>, conf
X.XX]: <text>` for dedupe hits — followed by `dry run: nothing written,
retrospectives left unconsumed`. Embeds and `MostSimilar` dedupe checks still
run during planning (so a dry run still requires ollama to be reachable and
still surfaces the same loud failure if it isn't), but the store is never
mutated and retrospectives stay unconsumed for the next real pass.

## Audit (internal/audit)

Per-session REPL audit trails are append-only JSONL files under
`~/.config/styx/state/audit/<id>/YYYYMMDD-HHMMSS.jsonl`. Each record has
an RFC3339 timestamp, kind, detail, optional string metadata, and a `Project`
field (the stable project ID of the repo actually touched). A single session
audit stream can therefore span multiple bound repos, with each record attributed
to the project it touched. `/audit` tails the last 20 records and renders the
project tag alongside each entry.

## Pipelines (internal/pipeline + cmd/styx/auto.go)

`styx auto <goal>` runs 7 stages: research → intel → plan → execute → test →
review → ship. State persists at `<project>/.styx/runs/<run-id>/state.json`
after every stage; a lock file prevents concurrent runs; `auto --resume`
re-enters at the first non-completed stage. `State.Version` (additive,
`omitempty`, current value `StateVersion = 1`) records the schema generation;
`LoadState` normalizes missing/zero versions to `StateVersion` on read so
pre-v1 `state.json` files load without error — the forward-compat contract
for `--resume`. Stage behaviors are closures on
`Runner` injected by `auto.go` (e.g. `RunReview` = git diff → synthesized
claude+codex review → `research.Parse` counts blocking/important findings and
logs when parsing degrades to the raw-text fallback; failed reviews loop through
fix attempts via `execute.Apply`). Each review attempt's raw findings are
persisted atomically to `styx/reviews/<run-id>-attempt-<n>.md` so an exhausted
fix-loop is diagnosable, and after every fix attempt any dirty worktree is
committed as `fix(review): apply review fixes (attempt N)` (with the
attribution trailer) — re-review diffs committed work only, so an
uncommitting fix agent would otherwise make convergence impossible and later
trip ship's clean-tree preflight. The execute and fix-loop stages route through
the `implement` verb: `implementOptions` resolves the channel (codex for
well-scoped work, claude for `complex` goals) and injects it into
`execute.Options.Channel` — except claude, which is left nil so `Apply` uses its
built-in live-streaming claude path.

The ship closure only drafts when PR publication will actually run (neither
`--no-pr` nor `--no-push`). `internal/prdraft` builds a deterministic context
packet from pipeline state plus a base-branch diff: base name, commits, touched
paths, numstat, issue/test references, risk flags, allowlisted labels, and
explicit test/review check states. `BuildContext` retains default-branch
semantics; the additive `BuildContextWithBase` accepts an explicit base for the
standalone stacked-branch path. A completed stage with `SkippedReason` is
represented and rendered as skipped, never as successful. Pipeline-owned
checks, draft policy, issue-linking lines, and core labels are not part of
either model output schema. Ambiguous issue references render as related links
rather than automatic closing directives, and failure to collect git evidence
forces a draft PR.

`styx ship [--base <branch>] [--no-pr] [--no-push] [goal...]` is the standalone
publication path for work that is already committed on the current branch. It
resolves the cwd/global target and uses `prdraft.DefaultBranch` unless the
CLI-only `--base` flag selects a stacked-branch base; MCP `pipeline_run ship`
intentionally does not expose that option. Before any side effect, ship refuses
an unresolvable explicit base, the selected base branch itself, a dirty
worktree, or a branch with no commits ahead of the selected base. With full
publication it passes a minimal in-memory `pipeline.State{Goal, Branch}`
through the same bounded PR drafter, so test and review checks truthfully
render as not run; `--no-pr` and `--no-push` skip drafting entirely and stay
model-free. The resulting title, body, draft flag, and labels flow through
`execute.Ship`, with the PR URL or a push-skipped/PR-skipped note printed as the
command result. If PR creation was attempted but failed, the pushed branch
remains a graceful success, but the CLI prints the metadata error and an
explicit PR-creation-failed result rather than calling it skipped.

`cmd/styx/pr_draft.go` runs `pr.title` and `pr.body` independently through
`internal/microtask`: primary, at most one lazily resolved fallback, then a
deterministic static value. PR titles use strict JSON directly; PR bodies first
remove an optional whole-response Markdown code fence and one enclosing
angle-bracket wrapper, then retain strict decoding. Length/shape checks,
evidence-grounding, contradiction checks, secret-like text rejection, and
label allowlisting validate model prose. A check with zero attempts renders
as `not run`, while an attempted failure retains its attempt count. Every
transport attempt writes usage;
successful sends remain usage successes even when their prose fails validation,
so validation cannot open an operational channel breaker. Outcomes separately
carry validation error kinds plus `verb:<verb>`, `escalated`, and
`static-fallback` signals as applicable, and use `<run-id>:<verb>` as a rateable
task reference.

## Research (internal/research, internal/brief)

Convergence loop: drafter (agy) drafts, critic (codex) critiques as structured
`Critique{Blocking, Important, Nits}`. Only BLOCKING findings gate convergence;
IMPORTANT findings and nits remain quality signals. The loop also converges when
the critic repeats the same normalized blocking objections for two consecutive
rounds, detects draft oscillation by hash comparison, and caps at 6 graded
drafts without generating an ungraded final revision. Empty, too-short, or
collapsed revisions retry once, then retain the prior work and end early. Every
exit selects the graded draft with the fewest blocking findings (then fewest
important findings, then latest), and the rendered brief preserves unresolved
critic dissent. The command routes drafter and critic separately and passes each
decision's model and optional effort through `channel.Request`. `Parse` accepts
strict JSON, embedded JSON, or keyword sections, and falls back to treating
garbage as one IMPORTANT finding (never silently converges); parse fallback
errors are surfaced through progress/status instead of being swallowed.
`deep.go` extracts cited URLs, fetches (80KB cap), and appends a Sources
Appendix. Before fetching, `hostBlocked` rejects non-http(s) schemes and
private/loopback/link-local hosts (SSRF guard on the citation chaser, e.g.
`169.254.169.254` cloud metadata, `127.0.0.1`, RFC1918 ranges, `.local`); the
`ChaseSources` loop reports a blocked URL as a distinct "skipped" outcome
(never silently) alongside its existing succeeded/failed narration and
tallies. `hostBlocked` only vets the initial URL, so `curlFetch` (the
extracted curl invocation used by `AgySummarizer`) runs curl with
`--max-redirs 0`: a page that 302s to a private/loopback/link-local host
(bypassing the guard) makes curl fail hard (exit 47) instead of silently
returning the redirect target's body, so a redirect always surfaces as a
fetch failure, never a silent success with wrong content. The truncated page
body is embedded in the summarize prompt via
`buildSummarizePrompt`, fenced between `BEGIN UNTRUSTED CONTENT`/
`END UNTRUSTED CONTENT` markers with an explicit instruction to treat it as
data, not instructions (prompt-injection mitigation: fetched pages are
attacker-controlled input). `brief` atomically writes timestamped
briefs/reports/plans into the project's configured dirs and resolves the most
recent brief.

## Debug (internal/debug, cmd/styx/debug.go)

`styx debug [--test <name>] [--file <hint>]... <bug>` runs the normal read-only
**ultraFerdDebug** pathway. The routed sweeper receives the project as
`WorkingDir` but never receives `channel.Request.Write`; it reads broadly and
returns a markdown debug brief with symptom, file:line evidence, ranked
hypotheses, a described minimal fix, and open questions.

`styx debug --log <file...> [-- <failure description>]` is the failure-triage
entry mode. `--log` accepts one or more regular log/test-output files (the
repeatable `--log=<file>` form leaves following words available as the optional
description). Paths are normalized and deduplicated. The sweep still routes
through `debug.sweep` and receives the repository as `WorkingDir`; each log is
also carried as a path-only `channel.Attachment`, while parent directories for
logs outside the repository are attached through `Request.ExtraRoots` →
`--add-dir`. Log contents are never read into or interpolated into the prompt.
The agy prompt instead names the files and requires corpus accounting,
root-cause clustering, deduplication, and a repository `file:line` code trace
for every cluster.

Read-only is enforced by the claude/codex channels but NOT by agy — its
headless CLI auto-approves tool use and has no read-only mode (verified
empirically: `--sandbox` restricts the terminal, not file writes) — so
`cmdDebug` applies the same conductor-side tree guard to both entry modes: it
snapshots `git status --porcelain` before the sweep, re-checks right after it
(inside the `PersistBrief` hook, before reviews), and any paths the sweep
touched are narrated loudly and recorded in `Report.SweepDirtied`, which
renders as a warning section at the top of the report. That expensive brief
is atomically persisted under the project's `DebugDir` (default `styx/debug`)
before review starts.

In normal diagnosis mode, Codex and Claude review the brief concurrently and
independently: Codex checks cited-code misreads, while Claude checks whether the
proposed cause/fix is fundamental. Log mode scales this down to exactly one
Codex turn, whose lens checks failure coverage, cluster boundaries, and claimed
code traces; it neither routes nor invokes `debug.review.claude`. All reviewers
produce the `research.Critique` JSON shape. Reviewer errors remain visible in
the report instead of discarding the sweep. Go code computes the verdict
without another model call: any BLOCKING finding makes it low-confidence and
unconfirmed; IMPORTANT-only findings make it medium; clean required reviews
make it high. Each invoked role records a correlated `budget.Event`, and the
command records one read-risk outcome on success or failure.

The final `# ultraFerdDebug report` contains the mode, input log paths when
applicable, the brief, the required raw review(s), and the deterministic
verdict, then is atomically written beside the recoverable brief and
best-effort indexed as `memory.KindBrief`. This diagnosis pathway does not use
the auto pipeline lock or `state.json`, so its state shape cannot affect
`auto --resume`. `debug --review-only <brief> [bug]` is the normal mode's
recovery path: it skips the sweep and reruns only the two cheap reviews plus
verdict; combining it with `--log` is rejected.

## Dead code (internal/deadcode, cmd/styx/dead_code.go)

`styx dead-code [path]` performs one read-only repository sweep for unused
files, functions, and imports. The optional path must resolve to a regular file
or directory inside the active project (including after symlink resolution);
it scopes agy's attention while verification still searches the whole project
for callers. The command routes the sweep through `dead-code`, passes the
project as `WorkingDir`, forwards the pinned agy model, and never sets
`channel.Request.Write`.

The sweep prompt requires one JSON object whose `findings` entries carry a
`file|function|import` kind, exact searchable symbol, repo-relative definition
path and 1-based line, and rationale. `ParseFindings` accepts strict JSON,
fenced JSON, or an embedded object defensively. It validates each entry
independently, caps the accepted input at 500, and turns malformed output,
invalid entries, missing definitions, and scan errors into report warnings;
garbage never panics or aborts an otherwise completed sweep.

Because agy's headless CLI can write despite the read-only prompt, `cmdDeadCode`
reuses `gitTreeState`/`treeStateDiff`: it snapshots immediately before the
sweep and compares in the pathway's `AfterSweep` hook immediately after agy
returns, before deterministic verification or Codex. New porcelain entries are
narrated and rendered as `SweepDirtied` warnings.

`Verify` walks the project once (excluding `.git` and binary files), searches
each accepted symbol using Unicode identifier boundaries, and excludes only
the reported definition file+line. No remaining whole-word reference marks a
finding `CONFIRMED`; one or more references conservatively marks it `REFUTED`,
with deterministic sorted `path:line` evidence. If any findings are confirmed,
exactly one read-only Codex turn receives the first five as a bounded sample and
checks reflection, registration, generated uses, build tags, interfaces, and
entry-point semantics. With no confirmed findings the review is skipped;
review failure is retained in the report instead of discarding verification.

The final report includes warnings, tree-guard results, every deterministic
status/reference, the Codex response or failure, and raw agy JSON. It is written
atomically through `brief.WriteReport` under `styx/dead-code/`. Sweep and review
calls share a run id in budget usage, and completion records a read-risk
outcome on success or failure. The pathway has no pipeline lock or resumable
state.

`internal/modeljson.Candidates` is the shared defensive recovery seam used by
dead-code, map-impact, and cross-repo for strict, fenced, or embedded model
JSON; each pathway still owns and validates its concrete schema. Their command adapters
share `readPathwayChannelAdapter`, which forwards routed model/effort and
records correlated sweep/review usage without enabling writes; cross-repo adds
only its validated repository roots through the adapter's `ExtraRoots` copy.

## Impact mapping (internal/mapimpact, cmd/styx/map_impact.go)

`styx map-impact <symbol|file|diff-spec>` performs one read-only repository-wide
dependency and change-impact trace. Exactly one input is required. An existing
regular file inside the active project (after symlink resolution) is classified
as a file; otherwise a value accepted by `git diff --name-only <value> --`
(including a ref such as `HEAD~1` or a range) is classified as a diff; remaining
values are symbols. Directories, outside-project files, empty inputs, and
flag-shaped inputs are rejected.

The sweep routes through `map-impact`, uses the project as `WorkingDir`, forwards
the pinned agy model, and never sets `channel.Request.Write`. Its prompt requires
one JSON object with a `findings` array. Every finding is a directed dependency
edge with repo-relative, 1-based `source` and `dependent` sites, named symbols,
a relationship, `direct|transitive` impact, and evidence rationale. Parsing is
defensive and capped at 500 entries; malformed entries become warnings while
valid edges are re-encoded into a canonical machine-readable report section;
the original raw sweep is retained separately for auditability.

Because agy cannot enforce read-only behavior, `cmdMapImpact` snapshots
`gitTreeState` immediately before the sweep and invokes `treeStateDiff` in
`AfterSweep` immediately after it returns, before review. Dirtied paths are
narrated and rendered prominently. If valid edges exist, exactly one read-only
Codex turn spot-checks the first five, asking whether each cited dependent site
actually references or relies on the cited source; it returns per-edge
VERIFIED/REFUTED/UNCERTAIN judgments. Review errors remain in the artifact, and
no valid edges skips the review.

The final report records the classified input, parser/tree warnings, every
structured edge, the bounded Codex review, and raw agy JSON. `brief.WriteReport`
writes it atomically under `styx/map-impact/`. Sweep and review share a run id,
completion records a read-risk outcome on success or failure, and the pathway
has no pipeline lock or resumable state.

## Cross-repository links (internal/crossrepo, cmd/styx/cross_repo.go)

`styx cross-repo <root2> [root3...] [-- <question>]` analyzes concrete
producer/consumer relationships across the active repository and exactly the
additional git repository roots named before `--`. Every root is resolved
through symlinks, must name a git top-level directory exactly, and is
deduplicated. Styx refuses the home directory, `.git`, `.ssh`, known cloud/CLI
credential directories, keyrings, and keychains before any model is invoked.
This keeps the agy mount set to the smallest explicitly requested set.

The sweep routes through the seeded `cross-repo` rule, forwards the pinned agy
model, uses the primary repository as `WorkingDir`, and copies only the other
validated roots into `channel.Request.ExtraRoots`; the same roots are available
to one read-only Codex review turn. The agy prompt requires a single JSON
`findings` object with exact mounted-root strings, repository-relative producer
and consumer sites, a relationship, contract, and evidence. Parsing uses
`modeljson.Candidates`, validates each entry independently, caps consideration
at 500, rejects unknown/same roots and escaping paths, and preserves canonical
machine-readable findings separately from raw model output.

Because agy cannot enforce read-only access, the command snapshots
`gitTreeState` for every mounted root before the sweep and diffs every root in
the mandatory `AfterSweep` hook immediately after it returns. Any changed root
or post-sweep guard error is a hard failure: parsing and Codex are skipped,
success is refused, and a loud forensic report identifies the affected root and
porcelain paths. With a clean guard and valid findings, exactly one Codex turn
spot-checks the first five producer/consumer links. The final report includes
all roots, parser warnings, canonical JSON findings, the Codex result or error,
and raw agy output; `brief.WriteReport` writes it atomically under
`styx/cross-repo/`. Sweep and review share one run id and the completed command
records a read-risk outcome on success or failure.

## Execute (internal/execute)

`Apply` applies a plan autonomously with an "implement this plan" prompt. When
`Options.Channel` is set (the router picked codex for `implement`), it routes
through that channel with `Write: true` and captures output; when nil it uses
the built-in claude path (`--dangerously-skip-permissions -p`), which streams
claude's stderr live. `Ship` handles commit/push/PR (via `gh`), honoring
`--no-pr`/`--no-push`. For PR publication, callers may supply drafted title,
body, draft state, labels, and an optional `BaseBranch`; `Ship` owns the final
`gh pr create` arguments, appends `--base <branch>` only when that option is
set, and appends styx attribution to the body. Label edits are best-effort
metadata after creation: failures are reported in `MetadataErrors` without
erasing the created or recovered PR URL. If create reports an existing PR,
`Ship` recovers its URL with `gh pr view` before applying labels. Both the auto
pipeline's ship stage and standalone `cmdShip` call this same publication
boundary; `cmdShip` performs its branch/worktree/ahead preflight first. A
failed `gh pr create` still degrades gracefully after the push: recovery with a
successful `gh pr view` remains silent, while a failed recovery is always
recorded in `MetadataErrors` rather than swallowed.

## Attribution (internal/attribution)

The single identity styx stamps onto work that lands in git, as three
constants: `Trailer` (the `Co-Authored-By: styx-thetrickster[bot] <…>`
line — the styx GitHub App's bot user, so each commit and the repo home
Contributors sidebar render the styx logo avatar; Insights → Contributors
and the contributors API are author-only and do not count co-authors),
`CommitInstruction` (the sentence
embedded in write-capable agent prompts so agents end every commit with
the trailer), and `PRFooter` (the "Generated with styx" link appended to
PR bodies). Four consumers: `execute.buildPrompt` (auto-pipeline
implementers), `execute.Ship` via `prBody` (PR bodies, default and
caller-supplied), and the conductor's `dispatch`/`dispatch_parallel`
via `attributedMessage` (edit/ship-risk messages; read-risk dispatches
and local one-shots pass through untouched), plus `conductorGuidance`,
which embeds `CommitInstruction` in the conductor guidance so
commits made directly by the conductor carry the styx trailer.

## Shipgate (internal/shipgate)

Server-side confirmation for ship-risk MCP actions — commit/push/PR — before the MCP server executes them. The gate is isolated from styx business logic (stdlib only) so it holds for any MCP host. Supports three modes: `handshake` (default) relays a single-use token through the brain for user confirmation; `tty` prompts on `/dev/tty` directly, bypassing the brain; `off` allows all actions (scripting). Tokens expire after 10 minutes, the handshake message states that TTL, and tokens are bound to their action — reuse is denied, and a token for one action does not unlock another. See conductor spec §6.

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
  markers with a redirect to `pipeline_run research` / `dispatch`: `WebSearch`,
  `WebFetch`, `Task`; `Bash` **only** when it shells out to fetch a remote
  http(s) host (curl/wget to non-localhost — a chain like `curl URL | sed`);
  and `mcp__*` tools whose name matches `(web|search|fetch|research|scrape|crawl)`
  (catches `mcp__exa__web_search_exa` while preserving Gmail/Calendar/Drive/
  context7). Emits `{permissionDecision:"deny", permissionDecisionReason:...}`.
- **`posttooluse`** — appends one JSONL record (`ts, session_id, tool, cwd`) to
  `<stateDir>/inline-activity.jsonl` so the previously-invisible inline burn is
  auditable by the self-improvement loop, plus a soft `additionalContext` nudge
  for high-signal tools. Deliberately **not** the budget ledger: one ledger row
  == one subscription *message* against the 5h/weekly windows, and a tool call
  is not a message.

Controlled by `[conductor] route_gate` (block | audit | off, default block):
`block` installs both hooks; `audit` installs only the PostToolUse recorder
(never blocks); `off` installs no hooks. The launcher always writes its
settings file because it also disables Claude Code's built-in attribution;
route-gate mode controls only the hooks object. The launcher's
`buildConductorSettings` is fail-closed on an unrecognized mode — anything but
`audit`/`off` installs the full block gate. The gate flips the model's default
(inline now costs more than dispatch for high-signal cases) but cannot make a
determined `Read`+`curl`+`Grep` chain impossible — the `Bash` matcher narrows
the curl case, the audit tier and guidance prose cover the fuzzy remainder.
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
target was given), prints the welcome dashboard (see "Banner" — TTY-only,
before any status narration so the cards top the scrollback once the host
owns the terminal), loads
`internal/guidance.Load(project.Path)` for the base system-prompt content,
then assembles the final guidance via the pure `conductorGuidance(base,
focusName, extraNote, prefs, userPrefs string) string`: it appends a "This
session's project" section naming the focus project's registry alias (so the
brain knows what to pass as `project` on `dispatch`/`thread_status`/
`memory_save`; an empty `project` also resolves to this repo — see Task 4
above), then a note about any extra repos, then two learned-preference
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
between the two sections) and embedder-free, so guidance injection — the
entire application mechanism for `styx learn`'s output, see "Learning"
above — still works with ollama down; any store-open/read failure is
best-effort, narrated via `logStatus`, and yields `""` rather than blocking
the launch. It resolves the running binary via
`os.Executable()` (so the spawned Claude Code always shells back out to
*this* styx, not a stale `PATH` copy), and calls `ClaudeHost.Launch`. Once
Claude Code is running, it talks back to styx exclusively through the MCP
server it just configured (`styx mcp`, started as a subprocess by Claude
Code itself per the written config — see "MCP server" and "Conductor MCP
tools" below): `route`/`budget_status`/`channel_health`/`get_intel`/
`refresh_intel`/`recall` for the routing brain and memory, `dispatch`/
`thread_status` for delegating to persistent claude/codex/agy threads or local
ollama/MLX one-shots, and `memory_save`/`pipeline_run` for writing memories and running
the research/review/intel/auto/debug pipelines (`auto` alone is gated by
`internal/shipgate`). No code path in the launcher itself talks to a
provider API or the MCP protocol — it only shells out to the `claude` CLI
and writes a config file for it to read.

## MCP server (internal/mcpserver + cmd/styx/mcp.go + cmd/styx/mcp_conductor.go)

A transport-only JSON-RPC-over-stdio MCP server (`styx mcp`) exposing the
routing brain and the conductor dispatch surface as fourteen tools for MCP
hosts like OpenClaw or Claude Code: `route`, `budget_status`, `record_usage`,
`channel_health`, `get_intel`, `refresh_intel`, `recall`, `dispatch`,
`dispatch_parallel`, `thread_status`, `memory_save`, `pipeline_run`,
`rate_dispatch`, and `collect`. Pure stdlib, no provider SDK; stdout carries
the protocol, status stays on stderr. `cmd/styx/mcp.go` adapts tool args onto
`internal/router`, `internal/budget`, `internal/intel`, and `internal/memory`.

**Cancellable root context (no daemons).** `cmdMCP` opens `ctx, cancel :=
context.WithCancel(context.Background())` and `defer cancel()` before doing
anything else, then builds `d := newConductorDeps(a, ctx)` — this is the same
`ctx` `srv.Serve(ctx, os.Stdin, os.Stdout)` runs on. `Serve` blocks until the
host closes stdin (EOF); the deferred `cancel()` then fires, which tears down
every background WATCH goroutine spawned off `d.reg` (see "Background task
registry" below) — the detached agent subprocesses themselves survive
(`agent.DetachedRunner`; a cancelled watch returns `ErrWatchDetached` and the
task file stays `running` with the pid for the next lifetime to adopt).
There is no separate supervisor process — supervision is whichever `styx mcp`
is currently alive, matching the project's "no daemons" rule. Background
work's context is therefore always this one root, never a per-call context
from the tool invocation that spawned it.

**Startup task-state wiring.** Right after constructing `d`, `cmdMCP`
resolves `paths.TasksDir()`, `paths.EnsureDir`s it, and — narrating any
failure via `logStatus` — sets `d.reg.dir` and runs the startup scan (see
"Startup adoption" below): running-with-pid files go to
`d.adoptRunningTask` (live re-adoption), everything else to
`d.reg.adoptOrphans`, and the narration reports the three-way split —
re-adopted live / finished preserved / lost. On shutdown, `cmdMCP` cancels
the root context BEFORE `removeMirror`, so in-flight watches detach
(`ErrWatchDetached`, no outcome rows, no board Done frames) instead of
racing a post-removal mirror rewrite.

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
`pipeline_run` also emits a progress heartbeat every 60 seconds while a
pipeline is active, preventing host no-progress timeouts during a long silent
model turn. Heartbeats and research/debug stage narration share one
mutex-guarded monotonic counter, stop when the handler returns, and honor call
context cancellation.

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
set `Tool.Serial` and share a single lane (`pipeline_run`, `refresh_intel`)
— a capacity-1 channel, not a mutex, so a queued call (a) narrates
"queued: waiting for the running serial tool to finish" via ProgressFn when
the host asked for progress, (b) honors cancellation while waiting, and
(c) re-checks `ctx.Err()` after acquiring (the select picks randomly when
the lane frees and the ctx fires together) so a cancelled retry never runs
long after the host gave up on it.

**`route` v2 additive fields.** `routeResult` gained five fields that v1
consumers safely ignore (all `omitempty` except `blocked_by_budget`):
`classified_signals` (the signal slice actually used for routing — either the
caller's `signals` or, when omitted, whatever `signals.Extract` derived from
the task, so a consumer can see what drove the decision), `floor`, `tier_plan`
(`{acceptable, chosen, escalate_to}`), `blocked_by_budget`, and
`retry_after_s` (populated only when `blocked_by_budget` is true — the
smallest positive `RetryAfter` across the acceptable targets' channels, via
`minRetryAfter`, or 0 if unknown). Two value-shape decisions consumers must
respect:
- **`floor` is a bare capability-tier keyword** (`local` | `haiku` | `sonnet`
  | `opus`), never a `channel:model` string — it names a minimum rank on
  `signals.Tier`, not a specific target. `tier_plan.acceptable`/`chosen`/
  `escalate_to`, by contrast, ARE `channel:model` strings (or bare channel
  tokens) naming actual routing targets.
- **`channel_health.error_kinds` uses friendly, zero-filled keys** —
  `timeout`/`killed`/`rate_limit`/`server`/`other` — mapped from the raw stored
  `429`/`5xx`/etc. labels via `budget.healthKind`; a consumer can always index
  all five keys without a presence check.

**Four new tools.**
- `channel_health` — per-channel (or all five) circuit-breaker state,
  recent failure count, the zero-filled error-kind buckets above, and
  remaining cooldown seconds, read straight off the existing usage log (no
  new state). Backed by `budget.Tracker.ChannelHealth`.
- `get_intel(project, section?)` — returns the persisted per-project intel
  index (or one named section: `conventions`, `key_symbols`, `modules`,
  `file_tree`, `recent_commits`, `open_todos`) plus `stale`/
  `staleness_reason`. A read never rebuilds; a missing index reports
  `stale: true` with reason `"no index built yet"` rather than erroring.
- `refresh_intel(project)` — the deliberate write path: rebuilds the index
  via `intel.Build` (agy module/key-symbol summaries) and rewrites
  `.claude/context.md`.
- `recall(project, query, k?)` — returns decayed top-k project + global
  memory hits (`memory.Recall`, confidence × recency decay). Degrades loud:
  an unavailable local-Ollama embedder becomes a `channel.ClassifiedError`,
  never an empty result presented as success.

`get_intel`, `refresh_intel`, and `recall` all resolve their `project`
argument through `resolveProjectStrict`, which has no cwd fallback (an MCP
server's cwd is not the caller's project) and turns an empty/unknown project
into a `channel.ClassifiedError` rather than a silent default — the shared
cross-cutting contract for every project-scoped v2 tool. This differs
deliberately from the conductor tools' `managerFor` (see "Conductor MCP
tools" below): there, an empty `project` resolves to the server's launch-
directory project instead of erroring, because the conductor case matches
`pipeline_run`'s cwd-anchored model rather than the routing-brain tools'
always-explicit one.

## Conductor MCP tools (cmd/styx/mcp_conductor.go)

`dispatch` and `thread_status` give a frontier-brain MCP consumer (Claude
Code, per the conductor spec) a dispatch surface onto the same
`internal/agent` thread machinery the REPL uses, without going through the
REPL loop.

- `conductorDeps` (`a *app`, `gate *shipgate.Gate`, `emb memory.Embedder`,
  `reg *taskRegistry` — the background dispatch registry, nil-safe on every
  read path — `board *activity.Board` — one shared liveness board fed by every
  managed `Manager` (`Board: d.board`), so sync and background dispatches alike
  record activity — `mirror func() error` (Task 9) — a debounced disk-mirror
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
  `conductorTools(d)` returns seven tools: `dispatch`, `dispatch_parallel`,
  `thread_status`, `memory_save`, `pipeline_run`, `rate_dispatch`, and
  `collect`. (Deviation
  from the Task 8 brief, which put the board on the per-project `managed`
  struct: the board must exist at `newConductorDeps` time to thread into the
  registry, which is created before any `managed` — so it lives on
  `conductorDeps` and is shared into every Manager, mirroring how the REPL
  session owns one board across bound projects.)
- `conductorDeps.managerFor(alias)` lazily binds a project exactly the way
  `replSession.bind` does (`cmd/styx/repl.go`): opens `<memDir>/<projectID>.db`
  via `memory.Open`, loads `agent.LoadThreads(projectID)`, wires the
  claude/codex/agy adapters (`agent.NewClaudeAdapter/NewCodexAdapter/
  NewAgyAdapter`), the shared budget tracker, an ollama-backed `Summarize`
  closure for distill-and-restart, and per-CLI turn limits from
  `agentLimits(routing)` (`cmd/styx/agent_limits.go`) plus the
  `agent.DefaultFirstEventTimeout` spawn watchdog — backstop/stall semantics
  per "Agent threads". Resolution: an **empty alias resolves to
  the server's cwd project** via `resolveGlobalTarget("")` — the launcher
  starts `styx mcp` in the launch directory, so cwd IS the caller's project
  for the conductor, matching `pipeline_run`'s own cwd resolution. A
  **named alias resolves strictly**, no fallback, via
  `target.Resolve(target.Spec{Alias: alias})`. Either way, a resolution
  failure is wrapped as `resolve project %q: %w (registered projects: %s)`
  via the `registeredProjectNames()` helper (`config.LoadProjects()` joined
  by name, or `"none"`) — unlike a CLI invocation, an MCP consumer can't
  "pass --dir" or "cd into a repo", so the error lists the registry instead
  of suggesting shell remedies.
- `dispatch(project?, thread?, cli, message, model?, risk, extra_roots?,
  confirm_token?, background?, timeout_minutes?, stall_minutes?)` — `cli` is
  one of `claude|codex|agy|ollama|mlx`; `timeout_minutes` optionally caps
  this one dispatch's wall clock (`DispatchSpec.Timeout`) — hangs are
  already caught by stall detection, so it exists to bound tasks the
  conductor wants stopped even while still active (on unix, soft by up to
  the kill grace: the agent gets SIGTERM + up to 60s to flush before the
  group SIGKILL; negative values are rejected); `stall_minutes` overrides
  the no-output stall cap for one dispatch (`DispatchSpec.Stall`; negative
  disables stall detection for legitimately silent work — the escape hatch
  that keeps a >15m-silent task from being killed, re-dispatched via the
  resume note, and killed again). Limit args a dispatch would silently
  ignore are rejected loudly (`checkAgentLimitArgs`): agy has no event
  stream, so `stall_minutes` on an agy dispatch is an error, as is a
  negative `timeout_minutes`.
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
  `{cli, text}`. For registry-spawned dispatches (awaited, background, and
  parallel alike) `dispatchMeta.Start` is re-stamped at `runFn` entry, so
  `duration_s` is run-only; queue wait is reported separately as `queued_s`
  (`queuedSeconds`, `Started−Created`, still-queued time while live) on
  every `collectOne` payload. `finishDispatch` backfills an empty
  `meta.Model` from `TurnResult.Model` (the host-sensed actual model — see
  "Host-session sensing" under Agent threads) in both the result map and
  the outcome row. `cli: mlx` follows the same synchronous one-shot accounting
  path through `a.channels["mlx"]`; an empty model resolves to the MLX
  adapter default. Neither local one-shot is accepted by `dispatch_parallel`
  or as a background dispatch, and both **reject** `timeout_minutes`/
  `stall_minutes` (`checkOneShotArgs`) — those bound agent turns, and an
  ignored argument is unobservable to the conductor.

  Otherwise the call routes through `managerFor` and builds one shared
  `spec := agentDispatchSpec(in, model)` — the single constructor (also used
  by `dispatch_parallel`, so neither path can silently drop the overrides)
  that renders `timeout_minutes`/`stall_minutes` into `DispatchSpec.Timeout`/
  `.Stall` alongside `{Thread, CLI, Model, Message, ExtraRoots, ReadOnly}` —
  consumed by both forks below.

- **Awaited by default — spawn + observe (spec: awaited-dispatch, superpowers
  2026-07-08).** This is the governing behavior: `background` absent/`false`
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
  `collectOne` shape returns inline, shaped by `awaitedResult`:
  `{task_id, status: "done", thread, cli, text, tokens_in, tokens_out,
  model, duration_s, queued_s}` for success (a superset of the old sync result that
  now always carries `task_id`), and the **structured timeout payload**
  `{task_id, status: "timeout", error, timeout_phase, note, thread, cli}`
  for a timeout — the task was just claimed, so flattening it to an error
  string would discard the resume note for good. Plain task errors still
  surface as the tool error (`finishDispatch`'s wrapped
  `dispatch <cli>: %w` string). **Cancellation detaches.** If the call's `ctx` is cancelled
  mid-await (host Esc → `notifications/cancelled`, per-call cancellation
  wired in Task 1; or the server's EOF drain), `awaitTasks` returns
  `{Detached: true}` without claiming anything, and the handler returns
  `{detached: true, task_id, note}` — the task keeps running unclaimed on
  the registry's root context and stays fetchable via `collect`; the work
  itself is never lost, only the in-call observation of it. A nil `d.reg`
  (registry unavailable) is rejected loudly rather than silently falling
  back to a direct `Dispatch` call.
  **Every dispatch completion — a local one-shot branch, the awaited
  fork, and the background fork alike — appends one `budget.Outcome` row**
  via `(*Tracker).RecordOutcome` (see "Budget tracker" `outcomes` table):
  CLI, resolved model, risk, wall-clock duration, real token counts, and
  `Signals` (routing signals extracted from the raw message via
  `dispatchSignals` → `signals.Extract("dispatch", []string{message},
  config.Project{})`, comma-joined — recorded for learning, not routing,
  since the conductor picks the cli explicitly). `ErrorKind` is `""` on
  success, else the channel's `channel.ClassifiedError.Kind` when the
  dispatch error wraps one, else `"other"` (`outcomeErrKind`). As with the
  budget-event record above, an outcome-record failure is narrated via
  `logStatus` and never fails an otherwise-completed dispatch — this is
  the plan's one sanctioned soften of "never swallow errors". Awaited
  outcome rows now carry a non-empty `TaskID` with `Background: false`
  (distinguishing them from `background: true` rows, which carry both
  `TaskID` and `Background: true`) — before this task only background rows
  ever set `TaskID`. Post-dispatch bookkeeping (append the outcome row,
  wrap a dispatch error as `dispatch %s: %w`, or shape the success result
  map) is the shared `(*conductorDeps).finishDispatch(ctx, dispatchMeta, res
  agent.TurnResult, dispatchErr error) (map[string]any, error)` method —
  built from a `dispatchMeta{ProjectID, Thread, CLI, Model, Risk, Signals,
  TaskID, Background, Start}` struct assembled before either fork's
  `Manager.Dispatch` runs. `finishDispatch` is the one function every task
  completion (awaited or background) shares — reused verbatim, not
  reimplemented.
- **`background: bool`** — `dispatch` takes an optional `background`
  argument. `true` spawns the same kind of `taskRegistry` task as the
  awaited path above (same `spec`, same `d.reg.Spawn` call) but skips the
  observer entirely, returning `{task_id, thread, cli, status}` immediately
  instead of waiting for the turn to finish; `collect` (Task 8) later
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
     which (right after `meta := dispatchMeta{...}` and `spec :=
     agentDispatchSpec(in, model)` are assembled) the background fork's `runFn(bctx,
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
  (Task 7) reads this same store. All other kinds keep writing through
  `managerFor(project).mem.Add` with `scope` defaulting to `"project"`.
  Every write uses `Source: "conductor"`, `Confidence: 0.9`. Returns
  `{saved, id}`.
- `pipeline_run(pipeline, arg?, confirm_token?)` — `pipeline` is one of
  `research|review|intel|auto|debug|ship`; an unknown value is rejected
  **before** the ship gate so it errors loudly regardless of gate mode. `auto`
  (which ships: branch→push→PR) and standalone `ship` then run the same
  `internal/shipgate` handshake as `dispatch` risk=ship, keyed
  `"pipeline:auto"` and `"pipeline:ship"` respectively — denied gates return
  the raw `shipgate.Result` for the brain to relay. The original five calls
  mirror the REPL's `pipelines` map (`cmd/styx/repl.go` around line 625), with
  standalone ship added through the shared CLI function: `research`
  → `cmdResearch(ctx, d.a, prog, []string{arg})` then, on success,
  `indexNewestBrief` into the project's memory store (best-effort like the
  REPL's entry; failures are narrated via `logStatus`, never fail the
  completed research); `review` → `cmdReview(ctx, d.a, nil)`; `intel` →
  `cmdIntel(ctx, d.a, []string{proj.Name})`; `auto` → `cmdAuto(ctx, d.a,
  []string{arg})`; `debug` → `cmdDebug(ctx, d.a, prog, []string{arg})`, then
  best-effort indexes the newest report; `ship` → the shared `runShip(ctx, d.a,
  []string{arg})` helper, publishing the cwd branch's committed work through
  the same validated drafting and execute path as the CLI verb. The ship
  result additionally includes `pr_url` (empty when no PR exists) and
  `metadata_errors` so graceful publication degradation is visible to the MCP
  caller. All six pipeline
  commands now take the caller's context as their first parameter (CLI paths
  pass `context.Background()`; the REPL
  passes its per-command ctx) — the handler passes its per-call ctx so a
  host cancel actually kills the drafter/critic subprocesses via
  `exec.CommandContext` instead of leaving a zombie pipeline burning
  subscriptions with the Serial lane held. `prog` is `d.a.progress` unless
  the host sent a `progressToken`, in which case it is a `progress.New`
  tracker over `progressFnWriter` — an `io.Writer` that turns each non-TTY
  narration line ("Round 2/6: critiquing draft") into a
  `notifications/progress` message, so a 20-minute research run no longer
  looks identical to a hang. `cmdResearch`'s completion lines ("✓ Brief
  saved", "Status:") moved from `fmt.Printf` to `logStatus` — status
  narration belongs on stderr, and in MCP mode stdout is the protocol. Where the
  REPL uses its focused project, `pipeline_run` uses the server's **cwd
  project** via `resolveGlobalTarget("")` (the launcher starts `styx mcp`
  in the project dir) — the same resolution research/review/auto perform
  internally. The project-scoped tools (`dispatch`, `thread_status`,
  `memory_save`) now match this: their shared `managerFor(alias)` resolves
  an empty alias to the same cwd project via `resolveGlobalTarget("")`,
  while a named alias still resolves strictly (no fallback) via
  `target.Resolve`; `managerForProject` binds an already-resolved project
  for the research/debug indexing step. On success returns `{pipeline, done:
  true, note}` pointing at `styx/research/`, `styx/debug/`, and `styx/plans/` for
  artifacts; the ship result also carries `{pr_url, metadata_errors}`.
- `rate_dispatch(thread_or_task, ok, note?)` — stamps a rating onto the
  **most recent matching outcome row** (by thread name or background task
  id) via `(*budget.Tracker).RateOutcome`, feeding the future `styx learn`
  loop. Rejects an empty `thread_or_task` before calling the tracker (a
  plain error, not a tracker round-trip); `RateOutcome` itself errors loudly
  on an unknown ref too, so there's no silent no-op. `ok: true` writes
  `Rating: "good"`, `false` writes `"bad"`; `note` is freeform and optional.
  Guidance baked into the tool description: rate only notable outcomes, not
  every dispatch. Returns `{rated: true, outcome_id, target}`.
- `collect(task_id?, wait?, timeout_s?)` — the read side of async dispatch,
  backed by the shared `collectOne(reg *taskRegistry, tk bgTask)
  map[string]any` helper. The optional fields are additive; omitting `wait`
  preserves the original cheap read exactly:
  - **Non-waiting with `task_id`**: `d.reg.Get(task_id)` first — an unknown id
    is a loud `fmt.Errorf`, never a silent empty result. Live tasks
    (`taskQueued`/`taskRunning`) return `{task_id, status, elapsed_s,
    queued_s}`
    (`elapsed_s` since `Created`, rounded to 0.1s) plus `queued_behind` when
    the task names a specific blocker; nothing is claimed. Terminal tasks
    are **claimed as a side effect of being collected**: `taskDone` returns a
    fresh map seeded with `task_id`/`status: "done"` and every key copied
    from `tk.Result` plus `queued_s`; `taskError`/`taskOrphaned` return
    `{task_id, status, error, thread, cli, queued_s}` and likewise claim;
    `taskTimeout` returns the same shape plus `timeout_phase` and the phase/CLI/evidence-keyed `note`
    (`timeoutNote`, see "States" below). Claimed tasks stop appearing in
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
    `Get`/`Snapshot`/`Claim` operations, so it cannot hold the shared pipeline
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
  risk, thread?, project?, model?, extra_roots?, timeout_minutes?,
  stall_minutes?} specs (the limit overrides carry the same semantics and
  validation as `dispatch`: negative stall disables, negative timeout and
  agy+stall are rejected per entry), each spawned as a
  registry task (read risk runs concurrently; ordering rules queue
  collisions), observed by the same awaiter as `dispatch`. Per-task failures
  (validation, budget, agent error) are per-entry results — the call errors
  only on malformed arguments. Cancellation detaches all spawned tasks.
  read|edit only; ship and ollama stay single-dispatch.
- **Piggyback (Task 9)** — `withBackgroundStatus(tools []mcpserver.Tool, reg
  *taskRegistry) []mcpserver.Tool` (`cmd/styx/mcp_tasks.go`) is the single
  decoration point that keeps background work from being forgotten. It wraps
  the complete `append(mcpTools(a), conductorTools(d)...)` set and, after a
  successful handler call, attaches two deliberately separate fields:
  `liveStatusLine()` supplies routine queued/running summaries under `"bg"`,
  while `doneStatusLine()` supplies unclaimed terminal work under
  `"background_done"` as a loud block such as `DONE: t3 (codex, thread
  windows-impl) — call collect` (error/timeout/orphan states are named after
  the id).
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

`taskRegistry` is the in-memory, mutex-guarded heart of async dispatch (B1):
it owns every background task of one `styx mcp` process and enforces the cap
and ordering rules that keep background work from racing a project's own
stateful sessions. Task 5 lands the registry itself (cap, ordering,
collect/claim); Task 6 wires the state-file mirror (`writeTaskFile`) and
startup orphan adoption; Task 7 wires the `dispatch(background: true)` tool
surface on top (see "Conductor MCP tools" above) and `cmdMCP`'s startup
sequencing — constructing the registry on the server's cancellable root
context, registering `r.dir`, and calling
`adoptOrphanedTaskFiles`/`adoptOrphans` before serving (see "MCP server"
above); `collect` (Task 8) is the read side that surfaces `Get`/`Claim`
results to the caller.

- **States** — `taskQueued` ("queued"), `taskRunning` ("running"),
  `taskDone` ("done"), `taskError` ("error"), `taskTimeout` ("timeout"),
  `taskOrphaned` ("orphaned"). Queued/running are "live"; the rest are
  terminal and stay visible in `Snapshot` and `doneStatusLine` until claimed.
  `execute` classifies a failed run via `agent.AsTimeout`: turn-timeout kills
  land in `timeout` with the phase (`spawn|stall|deadline`) stored on
  `bgTask.TimeoutPhase` and persisted as `timeout_phase` in the task file.
  The states differ in recovery, and `collect`'s note (`timeoutNote(cli,
  phase, sawOutput)`) tells the truth per phase, CLI, and evidence: a
  stall/deadline kill on a resume-capable CLI preserves the session and
  workspace, so the note says dispatch to the same thread to *resume* (and
  to check the workspace for finished work); an evidence-clean spawn kill
  ran nothing, so the note says re-dispatch — there is no session to
  resume; a spawn kill that SAW output (`TimeoutSawOutput`, from
  `TimeoutError.SawOutput` — protocol drift) may have done real work, so
  the note says check the workspace before re-dispatching; an agy kill has
  no resumable session (PlainAdapter), so the note points at the surviving
  workspace only. The payload also carries `timeout_phase`; both phase and
  evidence persist to the task file (`timeout_phase`,
  `timeout_saw_output`). `mcp_await`'s `taskHeartbeat` renders the state as
  `⏱ timeout` (`taskLine` prints the plain state word). Adoption resolves the manager by the persisted stable
  `ProjectID` (`managerForID`), never the alias — and files owned by
  another LIVE server (`owner_pid` probe) are left entirely alone, so two
  concurrent servers never double-supervise one turn. See "Startup
  adoption" for the categories and the three-way startup narration.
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
  never a per-call context from the tool invocation that spawned it. Tasks
  therefore survive the `dispatch` tool call returning (the whole point of
  async dispatch). When the root context ends, only the WATCH dies: the run
  fn's `Manager.Dispatch` returns `agent.ErrWatchDetached`, `execute`
  recognizes it and leaves the task `running` on disk instead of failing it
  — the detached subprocess keeps working, adoptable by the next lifetime.
  There is no separate daemon or supervisor process; supervision belongs to
  whichever `styx mcp` currently runs, matching the "no daemons" rule.
- **Claim semantics** — a finished task (done/error/timeout/orphaned) stays
  unclaimed until `Claim(id)` sets `Claimed = true`; `doneStatusLine` lists
  only unclaimed terminal tasks as a distinct `DONE: ... — call collect`
  notice, so once the caller has read a result it stops resurfacing on every
  object-shaped tool response. `run` errors are never swallowed: a failed
  task's `Err` carries `err.Error()`, surfaced through `Get`, `Snapshot`,
  `collectOne`, and the error-labelled done notice.
- **No sync bypass — every dispatch goes through the registry.** The
  `Busy(projectID, thread, risk)` guard that used to let a *synchronous*
  `dispatch` call check for a colliding live background task and error
  loudly (`thread %q is busy with background task %s`) is gone (removed by
  the awaited-dispatch task, superpowers 2026-07-08): since `dispatch`
  awaits by default via `Spawn` + `awaitTasks` (see "Conductor MCP tools"
  above), a thread or project-write collision now hits the same
  `conflictLocked` ordering rules a `background: true` collision always
  did, and **queues** rather than erroring. There is no longer a
  synchronous caller that bypasses the registry to check.
- **Nil-safety** — `Get`, `Claim`, `Snapshot`, `liveStatusLine`, and
  `doneStatusLine` are all safe to call on a nil `*taskRegistry`
  (zero-value+false / no-op / nil slice / `""` respectively), so callers
  don't need a separate "is async enabled" check.
- **State-file mirror (crash honesty AND resumption)** —
  `persistLocked` mirrors task state to `r.dir` via `writeTaskFile` on every
  `Spawn`/completion/`Claim` when `r.dir != ""` (`""` in most unit tests, so
  persistence is skipped there; a nil `detachIO` then also keeps those
  dispatches attached). `writeTaskFile` writes `<dir>/<run-id>.json`
  atomically (tmp + rename under `os.Rename`) and is best-effort: a
  marshal/write/rename failure is narrated via `logStatus` and never fails
  the task — the in-memory task is always authoritative during a live
  process. The file carries the task's full collect payload — the result
  map for done tasks, the error string, timeout phase/evidence — plus the
  detached adoption seed (`pid`, `output`, `stderr` stream files under the
  same dir, `signals` for the adopted completion's outcome row), so a
  finished-but-uncollected task now SURVIVES a crash and a running one is
  re-adoptable; only work that never produced anything is a reported loss.
- **Startup adoption** — `adoptOrphanedTaskFiles(dir, maxClaimedAge)` scans
  `dir` once at `styx mcp` startup (wired in Task 7's `cmdMCP`, using
  `paths.TasksDir()`). Fully-reconstructible unclaimed files survive the
  restart AS THEMSELVES: `timeout` (state/error/phase persisted), `error`
  (the error string is the payload), `done` with a persisted result, and —
  the live case — `running` with a pid, which `cmdMCP` hands to
  `(*conductorDeps).adoptRunningTask`: `(*taskRegistry).adoptRunning`
  inserts it as a RUNNING `o<n>` entry (bypassing queueing and the cap —
  the subprocess already holds its resources) and starts an adopt-watch run
  fn that drives `Manager.Dispatch` in adopt mode over the persisted
  pid/output/stderr, re-arming turn limits from the persisted start time
  and finishing through the normal `finishDispatch` bookkeeping (outcome
  row with the persisted `signals`). A dead pid resolves immediately — to
  the recovered result when the output file holds one, or a
  died-without-result error. Only genuinely lost states — `queued` (never
  started), `running` without a pid (pre-detach files), `done` without a
  persisted result — flip to `taskOrphaned` on disk (best-effort
  tmp+rename, narrated via `logStatus` on failure; the orphan is still
  returned in-memory so the next scan retries the flip), with `Err`
  explaining the loss so the caller knows to re-run the work.
  `(*taskRegistry).adoptOrphans(files)` inserts the passive files as
  `o<n>` entries (numbering shared with `adoptRunning`); `cmdMCP` narrates
  the split — re-adopted live / finished preserved / lost. An unclaimed orphan file keeps resurfacing on every scan
  until something calls `Claim` on it; claiming re-persists the file so it
  stops. Claimed files whose `Finished` timestamp is older than
  `maxClaimedAge` (7 days, wired in Task 7) are pruned (`os.Remove`) during
  the same scan — claimed files are never orphans, only prune candidates.

**Awaiter (`cmd/styx/mcp_await.go`).** Awaited dispatches and blocking
`collect(wait:true)` calls share one observer: `awaitTasks` checks the
registry every second until every fixed awaited id is terminal, streaming one
compact progress line per change (per-task heartbeats from the activity board
in Render vocabulary — ▸ / ⚠ / ✓, ⏱ for `taskTimeout` — plus ✗ for an awaited task that finished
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
signals while keeping the watcher's prompt small. `Recent(label)` continues
to derive the original `[]string` view, while `RecentEvents(label)` returns a
copied timestamped view in oldest-first order. `Done(label, elapsed, outcome)`
marks an agent finished with its total elapsed time and terminal outcome —
`OutcomeOK`/`OutcomeError`/`OutcomeTimeout` constants; `""` (legacy) reads as
OK — because a finished agent is not necessarily a successful one. `Snapshot()`
returns an `[]AgentState` (`Label`, `Last`, `LastAt`, `Done`, `Outcome`,
`Elapsed`, `Recent`) in first-seen order and carries the timestamped events
internally for classification. The disk `mirrorFile` gains only an
`outcome,omitempty` field per state (absent = OK), so pre-outcome mirrors
stay loadable and old readers ignore the new key; richer recent events never
leave memory. `Render` shows a finished agent as `✓ done (<elapsed>)`,
`✗ failed (<elapsed>)`, or `⏱ timeout (<elapsed>)` by outcome, so `styx
watch` and `collect` can no longer disagree about whether a task succeeded.
Only `OutcomeOK` and `""` render ✓ — an outcome `Render` doesn't know (a
future value, a corrupted mirror) fails closed as `✗ <outcome> (<elapsed>)`
rather than masquerading as success.
Labels are opaque keys: the
`agent.Manager` writes project-namespaced ones (`agent.BoardLabel` →
`"<projectID>/<thread>"`) so the single board shared across projects never
collides; `activity.Render` strips the `"<projectID>/"` prefix (via
`displayLabel`) so `/watch` and the live renderer show the bare thread name. `SetWatcherNote`/
`WatcherNote` hold the ollama watcher's latest health read as a single
string. **Wiring (Task 8):** both the REPL session and the conductor own one
`Board`, injected into every `agent.Manager` (`Manager.Board`) so every turn
records liveness; the REPL exposes it via `/watch` and an inline parallel-
dispatch heartbeat, the conductor via the piggyback bg line and its own
watcher goroutine (see the `repl.go` and "Conductor MCP tools" sections).

**Ollama watcher** (`Watcher`): a best-effort background goroutine that
periodically checks cross-agent activity and writes health observations back
to the board via `SetWatcherNote`. `Watcher{BaseURL, Model, KeepAlive, Board,
Interval, Stall}` configures the endpoint, chat model, construction-time
`[ollama].keep_alive`, target board, poll cadence (0
defaults to 15s), and mechanical idle threshold (0 defaults to
`DefaultStall`). Both conductor and REPL wire `Stall` from the already-existing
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

**Live renderer** (`LiveRenderer`): a TTY-aware refresh loop that repaints
the board in place on a ticker. `NewLiveRenderer(w io.Writer, b *Board, stall
time.Duration)` builds a renderer targeting writer `w`, reading from board
`b` with stall timeout `stall`. On a TTY it uses ANSI cursor movement to
clear previous frames in place (`\033[<n>A` to move up n lines, `\r\033[K` to
clear each line); on a non-TTY (e.g., a buffer) it appends frames (quiet
cadence for logging). `Start()` begins a repainting goroutine that calls
`paint()` every second until `Stop()`. `paint()` is the single testable frame
method: it snapshots the board, renders it via `Render`, acquires a mutex to
serialize writes, and updates a counter tracking lines painted for next-frame
cursor repositioning. `Stop()` closes the internal stop channel, waits for
the goroutine to exit, and paints a final frame; a `sync.Once` (`stopOnce`)
guards the close so a second `Stop()` call — or a `Stop()` before `Start()`,
where `l.stop` is still nil — is a safe no-op instead of a
close-of-closed-channel panic (`TestLiveRendererStopTwiceDoesNotPanic`).
Tests set `lr.now` to a fixed clock for deterministic rendering and call
`paint()` directly against a buffer (non-TTY, so no ANSI codes), asserting
the rendered output contains expected content.

**Disk mirror + `styx watch` (Task 9, `mirror.go`, `cmd/styx/watch.go`):** a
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
the writer (a REPL session or the `styx mcp` conductor) and the reader (a
`styx watch` process in another terminal) must independently compute the same
path, with no message passed between them. `newREPLSession(a, repos...)` has
*two* seed-resolution paths and both must be matched:

- With an explicit repo arg (`styx repl otherRepo`), `seed` resolves via
  `target.Resolve(target.Spec{Alias: repos[0]})` — by registered name/prefix/
  path, **not** the process's cwd — and the mirror is keyed on `seed.ID`.
- With no repo arg (bare `styx repl`), `seed` resolves via
  `resolveGlobalTarget("")` (the process's cwd), matching `newConductorDeps`'s
  identical `resolveGlobalTarget("")` call (the server's launch-directory
  project, per `managerFor`'s existing cwd convention).

Either way `seed` (not the mutable `s.focus`, which `/focus` can move to a
different bound repo mid-session) is resolved once, before the session
struct exists, so the mirror path never drifts under a running session.

`cmdWatch` (`cmd/styx/watch.go`) mirrors both branches via a small helper,
`watchProjectID(args []string)`: a non-empty first positional arg resolves
through the identical `target.Resolve(target.Spec{Alias: args[0]})` call the
REPL's explicit-repo path uses, so `styx watch otherRepo` agrees with a
`styx repl otherRepo` session launched from *any* directory; with no args it
falls back to the same `resolveGlobalTarget("")` cwd resolution as the bare
REPL and the conductor. `watchMirrorPath(args)` joins that ID onto
`paths.StateDir()/watch/<id>.json`. (An earlier version of `cmdWatch` always
called `resolveGlobalTarget("")` regardless of arguments — silently
mismatching a `styx watch otherRepo` invocation against an explicit-repo REPL
session; `watchProjectID` closes that gap and is covered by
`TestWatchProjectIDMatchesREPLAliasResolution` /
`TestWatchProjectIDNoArgsMatchesCwdResolution` in `cmd/styx/watch_test.go`.)

Writers call the throttle from the dispatch event path: the REPL's
`printEvent` (every streamed event) and, for the quiet parallel fan-out
(where `onEvent` is `nil` and `printEvent` never fires), a dedicated
one-second ticker (`startMirrorTicker`) bracketing the `LiveRenderer` span.
The conductor calls it from every `dispatch` task's `runFn` closure —
awaited and background spawns alike now route through the registry, and
each brackets its `Dispatch` call with explicit `d.mirrorNow()` calls before
and after. A mechanical pulse goroutine
in the conductor (`conductorDeps.pulse`, 1s tick) refreshes the throttled
mirror whenever any agent or task is live and writes one unthrottled final
frame on the live→idle transition — `styx watch` is live mid-run for
background and awaited dispatches alike, with no ollama dependency. (This
closes the Task-9 deferred limitation from the 2026-07-07 observability
plan.) `cmdWatch` is a read-only loop:
resolve the project via `watchMirrorPath(args)`, `ReadMirror` it, clear the
screen, render via `activity.Render(states, note, stall, time.Now())`, sleep
~1s, repeat; a missing mirror (`errors.Is(err, fs.ErrNotExist)`) prints `(no
live activity …)` and returns nil rather than erroring. `stall` comes from
`watchStallThreshold()`, a pure `config.LoadRouting()` TOML parse (no
`loadApp()`/sqlite wiring) that returns `routing.Watch.StallThreshold()`, so
a cross-process `styx watch` flags stalls at the same configured threshold
as the in-process REPL `/watch` and inline `LiveRenderer` (both of which read
`routing.Watch.StallThreshold()` too) instead of always using
`activity.DefaultStall` (90s); a missing or unparsable routing.toml falls
back to `activity.DefaultStall` silently, since `watch` is a read-only viewer
that must keep working without a config. Because `cmdWatch` never calls
`loadApp()` (no routing/budget/sqlite wiring beyond that one pure TOML
parse), `watch` is registered in `cmd/styx/dispatch.go`'s pre-`loadApp`
switch, alongside `runs`.

**Mirror cleanup on session end:** both writers remove their mirror file when
they stop, so a later `styx watch` shows the `(no live activity …)` nudge
instead of replaying the last session's final frame. The REPL's `cleanup()`
(`cmd/styx/repl.go`, run via `defer` in both the interactive and one-shot
dispatch paths) does `os.Remove(mirrorPath)` after closing bound bundles,
using the exact path captured when `s.mirror` was built; `fs.ErrNotExist` is
ignored (nothing to clean up), any other error is narrated via `logStatus`
and never fails cleanup. The conductor mirrors this: `conductorDeps` carries
`mirrorPath` alongside `mirror`, and `cmdMCP` (`cmd/styx/mcp.go`) calls
`d.removeMirror()` right after `srv.Serve(...)` returns, before propagating
its error — so the file is gone whether the server exits cleanly or the host
closes stdin.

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

## Secrets (internal/config/secrets*.go)

`internal/config/secrets.go` is the portable front: name validation, the
`ErrSecretNotFound` / `ErrSecretsUnsupported` sentinels, `SecretStoreName()`,
and the public `Secret`/`SetSecret`/`DeleteSecret` API, which delegate to
per-OS backends. `secrets_darwin.go` talks to the macOS Keychain via the
`security` CLI (service `styx`); `secrets_windows.go` talks to the Windows
Credential Manager via `danieljoos/wincred` (pure Go, target prefix `styx/`);
`secrets_other.go` fails every call with `ErrSecretsUnsupported` — secrets are
**never** written to disk or env as a fallback. Each backend defines a
`secretStore` name constant ("macOS Keychain" / "Windows Credential Manager" /
"") surfaced by `SecretStoreName()`.

The `migrate-secrets` verb moves plaintext env vars out of shell rc files into
the platform store; it errors immediately (`ErrSecretsUnsupported`) on
platforms with no store, and its prompts/summary name the platform store. For
each secret-shaped export (matching
`_API_KEY|_TOKEN|_SECRET`), the verb prompts the user to confirm, stores the value
in the platform store, **deletes the line entirely** from the rc file (no commented copy;
removal is per-occurrence — a declined duplicate of an identical line survives),
writes a one-time `<rc>.styx-bak` backup (0600) if not already present, and sets
the rc file to 0600 perms (atomic tmp+rename). After successful migration, prints
a note that old values may survive in shell history and Time Machine — users
should rotate the migrated keys.

## On-disk layout

```
~/.config/styx/routing.toml                 routing rules + caps (user-edited)
                                             plus brain/tier defaults for REPL routing
~/.config/styx/models.json                  model discovery cache timestamp + results
~/.config/styx/projects.toml                project registry (auto-managed)
~/.config/styx/state/usage.db               sqlite usage log (WAL + busy_timeout)
~/.config/styx/state/memory/<id>.db         per-project memory sqlite
~/.config/styx/state/memory/global.db       shared cross-project memory
~/.config/styx/state/audit/<id>/*.jsonl     per-session REPL audit trails
~/.config/styx/state/threads/<id>.json      agent-thread state
~/.config/styx/state/tasks/<run-id>.json    background-task state mirrors (crash honesty)
~/.config/styx/state/intel/<id>/index.json  per-project codebase intel
<project>/.claude/context.md                rendered intel (Claude Code loads it)
<project>/.styx/runs/<run-id>/state.json    pipeline state
<project>/styx/research, styx/debug, styx/plans
                                             briefs + debug reports + plans (per-project config)
<project>/styx/dead-code                    dead-code verification reports (fixed pathway dir)
<project>/styx/map-impact                  impact-map reports (fixed pathway dir)
<project>/styx/cross-repo                  guarded multi-root link reports (fixed pathway dir)
```

## Testing conventions

Table-driven tests with `t.Run`; `httptest` fakes for ollama; channel/router
tests use in-memory stubs (`BudgetSource`, fake channels); `testdata/` holds
fixtures (`routing/`, `brain/`, plus `fakeagent` once agent threads land).
`TestRoutingAccuracy` is env-gated behind `STYX_BRAIN_IT=1` and runs the real
local ollama brain against `testdata/brain/utterances.json` (192 labelled utterances, 8 also
carrying a `want_risk` label); it reports routing accuracy, risk-emission accuracy, and a folded
gate accuracy, and should be run only where ollama is up and the brain model (`qwen2.5-coder:7b`) is
pulled. `make test` = `go test ./...`.
It is the **canonical** routing-accuracy gate. For fast prompt iteration only,
`eval/promptfoo/` holds a byte-faithful promptfoo harness (dev tool, run via
`npx`, no `go.mod` deps) that replicates the brain's `/api/chat` request and the
gate's match logic and generates its tests from the same `utterances.json` — so
it can't disagree with the gate. `eval/promptfoo/braindump` regenerates the
harness's code-mirrored artifacts from `cards.go`/`action.go`/`prompt.go`; rerun
it after editing those so the eval never drifts.

`e2e/` (build tag `e2e`, run via `make e2e`) is the regression net: it builds
`./bin/styx`, then drives a real `styx mcp` subprocess over stdio JSON-RPC
exactly as a conductor would — `initialize`, `tools/list`, `tools/call` for
`route`/`budget_status`/`dispatch`/`thread_status` — with `testdata/fakeagent`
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
possibly-absent local ollama, and no real AI-CLI calls. `TestLearnScorecardSeesDispatchOutcomes` closes the
learning loop across two separate processes sharing one isolated config: a
`dispatch` call over the `styx mcp` subprocess writes an outcome row to the
isolated `usage.db`, then a second, independently-spawned `styx learn
--scorecard` process — with `HOME`/`XDG_CONFIG_HOME`/`PATH` reconstructed from
`filepath.Dir(proj)` to match the server's env — reads that same db and
renders the aggregated `claude × trivial: 1/1 clean` cell (a message ≤50
chars tags the `trivial` signal); no ollama is involved since `--scorecard`
is the deterministic aggregation layer. `TestLiveSmoke` is
skipped unless `STYX_E2E_LIVE=1`, in which case it runs `styx doctor` and a
live ollama one-shot dispatch through the real routing brain model — meant to
be run manually and rarely, since it consumes real quota/local resources.

## Planned work

Checkpoint B dogfooding and later safety/provenance/trust hardening are tracked
in `docs/superpowers/plans/2026-06-12-styx-repl-orchestrator.md`.
