package main

const defaultRoutingTOML = `# Styx configuration: budgets, local models, conductor settings, and the
# routing rules for styx's own model calls (PR title/body drafting in ship).
# Edit freely; within the rules, first match wins. Which CLI handles a
# dispatch is the conductor's call, steered by ~/.config/styx/guidance.md.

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

# ── model discovery ──
[models]
refresh_interval_hours = 24

# ── Local models (stall watcher, thread distillation, memory embeddings) ──
[brain]
model                 = "qwen2.5-coder:7b"
embed_model           = "nomic-embed-text"
context_threshold_pct = 70

# Tier -> claude CLI model alias. The conductor names tiers; dispatch maps them here.
# NOTE: the "fable" tier mapped to opus during the 2026-06-12 suspension; Fable 5
# is callable again since mid-2026 and now maps to "fable" (safety classifiers may
# transparently serve opus for flagged requests).
[tiers]
fable  = "fable"
opus   = "opus"
sonnet = "sonnet"
haiku  = "haiku"

# ── Conductor (frontier-brain launcher + MCP toolbelt) ──
[conductor]
# interactive host CLI: claude | codex
host = "claude"
# ship confirmation for dispatch(risk=ship) / pipeline_run ship:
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
