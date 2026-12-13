package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/budget"
	"github.com/ishaanbatra/styx/internal/channel"
	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/mcpserver"
	"github.com/ishaanbatra/styx/internal/memory"
	"github.com/ishaanbatra/styx/internal/paths"
	"github.com/ishaanbatra/styx/internal/target"
)

type budgetSnapshot struct {
	Channel       string  `json:"channel"`
	SessionCount  int     `json:"session_count"`
	SessionLimit  int     `json:"session_limit"`
	SessionPct    float64 `json:"session_pct"`
	WeeklyCount   int     `json:"weekly_count"`
	WeeklyLimit   int     `json:"weekly_limit"`
	WeeklyPct     float64 `json:"weekly_pct"`
	CooldownUntil string  `json:"cooldown_until,omitempty"`
	Stale         bool    `json:"stale"`
}

// budgetSnapshotFor reads the budget State for a channel. On error it returns a
// snapshot flagged Stale=true rather than failing the whole call (degrade loud).
func budgetSnapshotFor(ctx context.Context, t *budget.Tracker, channel string) budgetSnapshot {
	st, err := t.State(ctx, channel)
	if err != nil {
		return budgetSnapshot{Channel: channel, Stale: true}
	}
	snap := budgetSnapshot{
		Channel:      channel,
		SessionCount: st.SessionCount,
		SessionLimit: st.SessionLimit,
		SessionPct:   st.SessionPct,
		WeeklyCount:  st.WeeklyCount,
		WeeklyLimit:  st.WeeklyLimit,
		WeeklyPct:    st.WeeklyPct,
	}
	if !st.CooldownUntil.IsZero() {
		snap.CooldownUntil = st.CooldownUntil.Format(time.RFC3339)
	}
	return snap
}

type budgetStatusArgs struct {
	Channel string `json:"channel"`
}

// defaultChannelNames is the canonical channel set (mirrors cmd/styx/budget.go).
var defaultChannelNames = []string{"claude", "codex", "agy", "ollama", "mlx"}

// handleBudgetStatus reports the budget snapshot for one channel, or all five
// when Channel is empty.
func handleBudgetStatus(ctx context.Context, t *budget.Tracker, a budgetStatusArgs) ([]budgetSnapshot, error) {
	channels := defaultChannelNames
	if a.Channel != "" {
		channels = []string{a.Channel}
	}
	out := make([]budgetSnapshot, 0, len(channels))
	for _, ch := range channels {
		out = append(out, budgetSnapshotFor(ctx, t, ch))
	}
	return out, nil
}

type channelHealthArgs struct {
	Channel string `json:"channel"`
}

type channelHealthResult struct {
	Channel            string         `json:"channel"`
	CircuitOpen        bool           `json:"circuit_open"`
	FailuresRecent     int            `json:"failures_recent"`
	WindowS            int            `json:"window_s"`
	ErrorKinds         map[string]int `json:"error_kinds"`
	CooldownRemainingS float64        `json:"cooldown_remaining_s"`
}

var channelHealthSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"channel": map[string]any{
			"type":        "string",
			"description": "Channel to inspect (claude|codex|agy|ollama|mlx). Omit for all channels.",
		},
	},
}

// handleChannelHealth reports circuit/failure/cooldown state per channel from the
// existing usage log — a consumer can avoid a flaky provider before dispatch.
func handleChannelHealth(ctx context.Context, t *budget.Tracker, a channelHealthArgs) ([]channelHealthResult, error) {
	channels := defaultChannelNames
	if a.Channel != "" {
		channels = []string{a.Channel}
	}
	out := make([]channelHealthResult, 0, len(channels))
	for _, ch := range channels {
		h, err := t.ChannelHealth(ctx, ch, budget.BreakerThreshold, budget.BreakerWindow)
		if err != nil {
			return nil, fmt.Errorf("channel_health %s: %w", ch, err)
		}
		out = append(out, channelHealthResult{
			Channel:            h.Channel,
			CircuitOpen:        h.CircuitOpen,
			FailuresRecent:     h.FailuresRecent,
			WindowS:            h.WindowSeconds,
			ErrorKinds:         h.ErrorKinds,
			CooldownRemainingS: h.CooldownRemainingSeconds,
		})
	}
	return out, nil
}

// resolveProjectStrict resolves an MCP project argument via the shared target
// resolver (alias or path) WITHOUT any cwd fallback — an MCP server's cwd is not
// the caller's project. Empty or unknown project is a classified error, never a
// silent default.
func resolveProjectStrict(name string) (config.Project, error) {
	if strings.TrimSpace(name) == "" {
		return config.Project{}, &channel.ClassifiedError{
			Kind: channel.ErrKindOther,
			Err:  errors.New("project is required"),
		}
	}
	proj, err := target.Resolve(target.Spec{Alias: name})
	if err != nil {
		return config.Project{}, &channel.ClassifiedError{Kind: channel.ErrKindOther, Err: err}
	}
	return proj, nil
}

const defaultRecallK = 5

type recallArgs struct {
	Project string `json:"project"`
	Query   string `json:"query"`
	K       int    `json:"k"`
}

type recallHit struct {
	Text       string  `json:"text"`
	Kind       string  `json:"kind"`
	Source     string  `json:"source,omitempty"`
	Score      float64 `json:"score"`
	Confidence float64 `json:"confidence"`
}

type recallResult struct {
	Project string      `json:"project"`
	Hits    []recallHit `json:"hits"`
}

var recallSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"project": map[string]any{"type": "string", "description": "Registered project alias or path (required)."},
		"query":   map[string]any{"type": "string", "description": "What to recall (required)."},
		"k":       map[string]any{"type": "integer", "description": "Max results (default 5)."},
	},
	"required": []any{"project", "query"},
}

// handleRecall returns decayed top-k project + global memory. It degrades LOUD:
// any Recall failure (notably ollama embeddings down) becomes a classified error,
// never an empty result presented as success.
func handleRecall(ctx context.Context, proj config.Project, emb memory.Embedder, projStore, globalStore *memory.Store, a recallArgs) (recallResult, error) {
	if strings.TrimSpace(a.Query) == "" {
		return recallResult{}, &channel.ClassifiedError{Kind: channel.ErrKindOther, Err: errors.New("recall: query is required")}
	}
	k := a.K
	if k <= 0 {
		k = defaultRecallK
	}
	hits, err := memory.Recall(ctx, emb, a.Query, k, projStore, globalStore)
	if err != nil {
		return recallResult{}, &channel.ClassifiedError{
			Kind: channel.ErrKindOther,
			Err:  fmt.Errorf("recall unavailable (ollama embeddings): %w", err),
		}
	}
	out := recallResult{Project: proj.Name, Hits: make([]recallHit, 0, len(hits))}
	for _, h := range hits {
		out.Hits = append(out.Hits, recallHit{
			Text:       h.Item.Text,
			Kind:       string(h.Item.Kind),
			Source:     h.Item.Source,
			Score:      h.Score,
			Confidence: h.Item.Confidence,
		})
	}
	return out, nil
}

const mcpServerVersion = "0.1.0"

var budgetStatusSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"channel": map[string]any{"type": "string", "description": "Optional channel name; omit for all channels."},
	},
}

// mcpTools builds the budget, health, and recall tools bound to this app.
func mcpTools(a *app) []mcpserver.Tool {
	return []mcpserver.Tool{
		{
			Name:        "budget_status",
			Description: "Report subscription budget per channel: 5h and weekly message counts/limits, percentages, and cooldowns.",
			InputSchema: budgetStatusSchema,
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in budgetStatusArgs
				if len(raw) > 0 {
					if err := json.Unmarshal(raw, &in); err != nil {
						return nil, fmt.Errorf("budget_status: invalid arguments: %w", err)
					}
				}
				return handleBudgetStatus(ctx, a.tracker, in)
			},
		},
		{
			Name:        "channel_health",
			Description: "Report each channel's circuit-breaker state, recent failure count, per-kind error buckets, and remaining cooldown — so a consumer can avoid a flaky provider before dispatch.",
			InputSchema: channelHealthSchema,
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in channelHealthArgs
				if len(raw) > 0 {
					if err := json.Unmarshal(raw, &in); err != nil {
						return nil, fmt.Errorf("channel_health: invalid arguments: %w", err)
					}
				}
				return handleChannelHealth(ctx, a.tracker, in)
			},
		},
		{
			Name:        "recall",
			Description: "Recall the top-k project-scoped long-term memories (decisions, facts, preferences) via semantic similarity with recency/confidence decay. Requires local Ollama embeddings; returns a loud error if unavailable.",
			InputSchema: recallSchema,
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in recallArgs
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("recall: invalid arguments: %w", err)
				}
				proj, err := resolveProjectStrict(in.Project)
				if err != nil {
					return nil, err
				}
				memDir, err := paths.MemoryDir()
				if err != nil {
					return nil, fmt.Errorf("recall: memory dir: %w", err)
				}
				if err := paths.EnsureDir(memDir); err != nil {
					return nil, fmt.Errorf("recall: ensure memory dir: %w", err)
				}
				projStore, err := memory.Open(filepath.Join(memDir, proj.ID+".db"))
				if err != nil {
					return nil, fmt.Errorf("recall: open project memory: %w", err)
				}
				defer projStore.Close()
				globalStore, err := memory.Open(filepath.Join(memDir, "global.db"))
				if err != nil {
					return nil, fmt.Errorf("recall: open global memory: %w", err)
				}
				defer globalStore.Close()
				emb := memory.NewOllamaEmbedder(a.routing.Ollama.Host, a.routing.Brain.EmbedModel)
				return handleRecall(ctx, proj, emb, projStore, globalStore, in)
			},
		},
	}
}

// cmdMCP runs styx as an MCP stdio server. stdout carries the JSON-RPC
// protocol; status goes to stderr via logStatus. The server runs until the
// host closes stdin (EOF); cancel then reaps background dispatch goroutines —
// background work lives and dies with this process.
func cmdMCP(a *app, args []string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newConductorDeps(a, ctx)
	if dir, err := paths.TasksDir(); err != nil {
		logStatus("task state dir unavailable: %v", err)
	} else if err := paths.EnsureDir(dir); err != nil {
		logStatus("task state dir unavailable: %v", err)
	} else {
		d.reg.dir = dir
		if orphans := adoptOrphanedTaskFiles(dir, 7*24*time.Hour); len(orphans) > 0 {
			d.reg.adoptOrphans(orphans)
			logStatus("%d background task(s) from a previous session were lost — collect reports them", len(orphans))
		}
	}
	tools := withBackgroundStatus(append(mcpTools(a), conductorTools(d)...), d.reg)
	srv := mcpserver.New("styx", mcpServerVersion, tools)
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	logStatus("mcp server ready on stdio (%s)", strings.Join(names, ", "))
	if a.routing.Ollama.PreloadModels {
		go preloadOllamaModels(a) // best-effort: overlaps model load with the host handshake
	}
	// The server owns the real stdout; point os.Stdout at stderr so a stray
	// fmt.Printf in a reused REPL/CLI code path (e.g. a pipeline's
	// "✓ Brief saved" line) can never interleave with the JSON-RPC stream.
	protocolOut := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = protocolOut }()
	err := srv.Serve(ctx, os.Stdin, protocolOut)
	// Remove the watch mirror file on shutdown (mirrors the REPL's identical
	// cleanup) so a later `styx watch` shows the "no live activity" nudge
	// instead of this server's stale final frame.
	d.removeMirror()
	return err
}

// preloadOllamaModels is a no-op unless model preloading is enabled. When
// enabled, it warms the brain + embedding models with the configured
// keep_alive so the first real dispatch/recall doesn't pay a 3-10s cold load.
// Best-effort: failures are narrated, never fatal (ollama may simply be down).
func preloadOllamaModels(a *app) {
	preloadOllamaModelsAt(a, a.routing.Ollama.Host, http.DefaultClient)
}

func preloadOllamaModelsAt(a *app, baseURL string, client *http.Client) {
	if !a.routing.Ollama.PreloadModels {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, m := range []string{a.routing.Brain.Model, a.routing.Brain.EmbedModel} {
		if m == "" {
			continue
		}
		body, err := json.Marshal(map[string]any{"model": m, "keep_alive": a.routing.Ollama.KeepAlive})
		if err != nil {
			logStatus("ollama preload %s skipped: %v", m, err)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimRight(baseURL, "/")+"/api/generate", bytes.NewReader(body))
		if err != nil {
			logStatus("ollama preload %s skipped: %v", m, err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			logStatus("ollama preload %s skipped: %v", m, err)
			continue
		}
		resp.Body.Close()
	}
}
