package main

// Agent-turn limit resolution shared by the MCP conductor and the REPL.
// Philosophy (see internal/agent.Runner): liveness watchdogs — first-event
// and no-output stall — are the primary hang detectors; the wall clock is a
// generous backstop so slow-but-healthy implementation dispatches are never
// killed for merely taking long. routing.toml's [budget.<cli>]
// turn_timeout_minutes / stall_minutes override the defaults per CLI;
// timeout_minutes (the channel-send key) is honored as a legacy fallback for
// the backstop so pre-split configs keep working.

import (
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/config"
)

const (
	// defaultCloudBackstop bounds claude/codex turns. Their event streams
	// give stall detection, so the wall clock only catches active-but-
	// looping agents and can be generous.
	defaultCloudBackstop = 120 * time.Minute
	// defaultAgyBackstop bounds agy turns. agy doesn't stream events, so
	// the wall clock is its only hang detector — keep it tighter.
	defaultAgyBackstop = 30 * time.Minute
	// defaultStall kills a streaming turn with no events for this long.
	// Generous on purpose: one long silent tool call (a full test suite,
	// a build) must not read as a hang.
	defaultStall = 15 * time.Minute
)

// agentLimits resolves per-CLI turn limits from routing.toml.
func agentLimits(r config.Routing) map[string]agent.CLILimits {
	mk := func(cap config.ChannelCap, backstop time.Duration) agent.CLILimits {
		l := agent.CLILimits{Timeout: backstop, Stall: defaultStall}
		switch {
		case cap.TurnTimeoutMinutes > 0:
			l.Timeout = time.Duration(cap.TurnTimeoutMinutes) * time.Minute
		case cap.TimeoutMinutes > 0:
			// Legacy fallback: before turn_timeout_minutes existed, the
			// channel-send key also bounded agent turns.
			l.Timeout = time.Duration(cap.TimeoutMinutes) * time.Minute
		}
		if cap.StallMinutes > 0 {
			l.Stall = time.Duration(cap.StallMinutes) * time.Minute
		}
		return l
	}
	agy := mk(r.Budget.Agy, defaultAgyBackstop)
	agy.Stall = 0 // no event stream to watch
	return map[string]agent.CLILimits{
		"claude": mk(r.Budget.Claude, defaultCloudBackstop),
		"codex":  mk(r.Budget.Codex, defaultCloudBackstop),
		"agy":    agy,
	}
}
