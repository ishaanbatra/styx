# Styx Chat CLI — Design (Architecture A: styx-native chat)

**Date:** 2026-07-24
**Status:** Approved direction (user decision 2026-07-24); implementation not yet planned
**Extends:** `2026-06-12-styx-repl-orchestrator-design.md` (persistent threads, thin REPL)
**Evidence base:** `styx/research/20260724-143000-handoff-mechanics-test-matrix-verified-locally.md` (all mechanics claims below marked *verified* were empirically confirmed on Claude Code 2.1.218 / Codex 0.144.6), plus the 2026-07-23 research briefs.

## Vision

`styx chat` is a host-sticky conversational CLI: the user talks to **styx**,
and styx drives one persistent session on ONE host CLI (claude or codex)
underneath. The host never changes unless explicitly commanded. When the host
session's context crosses a per-host threshold, styx hands off invisibly — a
fresh session seeded with a handoff summary — and the conversation continues.
Claude Code's remote control (`/rc`) keeps working via relay.

This is **Architecture A** (styx-native). The alternative — wrapping the
host's interactive TUI under a PTY ("Architecture B") — was explicitly
rejected: it is terminal-only (useless for the planned GUI), requires fragile
raw-mode keystroke interception, and reduces styx to a launcher. A's core
(session management, headless host-driving, handoff, context polling) is the
shared engine for the chat CLI, the future desktop GUI, and the REPL
orchestrator.

## Core model

- **One conversation = one persistent host session.** Styx holds the
  `session_id` (claude) / `thread_id` (codex). The transcript file on disk is
  the conversation; processes are ephemeral.
- **One turn = one short-lived headless invocation** (*verified: resume
  appends to the same transcript and carries full context*):
  - claude: `claude -p --resume <sid> --output-format stream-json "<msg>"`
  - codex: `codex exec resume <tid> --json --skip-git-repo-check "<msg>"`
  Output streams to the user as it arrives. No long-running host process
  exists between turns.
- **Host-sticky.** Routing table and budget degradation do NOT move a chat
  conversation between hosts. Only an explicit user command switches, which
  starts a new host session seeded with a handoff summary.
- **Token cost parity** (*verified*): headless resume hits the same prompt
  cache as a live TUI (`cache_read_input_tokens` observed on resume).
  Implementation rule: resume with identical settings every turn (same model,
  same system-prompt-affecting flags) to keep the cache prefix stable. The
  accepted tax of A is per-turn process spawn latency (~1–2 s to first token).

## Slash commands

Three classes, dispatched by styx's input loop:

1. **Styx commands** (owned, small fixed set): `/switch <host>`, `/budget`,
   `/handoff` (force), `/threads`, `/quit`. Everything else is not styx's.
2. **`/rc` — remote control relay** (claude host): styx launches
   `claude remote-control --session-id <sid> [--name styx-<conv>]` — a live
   process serving the existing session so the phone can attach. This is
   remote control's own resume surface (*verified: the `remote-control`
   subcommand exists but is hidden from top-level `--help`; combining
   `--remote-control` with `--resume` is NOT a documented path*). While the
   live process runs, styx pauses its own turn loop and keeps polling the
   transcript; when it exits, styx resumes normal turns.
   **GATE:** whether the phone sees a headless-built session's history is the
   one unverified assumption — manual phone test 2 in the test-matrix brief.
   If it fails, `/rc` relay still uses this promotion path but must re-seed
   (open question below); the architecture does not flip to B.
3. **Host slash commands in prompts**: custom claude slash commands work as
   `-p` prompt text and pass through untouched. Built-in interactive-only
   commands (`/compact`, `/config`, …) do not exist headlessly; styx maps the
   useful ones (`/compact` → styx's own handoff; unknown → short "not
   available in styx chat, try X" notice). Maintain an explicit mapping table.

## Context sensing (no PTY — *verified*)

- **claude:** poll the transcript
  `~/.claude/projects/<resolved-cwd-encoded>/<sid>.jsonl`; last
  `type:"assistant"` line's `message.usage`:
  `used = input_tokens + cache_creation_input_tokens + cache_read_input_tokens`.
  Denominator: `modelUsage.<model>.contextWindow` from the turn result JSON.
  (*Formula verified to match the statusline's `used_percentage` exactly.*)
  Resolve symlinks before encoding the cwd (`/tmp` → `/private/tmp`).
- **codex:** poll the rollout file
  `~/.codex/sessions/YYYY/MM/DD/rollout-<ts>-<tid>.jsonl`; latest
  `event_msg`/`token_count`:
  `info.total_token_usage.total_tokens / info.model_context_window`.
  The window is already effective-adjusted (272k × 95% = 258 400) — do not
  apply the 95% again.
- **Thresholds:** trigger handoff at a per-host configured percentage,
  default **80%** — safely below claude's ~95% auto-compact and codex's
  auto-compact limit, so styx acts before the host does. Configurable in
  `routing.toml`-adjacent chat config.

## Handoff protocol

1. Detect threshold crossing after a turn completes (never mid-turn).
2. **Extract summary without touching the live session** (*verified: original
   transcript byte-identical*):
   `claude -p --resume <sid> --fork-session --output-format json "<handoff summary prompt>"`
   — read `.result`, discard the fork's session id.
   codex has no headless fork (`codex fork` is interactive-only — *verified*);
   extract mechanically: styx renders the summary prompt over the rollout
   file's `user_message`/`agent_message` events via a local model (ollama), or
   accepts one appended summarization turn as fallback (open question).
3. Start a fresh session on the SAME host seeded with the summary (+ pointers
   to files on disk, cwd, goal, next steps).
4. Swap the conversation's session id; print a one-line notice
   (`[styx] context 82% — handed off to a fresh claude session`).
5. If `/rc` was active, re-run the promotion (`claude remote-control
   --session-id <new-sid>`) so the phone follows.
6. Handoff records append to the thread state (reuse `internal/agent` thread
   + `Manager.Handoff` machinery; note the research flag that interactive
   `--resume` does not fork — single-owner rule: old process must be dead
   before the successor resumes).

## Permission mediation (the main engineering cost of A)

Headless mode denies un-preapproved tool calls instead of prompting
(`permission_denials` in the result JSON). Styx chat must:
- run with a per-conversation permission profile (allowlist config passed via
  `--settings`/flags), and
- surface denials to the user as a styx prompt ("claude wants to run X —
  allow once / always / deny"), then retry the turn with the grant.
Exact mechanism (allowlist regeneration vs. permission-prompt-tool hook) is an
implementation-plan decision. This work is shared with the future GUI.

## Budget integration (bonus, fixes known undercount)

Both hosts write real subscription usage where styx can read it (*verified*):
- codex: `rate_limits.primary.used_percent`, `window_minutes`, `resets_at`,
  `plan_type` in every rollout `token_count` event.
- claude: `rate_limits.{five_hour,seven_day}` only via TTY statusline — not
  available headlessly; chat displays claude budget from styx's ledger, codex
  budget from authoritative on-disk numbers.
Chat turns record to `internal/budget` as usual; the codex on-disk percentages
should also feed the tracker as ground truth (separate small feature).

## Non-goals

- No PTY wrapping or TUI interception (Architecture B — rejected).
- No automatic host switching on budget/routing signals inside a chat
  conversation (explicit `/switch` only).
- No new daemon. The `/rc` promotion process is user-initiated, visible, and
  tied to the chat process's lifetime.
- Not the GUI (separate spec) — but the chat core must be a reusable library
  package, not welded into `cmd/styx`.

## Open questions

1. **Phone test 2** (user, ~2 min): does `claude remote-control
   --session-id <headless-built-sid>` show history on the phone? Gates the
   `/rc` relay details, not the architecture.
2. Codex handoff-summary extraction: local-model render vs. one appended turn.
3. Permission mediation mechanism: settings allowlist vs. prompt-tool hook.
4. Verb name and entry: `styx chat` vs. making it the no-arg REPL default
   (interaction with the REPL orchestrator spec's `styx` no-arg plan).
5. Claude 5h/weekly budget signal headlessly: statusline is TTY-only; is
   there another authoritative source, or does the ledger remain the claude
   estimate?
