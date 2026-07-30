package main

const defaultRoutingTOML = `# Styx routing rules.  Edit freely; first match wins.
# Use 'styx route --explain <verb> "..."' to see why a route was chosen.

[budget]
claude.cap_pct           = 80
claude.messages_per_5h   = 45
claude.messages_per_week = 225
codex.cap_pct            = 80
codex.messages_per_5h    = 50
codex.messages_per_week  = 250
agy.cap_pct              = 80
agy.messages_per_5h      = 100
agy.messages_per_week    = 500
ollama.cap_pct           = 0    # local, unlimited
# Per-CLI time limits (uncomment to override styx defaults):
#   <cli>.timeout_minutes      — CLI-verb channel sends (default 10m)
#   <cli>.turn_timeout_minutes — agent-turn wall-clock backstop
#                                (default 120m claude/codex, 30m agy)
#   <cli>.stall_minutes        — agent-turn no-output kill for streaming CLIs
#                                (default 15m; agy has no stream, always off)
# Liveness, not the clock, is the primary hang detector — keep the backstop
# generous so slow-but-healthy dispatches are never killed for taking long.
# claude.turn_timeout_minutes = 120
# claude.stall_minutes        = 15

# ── Ollama model residency ──
# Short chat residency leaves memory available for cloud CLI subprocesses.
# Enable preloading only when faster first responses matter more than idle RAM.
[ollama]
# Explicit URL wins; leave blank to use OLLAMA_HOST, then the built-in default.
host = ""
keep_alive = "5m"
preload_models = false

# ── Host memory pressure ──
# Refuse new non-interactive launches at critical pressure to avoid jetsam kills.
[memory]
guard = true

# ── research ──
[[rule]]
verb = "research"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["ollama:qwen2.5-coder:7b"]

[[rule]]
verb = "research.critic"
use  = "codex"
# effort: low|medium|high|xhigh|max (claude); codex maps to model_reasoning_effort
effort = "high"
fallback = ["ollama:qwen2.5-coder:7b"]

# ── plan ──
[[rule]]
verb = "plan"
signals = ["complex"]
use  = "claude:opus"
fallback = ["claude:sonnet", "codex"]

[[rule]]
verb = "plan"
use  = "claude:sonnet"
fallback = ["codex", "ollama:qwen2.5-coder:7b"]

# ── implement (autonomous code application from a plan) ──
# A detailed plan already exists by this point, so the work is well-scoped:
# codex is the primary implementer ("faster to a first diff"). Ambiguous /
# multi-file architectural work (the "complex" signal) stays on claude, which
# reasons more before acting. claude is always the fallback.
[[rule]]
verb = "implement"
signals = ["complex"]
use  = "claude:sonnet"
fallback = ["codex", "claude:opus"]

[[rule]]
verb = "implement"
use  = "codex"
fallback = ["claude:sonnet"]

# ── build (interactive) ──
[[rule]]
verb = "build"
use  = "claude:interactive"
fallback = ["codex:interactive"]

# ── review (parallel) ──
[[rule]]
verb = "review"
parallel = ["claude:sonnet", "codex"]
synthesize_with = "claude:sonnet"

# ── debug (ultraFerdDebug: agy sweep, codex+claude review) ──
[[rule]]
verb = "debug.sweep"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet"]

[[rule]]
verb = "debug.review.codex"
use  = "codex"
effort = "high"

[[rule]]
verb = "debug.review.claude"
use  = "claude:sonnet"

# ── dead-code (agy sweep, deterministic grep, codex spot-check) ──
[[rule]]
verb = "dead-code"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet", "codex"]

# ── map-impact (agy dependency trace, codex edge spot-check) ──
[[rule]]
verb = "map-impact"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet", "codex"]

# ── cross-repo (agy multi-root link trace, codex spot-check) ──
[[rule]]
verb = "cross-repo"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet", "codex"]

# ── PR drafting (bounded local prose, one cheap-cloud fallback) ──
[[rule]]
verb = "pr.title"
signals = ["complex"]
use  = "claude:sonnet"
fallback = ["codex"]

[[rule]]
verb = "pr.title"
use  = "mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"
fallback = ["ollama:qwen2.5-coder:7b", "claude:haiku"]

[[rule]]
verb = "pr.body"
signals = ["complex"]
use  = "claude:sonnet"
fallback = ["codex"]

[[rule]]
verb = "pr.body"
use  = "mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"
fallback = ["ollama:qwen2.5-coder:7b", "claude:haiku"]

# ── grunt / think ──
[[rule]]
verb = "grunt"
signals = ["trivial"]
use  = "mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"
fallback = ["ollama:qwen2.5-coder:7b"]

[[rule]]
verb = "grunt"
use  = "mlx:mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"
fallback = ["ollama:qwen2.5-coder:7b"]

[[rule]]
verb = "think"
signals = ["deep"]
use  = "claude:sonnet"

[[rule]]
verb = "think"
use  = "ollama:qwen2.5-coder:7b"

# ── explain / summarize / critique ──
[[rule]]
verb = "explain"
signals = ["large_context"]
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet"]

[[rule]]
verb = "explain"
use  = "ollama:qwen2.5-coder:7b"

[[rule]]
verb = "summarize"
use  = "agy:Gemini 3.1 Pro (High)"
fallback = ["claude:sonnet", "ollama:qwen2.5-coder:7b"]

[[rule]]
verb = "critique"
use  = "codex"
fallback = ["claude:sonnet", "ollama:qwen2.5-coder:7b"]

# ── model discovery ──
[models]
refresh_interval_hours = 24

# ── Local brain (chat summaries, memory embeddings, watch summarizer) ──
[brain]
model                 = "qwen2.5-coder:7b"
embed_model           = "nomic-embed-text"
confidence_threshold  = 0.5
context_threshold_pct = 70
fable_weekly_cap      = 80   # caps fable messages before the tier degrades to opus

# Tier -> claude CLI model alias for tiered claude dispatch.
# NOTE: the "fable" tier mapped to opus during the 2026-06-12 suspension; Fable 5
# is callable again since mid-2026 and now maps to "fable" (safety classifiers may
# transparently serve opus for flagged requests).
[tiers]
fable  = "fable"
opus   = "opus"
sonnet = "sonnet"
haiku  = "haiku"

# ── Chat (styx chat — host-sticky conversation surface) ──
[chat]
# host CLI for new conversations: claude | codex ("" = [conductor] host)
host = ""
# context %% that triggers an invisible handoff to a fresh session (0 = 80)
handoff_threshold_pct = 80
# /rc remote-control relay (leave off until the phone attachment test passes)
rc_enabled = false

# ── Conductor (frontier-brain launcher + MCP toolbelt) ──
[conductor]
# interactive host CLI: claude | codex
host = "claude"
# ship confirmation for dispatch(risk=ship) / pipeline_run auto:
# handshake (token relay, default) | tty (prompt on /dev/tty) | off
ship_gate = "handshake"
# host-hook enforcement of dispatch-over-inline routing in conductor sessions:
# block (deny inline WebSearch/WebFetch/Task/external-curl + MCP web tools,
# redirect to dispatch/pipeline_run; audit the fuzzy tail) | audit (record
# inline use, never block) | off (no hooks). Default block.
route_gate = "block"
# max concurrent background dispatches; over-cap tasks queue (collect shows position)
max_background_tasks = 4

[watch]
stall_threshold_seconds = 90
interval_seconds = 15
ollama_enabled = true
`
