package main

import (
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/config"
)

// TestAgentLimitsResolution: routing.toml keys resolve to per-CLI turn
// limits. turn_timeout_minutes is the agent-turn backstop key;
// timeout_minutes (the channel-send key, 10m default in verb dispatch) is
// honored as a legacy fallback so configs written before the split keep
// bounding turns; stall_minutes tunes the stall watchdog, except agy, whose
// lack of an event stream forces stall off regardless.
func TestAgentLimitsResolution(t *testing.T) {
	cases := []struct {
		name        string
		cap         config.ChannelCap
		cli         string
		wantTimeout time.Duration
		wantStall   time.Duration
	}{
		{"claude-defaults", config.ChannelCap{}, "claude", 120 * time.Minute, 15 * time.Minute},
		{"codex-defaults", config.ChannelCap{}, "codex", 120 * time.Minute, 15 * time.Minute},
		{"agy-defaults", config.ChannelCap{}, "agy", 30 * time.Minute, 0},
		{"turn-key-overrides", config.ChannelCap{TurnTimeoutMinutes: 45}, "claude", 45 * time.Minute, 15 * time.Minute},
		{"legacy-timeout-fallback", config.ChannelCap{TimeoutMinutes: 20}, "codex", 20 * time.Minute, 15 * time.Minute},
		{"turn-key-beats-legacy", config.ChannelCap{TurnTimeoutMinutes: 45, TimeoutMinutes: 20}, "claude", 45 * time.Minute, 15 * time.Minute},
		{"stall-override", config.ChannelCap{StallMinutes: 5}, "claude", 120 * time.Minute, 5 * time.Minute},
		{"agy-stall-stays-off", config.ChannelCap{StallMinutes: 5}, "agy", 30 * time.Minute, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var r config.Routing
			switch c.cli {
			case "claude":
				r.Budget.Claude = c.cap
			case "codex":
				r.Budget.Codex = c.cap
			case "agy":
				r.Budget.Agy = c.cap
			}
			got := agentLimits(r)[c.cli]
			if got.Timeout != c.wantTimeout {
				t.Errorf("Timeout = %v, want %v", got.Timeout, c.wantTimeout)
			}
			if got.Stall != c.wantStall {
				t.Errorf("Stall = %v, want %v", got.Stall, c.wantStall)
			}
		})
	}
}
