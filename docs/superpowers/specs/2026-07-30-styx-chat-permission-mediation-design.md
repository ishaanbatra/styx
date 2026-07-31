# Styx chat — permission mediation design note

**Date:** 2026-07-30
**Status:** Option A approved (user, 2026-07-30) and implemented
(`internal/chat/permissions.go`, `cmd/styx/chat.go` mediation loop)
**Context:** `docs/superpowers/specs/2026-07-24-styx-chat-cli-design.md` calls
permission mediation "the main engineering cost of A" and defers the
mechanism choice to this note. Current state: chat turns run
safe-by-default (claude without `--dangerously-skip-permissions`, codex in
its default read-only sandbox) and every denial is surfaced as a `[styx]`
notice via `TurnResult.Denials` — visible, never silent, but not actionable.

## The problem

Headless claude denies un-preapproved tool calls instead of prompting
(`permission_denials` in the result JSON, parsed since the chat core
landed). A chat user who asks for real work sees the model try, get denied,
and report a half-finished answer. Styx must let the user grant — once or
durably — and get the work done, without ever pre-granting everything.

## Option A — per-conversation settings allowlist + retry (recommended)

Styx owns a per-conversation permission profile: a JSON settings file under
`~/.config/styx/state/chat/<key>-permissions.json`, passed as
`--settings <file>` on every turn (identical path every turn — the flag is
part of the pinned invocation, so the prompt-cache prefix stays stable;
permission rules are enforced client-side and never enter model context).

Denial flow: turn ends → styx prompts per denied tool call —
`claude wanted to run Bash: rm -rf build — allow once / always / deny?`
- **always**: append a permission rule (`Bash(rm -rf build)` shape, or the
  tool-wide rule on explicit confirm) to the profile; retry the turn.
- **once**: append the rule, retry, remove the rule after the turn.
- **deny**: keep the denial; the conversation continues with the model's
  partial answer.

Retry is a fresh resume of the same session with the same message — the
session transcript already contains the first attempt, so the model sees
its own denied attempt and continues rather than restarting reasoning.

Codex has no per-tool allowlist headlessly; its mediation axis is the
sandbox level. `/grant writes` (explicit, per conversation) flips the
conversation's codex turns to `--sandbox workspace-write`; the default
stays read-only. Narrated on every escalated turn.

- Pros: deterministic, file-on-disk state (repo philosophy), no extra
  processes, works for both hosts (each in its native idiom), simple to
  test with fakeagent.
- Cons: a denied turn costs a retry (bounded: one retry per grant); grants
  are per-rule, not per-invocation-instance.

## Option B — permission-prompt-tool hook (rejected for v1)

`claude -p --permission-prompt-tool mcp__styx__approve` would let styx
decide mid-turn: claude calls an MCP tool styx serves; styx prompts on the
chat TTY and answers allow/deny while the turn is still running.

- Pros: no retry cost; per-invocation granularity; no partial answers.
- Cons: chat turns would need the styx MCP server wired into every spawn
  (today they are bare, cache-stable invocations); a mid-turn TTY prompt
  fights the streaming renderer for the terminal; claude-only (codex has no
  hook equivalent, so the codex path needs Option A's sandbox mediation
  anyway); and it puts a styx-owned process in the middle of every tool
  decision — more moving parts than a settings file.

B remains the natural upgrade if retry cost proves annoying in practice;
nothing in A's profile format blocks migrating to it (the profile becomes
the "always" store that the hook consults).

## Decision requested

Approve Option A (settings allowlist + retry, codex sandbox `/grant`) — or
override to B / a mix. Implementation follows approval in the same
workstream: profile store, denial prompt UI in `chatSlash`/`chatTurn`,
retry loop with the once-rule cleanup, `/grant` for codex, fakeagent tests
(deny → grant → retry → clean run), ARCHITECTURE + README updates.
