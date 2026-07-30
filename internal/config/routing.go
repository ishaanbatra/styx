package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ishaanbatra/styx/internal/paths"
)

// Routing is the parsed routing.toml.
type Routing struct {
	Budget    BudgetCaps        `toml:"budget"`
	Rules     []Rule            `toml:"rule"`
	Models    ModelsConfig      `toml:"models"`
	Brain     BrainConfig       `toml:"brain"`
	Ollama    OllamaConfig      `toml:"ollama"`
	Memory    MemoryConfig      `toml:"memory"`
	Conductor Conductor         `toml:"conductor"`
	Chat      ChatConfig        `toml:"chat"`
	Watch     WatchCap          `toml:"watch"`
	Tiers     map[string]string `toml:"tiers"`
}

// ChatConfig controls `styx chat` (the host-sticky chat surface). Zero
// values defer: Host to [conductor].host, the threshold to the chat
// package's 80% default. (An rc_enabled key existed briefly; the /rc relay
// was dropped 2026-07-30 — headless sessions can't attach to remote
// control's server-side namespace, and the conductor's native /rc covers
// the use case. A leftover key in old files is ignored by the decoder.)
type ChatConfig struct {
	Host                string  `toml:"host"`                  // claude | codex; "" = [conductor].host
	HandoffThresholdPct float64 `toml:"handoff_threshold_pct"` // context %% that triggers handoff; 0 = 80
}

// OllamaConfig controls the Ollama endpoint, model residency, and startup warming.
type OllamaConfig struct {
	Host          string `toml:"host"`
	KeepAlive     string `toml:"keep_alive"`
	PreloadModels bool   `toml:"preload_models"`
}

// MemoryConfig controls whether channel Sends are gated on the host
// memory-pressure probe. The conductor task queue is always guarded.
type MemoryConfig struct {
	Guard bool `toml:"guard"`
}

// WatchCap configures live dispatch observability (styx watch / heartbeat).
type WatchCap struct {
	StallThresholdSeconds int  `toml:"stall_threshold_seconds"`
	IntervalSeconds       int  `toml:"interval_seconds"`
	OllamaEnabled         bool `toml:"ollama_enabled"`
}

// StallThreshold is the idle duration past which an agent is flagged; default 90s.
func (w WatchCap) StallThreshold() time.Duration {
	if w.StallThresholdSeconds > 0 {
		return time.Duration(w.StallThresholdSeconds) * time.Second
	}
	return 90 * time.Second
}

// Interval is the ollama watcher cadence; default 15s.
func (w WatchCap) Interval() time.Duration {
	if w.IntervalSeconds > 0 {
		return time.Duration(w.IntervalSeconds) * time.Second
	}
	return 15 * time.Second
}

// BudgetCaps holds the per-channel cap percentages.
type BudgetCaps struct {
	Claude ChannelCap `toml:"claude"`
	Codex  ChannelCap `toml:"codex"`
	Agy    ChannelCap `toml:"agy"`
	Ollama ChannelCap `toml:"ollama"`
}

// ChannelCap is the maximum percentage of a channel's budget to use before degrading.
type ChannelCap struct {
	CapPct          float64 `toml:"cap_pct"`
	MessagesPer5h   int     `toml:"messages_per_5h"`
	MessagesPerWeek int     `toml:"messages_per_week"`
	// TimeoutMinutes bounds CLI-verb channel sends (0 = 10m default in app
	// wiring). Agent turns fall back to it when TurnTimeoutMinutes is unset,
	// preserving configs written before the keys were split.
	TimeoutMinutes int `toml:"timeout_minutes"`
	// TurnTimeoutMinutes is the agent-turn wall-clock backstop (0 = styx
	// defaults: 120m cloud, 30m agy). Generous on purpose — the stall
	// watchdog, not the clock, is the primary hang detector.
	TurnTimeoutMinutes int `toml:"turn_timeout_minutes"`
	// StallMinutes is the no-output kill for streaming agent turns (0 = 15m
	// default; ignored for agy, which has no event stream).
	StallMinutes int `toml:"stall_minutes"`
}

// BrainConfig configures the REPL's local routing brain.
type BrainConfig struct {
	Model               string  `toml:"model"`                 // ollama model for routing decisions
	EmbedModel          string  `toml:"embed_model"`           // ollama model for memory embeddings
	ConfidenceThreshold float64 `toml:"confidence_threshold"`  // below this, escalate routing to claude haiku
	ContextThresholdPct float64 `toml:"context_threshold_pct"` // distill-and-restart threads above this
	FableWeeklyCap      int     `toml:"fable_weekly_cap"`      // weekly fable messages before degrading to opus
}

// Conductor configures the frontier-brain launcher + MCP toolbelt.
type Conductor struct {
	Host               string `toml:"host"`                 // claude | codex
	ShipGate           string `toml:"ship_gate"`            // handshake | tty | off
	RouteGate          string `toml:"route_gate"`           // block | audit | off — Claude host-hook enforcement; Codex guidance-only
	MaxBackgroundTasks int    `toml:"max_background_tasks"` // concurrent background dispatch cap (task registry)
}

// ModelsConfig controls model auto-discovery / staleness refresh.
type ModelsConfig struct {
	RefreshIntervalHours int `toml:"refresh_interval_hours"`
}

func applyModelsDefaults(r *Routing) {
	if r.Models.RefreshIntervalHours == 0 {
		r.Models.RefreshIntervalHours = 24
	}
}

func applyOllamaDefaults(r *Routing) {
	r.Ollama.Host = ResolveOllamaHost(r.Ollama.Host)
	if r.Ollama.KeepAlive == "" {
		r.Ollama.KeepAlive = "5m"
	}
}

// ResolveOllamaHost resolves the Ollama HTTP endpoint once for every caller.
// An explicit routing.toml value wins over OLLAMA_HOST and the built-in
// default. OLLAMA_HOST follows the Ollama CLI convention and may omit a URL
// scheme when it is a bare host:port.
func ResolveOllamaHost(explicit string) string {
	if host := strings.TrimSpace(explicit); host != "" {
		return strings.TrimRight(host, "/")
	}
	host := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if host == "" {
		return "http://localhost:11434"
	}
	if !strings.Contains(host, "://") {
		host = "http://" + host
	}
	return strings.TrimRight(host, "/")
}

// applyBrainDefaults fills zero-valued brain/tier settings so configs written
// before this section existed keep working.
func applyBrainDefaults(r *Routing) {
	if r.Brain.Model == "" {
		r.Brain.Model = "qwen2.5-coder:7b"
	}
	if r.Brain.EmbedModel == "" {
		r.Brain.EmbedModel = "nomic-embed-text"
	}
	if r.Brain.ConfidenceThreshold == 0 {
		r.Brain.ConfidenceThreshold = 0.5
	}
	if r.Brain.ContextThresholdPct == 0 {
		r.Brain.ContextThresholdPct = 70
	}
	if r.Brain.FableWeeklyCap == 0 {
		r.Brain.FableWeeklyCap = 80
	}
	if r.Tiers == nil {
		r.Tiers = map[string]string{}
	}
	for tier, model := range map[string]string{
		// fable = Claude Fable 5, the top tier, callable again since mid-2026
		// (was mapped to opus during the 2026-06-12 suspension). Safety
		// classifiers may transparently serve opus for flagged requests.
		"fable": "fable", "opus": "opus", "sonnet": "sonnet", "haiku": "haiku",
	} {
		if r.Tiers[tier] == "" {
			r.Tiers[tier] = model
		}
	}
}

// applyConductorDefaults fills zero-valued conductor settings so configs written
// before this section existed keep working.
func applyConductorDefaults(r *Routing) {
	if r.Conductor.Host == "" {
		r.Conductor.Host = "claude"
	}
	if r.Conductor.ShipGate == "" {
		r.Conductor.ShipGate = "handshake"
	}
	if r.Conductor.RouteGate == "" {
		r.Conductor.RouteGate = "block"
	}
	if r.Conductor.MaxBackgroundTasks == 0 {
		r.Conductor.MaxBackgroundTasks = 4
	}
}

// Rule is a single routing rule. First match wins.
//
// Either Use (single channel) OR Parallel+SynthesizeWith (multi-channel review pattern) must be set.
type Rule struct {
	Verb           string   `toml:"verb"`
	Signals        []string `toml:"signals"`
	Use            string   `toml:"use"`             // "channel:model" for single-channel rules
	Parallel       []string `toml:"parallel"`        // for parallel review-style verbs
	SynthesizeWith string   `toml:"synthesize_with"` // channel that merges parallel outputs
	Fallback       []string `toml:"fallback"`        // ordered fallback chain
	Effort         string   `toml:"effort"`          // optional reasoning-effort, pass-through to the CLI
}

// LoadRouting loads routing.toml from the default config path.
func LoadRouting() (Routing, error) {
	p, err := paths.RoutingPath()
	if err != nil {
		return Routing{}, err
	}
	return LoadRoutingFile(p)
}

// LoadRoutingFile loads routing config from an explicit path.
func LoadRoutingFile(path string) (Routing, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Routing{}, fmt.Errorf("read routing config %s: %w", path, err)
	}
	// Seed true before decoding so an absent [memory] section keeps the guard
	// enabled while an explicit guard=false remains distinguishable.
	r := Routing{Memory: MemoryConfig{Guard: true}}
	if err := toml.Unmarshal(b, &r); err != nil {
		return Routing{}, fmt.Errorf("parse routing config %s: %w", path, err)
	}
	applyModelsDefaults(&r)
	applyBrainDefaults(&r)
	applyOllamaDefaults(&r)
	applyConductorDefaults(&r)
	return r, nil
}
