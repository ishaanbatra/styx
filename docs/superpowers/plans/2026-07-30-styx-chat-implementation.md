# Styx chat — implementation plan (Architecture A)

**Date:** 2026-07-30
**Spec:** `docs/superpowers/specs/2026-07-24-styx-chat-cli-design.md`
**Work breakdown source:** `styx/plans/2026-07-24-chat-cli.md`
**Evidence:** `styx/research/20260724-143000-handoff-mechanics-test-matrix-verified-locally.md`
(all invocations and formulas below are the verified ones)

## Decisions locked (user, 2026-07-30)

- Scope: brief tasks 1–6. Budget wiring (task 7) deferred to a follow-up.
- `/rc` relay: DROPPED (2026-07-30, after the gate test resolved negative —
  headless sessions can't attach to remote control's server-side session
  namespace, and the conductor's native in-session /rc covers phone use
  better than any chat relay could). Chat's `/rc` prints a pointer to the
  conductor.
- Permission mediation is gated on a design note (allowlist regeneration vs
  permission-prompt-tool hook); the user approves the mechanism before
  implementation. Until it lands, chat turns run with the host's default
  permissions and every `permission_denials` entry is surfaced as a visible
  `[styx]` notice — never silent.
- The classic v0.2 REPL (`styx repl`, the local-brain Decide loop) is
  **deleted in this workstream** once `styx chat` works. The banner, agent
  Manager/threads, pipelines, and memory survive.
- Entry point: new verb `styx chat`. Bare `styx` keeps launching the
  interactive conductor; taking over no-arg is a later flip.

## Reuse map (what already exists)

| Spec component | Existing code | Gap |
|---|---|---|
| One turn = short-lived headless invocation | `agent.Runner.Send` (per-turn `--resume`, stream-json, watchdogs, kill handling, session-id capture) | chat-mode args: claude without `--dangerously-skip-permissions`, codex with `--skip-git-repo-check`; identical flags every turn for cache-prefix stability |
| Context sensing | `agent.HostSessionFor` (claude transcript last-assistant usage with symlink-resolved munge + glob fallback; codex rollout `token_count`) | thin used% helper + poll-after-turn wiring |
| Thread persistence | `agent.ThreadStore` (atomic save, per-project JSON) | chat conversations are threads under a `chat` name; no schema change |
| Stream events | `agent.Event` + `ParseClaudeEvent`/`ParseCodexEvent` | expose as a channel for library consumers (GUI); add `permission_denials` parsing to the claude result line |
| Handoff | `Manager` distill (appends a turn — wrong primitive for chat) | new: claude fork-session extraction, codex rollout render, reseed |

## Package: `internal/chat`

A library package (the GUI is a second frontend on it — nothing welded into
`cmd/styx`). Units:

- **`Conversation`** — one chat = one host-sticky thread. Fields: project
  path, thread (from the project's `ThreadStore`, name `chat`), host CLI,
  pinned model/flags (identical every turn — cache prefix stability),
  handoff threshold. Constructor loads/creates the thread; `Close` saves.
- **`Turn(ctx, msg) (<-chan agent.Event, func() (TurnResult, error))`** —
  runs one headless resume via `agent.Runner`, streaming events on the
  channel; the join func returns the final result (text, usage, denials).
  Single-owner: a Conversation serializes its own turns with a mutex; the
  thread's `Busy` flag guards cross-process dispatch collisions.
- **`Sensor`** — after each turn, `HostSessionFor` → `UsedPct()`; claude
  denominator falls back to `modelUsage.contextWindow` captured from the
  result when the transcript lacks a window.
- **`Handoff`** — trigger when used% ≥ threshold (default 80, per-host
  configurable) **after** a turn completes, never mid-turn:
  1. claude: `claude -p --resume <sid> --fork-session --output-format json
     "<summary prompt>"` → read `.result`, discard the fork id (verified
     byte-identical original).
  2. codex: render the summary prompt over the rollout file's
     `user_message`/`agent_message` events via ollama (`[brain]` model);
     fallback when ollama is down: one appended summarization turn.
  3. Start a fresh session on the SAME host seeded with the summary + cwd +
     goal pointers; swap the thread's session id; emit a one-line notice
     event (`context 82% — handed off to a fresh claude session`).
- **`RC`** (flagged) — `claude remote-control --session-id <sid>
  [--name styx-<conv>]` as a visible child owning the TTY; chat's turn loop
  pauses; on exit, resume turns. Re-promote after a handoff. Killed on chat
  exit. Config-gated (`[chat] rc_enabled = false`), and claude-host-only.

## Config (`routing.toml`, seeded + upgrade-injected)

```toml
[chat]
host                  = ""    # "" = [conductor].host (claude)
handoff_threshold_pct = 80    # per-host override: claude/codex suffixed keys later if needed
rc_enabled            = false # flip after phone test 2 passes
```

## Task order (each lands as its own commit(s), tests + drift docs in-commit)

1. **Chat core** (`internal/chat`): Conversation, Turn, chat-mode adapter
   args (new `ChatArgs` on the claude/codex adapters or a thin wrapper),
   `permission_denials` parsing, fakeagent table tests.
2. **Sensor**: used% wrapper + tests against fixture transcripts/rollouts.
3. **Handoff engine**: threshold trigger, fork extraction, codex render,
   reseed; fakeagent e2e: scripted conversation crossing a fake threshold →
   handoff → continuity asserted.
4. **Frontend** (`cmd/styx/chat.go`, verb `chat`): input loop; styx commands
   `/switch <host>`, `/budget`, `/handoff`, `/threads`, `/quit`; host
   slash-command mapping table (`/compact` → styx handoff; unknown
   interactive-only → "not available in styx chat" notice; custom commands
   pass through as prompt text); streamed rendering; welcome dashboard via
   `dashboardInfo`; `[styx]` narration via `internal/progress`; denial
   notices. README verb table + ARCHITECTURE.md.
5. **/rc relay** — dropped; see the decision above.
6. **Permission mediation**: design note in
   `docs/superpowers/specs/` (allowlist regen vs prompt-tool hook) → user
   approval → implement per-conversation profile via `--settings`, denial
   prompt (allow once / always / deny) with turn retry.
7. **Delete the classic REPL**: remove `styx repl` verb + local-brain turn
   loop (`repl.go` session core, `internal/brain` consumers it alone used),
   keep banner/threads/pipelines/memory; README + ARCHITECTURE.md purge.

## Acceptance (from the brief)

- Table-driven tests with fakeagent scripts for both hosts; e2e scripted
  conversation crossing a fake threshold → handoff → context continuity.
- `make test` + `make e2e` green; drift contract honored per commit.
- Old thread/state files still load (no schema breaks; `styx auto --resume`
  untouched).

## Open items carried

- Claude 5h/weekly budget signal headlessly (deferred with task 7).
