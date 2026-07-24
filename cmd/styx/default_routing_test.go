package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ishaanbatra/styx/internal/budget"
	"github.com/ishaanbatra/styx/internal/channel"
	channelmlx "github.com/ishaanbatra/styx/internal/channel/mlx"
	"github.com/ishaanbatra/styx/internal/channel/ollama"
	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/router"
	"github.com/ishaanbatra/styx/internal/signals"
)

func TestDefaultRouting_NoVersionPins(t *testing.T) {
	t.Setenv("OLLAMA_HOST", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatalf("seeded routing must parse: %v", err)
	}
	if strings.Contains(defaultRoutingTOML, "codex:gpt") {
		t.Error("seeded routing still pins a codex version")
	}
	if strings.Contains(defaultRoutingTOML, "claude:opus-4") || strings.Contains(defaultRoutingTOML, "claude:sonnet-4") {
		t.Error("seeded routing still pins a claude version")
	}
	if strings.Contains(defaultRoutingTOML, "ollama:qwen2.5-coder:14b") {
		t.Error("seeded routing still references the 14b Ollama model")
	}
	ollamaTargets := 0
	for _, rule := range r.Rules {
		for _, target := range append([]string{rule.Use}, rule.Fallback...) {
			if !strings.HasPrefix(target, "ollama:") {
				continue
			}
			ollamaTargets++
			if target != "ollama:qwen2.5-coder:7b" {
				t.Errorf("seeded %s route has Ollama target %q, want 7b", rule.Verb, target)
			}
		}
	}
	if ollamaTargets == 0 {
		t.Error("seeded routing has no Ollama targets")
	}
	if strings.Contains(defaultRoutingTOML, "MLX burn-in alternative") ||
		strings.Contains(defaultRoutingTOML, "# use  = \"mlx:") {
		t.Error("seeded routing still contains disabled MLX burn-in comments")
	}
	// Agy is intentionally exempt: its subscription CLI remembers the user's
	// last interactive model, so a pin prevents a sweep from silently using it.
	agyRules := 0
	for _, rule := range r.Rules {
		if !strings.HasPrefix(rule.Use, "agy:") {
			continue
		}
		agyRules++
		if rule.Use != "agy:Gemini 3.1 Pro (High)" {
			t.Errorf("seeded %s route uses %q, want sticky-model agy pin", rule.Verb, rule.Use)
		}
	}
	if agyRules == 0 {
		t.Error("seeded routing has no agy rules")
	}
	if r.Models.RefreshIntervalHours == 0 {
		t.Error("seeded routing missing [models] (defaults not applied?)")
	}
	if r.Ollama.Host != "http://localhost:11434" || r.Ollama.KeepAlive != "5m" || r.Ollama.PreloadModels {
		t.Errorf("seeded ollama policy = %+v, want default host, keep_alive 5m, and preload disabled", r.Ollama)
	}
	for _, want := range []string{`[ollama]`, `host = ""`, `keep_alive = "5m"`, `preload_models = false`} {
		if !strings.Contains(defaultRoutingTOML, want) {
			t.Errorf("seeded routing missing %q", want)
		}
	}
	if !r.Memory.Guard {
		t.Error("seeded routing must enable the memory guard")
	}
	for _, want := range []string{`[memory]`, `guard = true`} {
		if !strings.Contains(defaultRoutingTOML, want) {
			t.Errorf("seeded routing missing %q", want)
		}
	}
	if r.Conductor.Host != "claude" || !strings.Contains(defaultRoutingTOML, `host = "claude"`) {
		t.Errorf("seeded conductor host = %q, want claude", r.Conductor.Host)
	}
}

func TestDefaultChannelsMemoryGuard(t *testing.T) {
	for _, guard := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[guard], func(t *testing.T) {
			channels := defaultChannels(nil, config.Routing{
				Memory: config.MemoryConfig{Guard: guard},
			})
			for name, ch := range channels {
				progressWrapper, ok := ch.(*channel.WithProgress)
				if !ok {
					t.Fatalf("%s outer decorator = %T, want *channel.WithProgress", name, ch)
				}
				_, guarded := progressWrapper.Inner.(*channel.WithMemoryGuard)
				if guarded != guard {
					t.Errorf("%s memory guarded = %v, want %v", name, guarded, guard)
				}
			}
		})
	}
}

func TestDefaultChannelsRegistersTimedMLX(t *testing.T) {
	channels := defaultChannels(nil, config.Routing{})
	outer, ok := channels["mlx"].(*channel.WithProgress)
	if !ok {
		t.Fatalf("mlx outer decorator = %T, want *channel.WithProgress", channels["mlx"])
	}
	timeout, ok := outer.Inner.(*channel.WithTimeout)
	if !ok {
		t.Fatalf("mlx inner decorator = %T, want *channel.WithTimeout", outer.Inner)
	}
	if timeout.D != ollama.DefaultTimeout {
		t.Errorf("mlx timeout = %v, want %v", timeout.D, ollama.DefaultTimeout)
	}
	if timeout.Inner.Name() != "mlx" {
		t.Errorf("timed inner channel name = %q, want mlx", timeout.Inner.Name())
	}
}

func TestDefaultRouting_DebugRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	routing, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := router.FromConfig(routing, nil)
	tests := []struct {
		verb, channel, model, effort string
	}{
		{"debug.sweep", "agy", "Gemini 3.1 Pro (High)", ""},
		{"debug.review.codex", "codex", "", "high"},
		{"debug.review.claude", "claude", "sonnet", ""},
	}
	for _, tt := range tests {
		t.Run(tt.verb, func(t *testing.T) {
			got, err := r.Route(context.Background(), router.Request{Verb: tt.verb, Signals: []string{signals.SigDebug}})
			if err != nil {
				t.Fatal(err)
			}
			if got.Channel != tt.channel || got.Model != tt.model || got.Effort != tt.effort {
				t.Errorf("decision = %+v", got)
			}
			if got.BlockedByBudget {
				t.Error("seeded debug route unexpectedly blocked")
			}
		})
	}
}

func TestDefaultRoutingReadSweepRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	routing, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := router.FromConfig(routing, nil)
	for _, verb := range []string{"dead-code", "map-impact", "cross-repo"} {
		t.Run(verb, func(t *testing.T) {
			got, err := r.Route(context.Background(), router.Request{Verb: verb})
			if err != nil {
				t.Fatal(err)
			}
			if got.Channel != "agy" || got.Model != "Gemini 3.1 Pro (High)" {
				t.Errorf("%s decision = %+v", verb, got)
			}
			if len(got.Fallback) != 2 || got.Fallback[0].Channel != "claude" || got.Fallback[0].Model != "sonnet" || got.Fallback[1].Channel != "codex" {
				t.Errorf("%s fallback = %+v", verb, got.Fallback)
			}
		})
	}
}

func TestDefaultRoutingPRDraftRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	routing, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := router.FromConfig(routing, nil)
	for _, verb := range []string{"pr.title", "pr.body"} {
		t.Run(verb, func(t *testing.T) {
			got, err := r.Route(context.Background(), router.Request{Verb: verb})
			if err != nil {
				t.Fatal(err)
			}
			if got.Channel != "mlx" || got.Model != channelmlx.DefaultModel {
				t.Errorf("decision = %+v", got)
			}
			if len(got.Fallback) != 2 ||
				got.Fallback[0].Channel != "ollama" || got.Fallback[0].Model != "qwen2.5-coder:7b" ||
				got.Fallback[1].Channel != "claude" || got.Fallback[1].Model != "haiku" {
				t.Errorf("fallback = %+v", got.Fallback)
			}
		})
		t.Run(verb+" complex", func(t *testing.T) {
			got, err := r.Route(context.Background(), router.Request{Verb: verb, Signals: []string{"complex"}})
			if err != nil {
				t.Fatal(err)
			}
			if got.Channel != "claude" || got.Model != "sonnet" || len(got.Fallback) != 1 || got.Fallback[0].Channel != "codex" {
				t.Errorf("complex decision = %+v", got)
			}
		})
	}
}

func TestDefaultRoutingGruntRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	routing, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := router.FromConfig(routing, nil)
	for _, tt := range []struct {
		name    string
		signals []string
	}{
		{name: "trivial", signals: []string{"trivial"}},
		{name: "ordinary"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.Route(context.Background(), router.Request{Verb: "grunt", Signals: tt.signals})
			if err != nil {
				t.Fatal(err)
			}
			if got.Channel != "mlx" || got.Model != channelmlx.DefaultModel {
				t.Errorf("decision = %+v", got)
			}
			if len(got.Fallback) != 1 || got.Fallback[0].Channel != "ollama" || got.Fallback[0].Model != "qwen2.5-coder:7b" {
				t.Errorf("fallback = %+v", got.Fallback)
			}
		})
	}
}

func TestGruntMissingMLXFallsBackWithinCall(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "routing.toml")
	if err := os.WriteFile(path, []byte(defaultRoutingTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	routing, err := config.LoadRoutingFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tracker, err := budget.New(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracker.Close() })
	ollama := &recordingChannel{}
	a := &app{
		router:  router.FromConfig(routing, tracker),
		tracker: tracker,
		channels: map[string]channel.Channel{
			"mlx":    channelmlx.New(),
			"ollama": ollama,
		},
	}
	resp, picked, err := sendWithFallback(a, context.Background(), "test-project",
		router.Request{Verb: "grunt", Signals: []string{"trivial"}},
		channel.Request{Prompt: "say ok"}, true)
	if err != nil {
		t.Fatalf("missing MLX must fall through to Ollama: %v", err)
	}
	if picked.Channel != "ollama" || picked.Model != "qwen2.5-coder:7b" || resp.Text != "ok" {
		t.Fatalf("fallback response=%+v picked=%+v", resp, picked)
	}
	if ollama.last.Model != "qwen2.5-coder:7b" {
		t.Errorf("Ollama request model = %q", ollama.last.Model)
	}
}

type oneShotFallbackChannel struct {
	err   error
	calls int
}

func (c *oneShotFallbackChannel) Name() string { return "one-shot-fallback-test" }

func (c *oneShotFallbackChannel) BudgetState(context.Context) (channel.Budget, error) {
	return channel.Budget{}, nil
}

func (c *oneShotFallbackChannel) Send(context.Context, channel.Request) (channel.Response, error) {
	c.calls++
	if c.err != nil {
		return channel.Response{}, c.err
	}
	return channel.Response{Text: "ok"}, nil
}

type oneShotFallbackBreaker map[string]bool

func (b oneShotFallbackBreaker) Broken(_ context.Context, channel string) bool {
	return b[channel]
}

func TestSendWithFallbackSkipsCircuitOpenHop(t *testing.T) {
	dir := t.TempDir()
	tracker, err := budget.New(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracker.Close() })

	primary := &oneShotFallbackChannel{err: os.ErrNotExist}
	firstFallback := &oneShotFallbackChannel{err: os.ErrInvalid}
	blocked := &oneShotFallbackChannel{}
	final := &oneShotFallbackChannel{}
	r := router.FromConfig(config.Routing{Rules: []config.Rule{{
		Verb:     "grunt",
		Use:      "ollama:primary",
		Fallback: []string{"codex:first", "claude:haiku", "agy:final"},
	}}}, tracker)
	r.Breaker = oneShotFallbackBreaker{"claude": true}
	a := &app{
		router:  r,
		tracker: tracker,
		channels: map[string]channel.Channel{
			"ollama": primary,
			"codex":  firstFallback,
			"claude": blocked,
			"agy":    final,
		},
	}

	resp, picked, err := sendWithFallback(a, context.Background(), "test-project",
		router.Request{Verb: "grunt"}, channel.Request{Prompt: "say ok"}, true)
	if err != nil {
		t.Fatalf("available fallback after circuit-open hop must succeed: %v", err)
	}
	if picked.Channel != "agy" || resp.Text != "ok" {
		t.Fatalf("fallback response=%+v picked=%+v", resp, picked)
	}
	if primary.calls != 1 || firstFallback.calls != 1 || blocked.calls != 0 || final.calls != 1 {
		t.Fatalf("primary/first/blocked/final calls = %d/%d/%d/%d, want 1/1/0/1",
			primary.calls, firstFallback.calls, blocked.calls, final.calls)
	}
}
