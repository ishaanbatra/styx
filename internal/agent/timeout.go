package agent

import (
	"errors"
	"fmt"
	"time"
)

// TimeoutPhase says which watchdog ended a turn. The three phases carry very
// different recovery semantics: spawn means nothing ran (retry is free), stall
// and deadline mean real work was interrupted (the session is preserved so a
// follow-up dispatch resumes it — never silently re-run from scratch).
type TimeoutPhase string

const (
	// TimeoutSpawn: the CLI produced no first event after launch (hung
	// spawn, e.g. blocked reading stdin). No session, no work — retryable.
	TimeoutSpawn TimeoutPhase = "spawn"
	// TimeoutStall: the CLI stopped emitting events mid-run for longer than
	// the stall limit. The strongest hang signal for streaming CLIs.
	TimeoutStall TimeoutPhase = "stall"
	// TimeoutDeadline: the wall-clock backstop expired. With stall detection
	// active this catches active-but-looping agents, not hangs.
	TimeoutDeadline TimeoutPhase = "deadline"
)

// DefaultFirstEventTimeout bounds the wait for a streaming CLI's first event.
// Healthy agents emit their init event within seconds of launch; a spawn that
// stays silent this long is hung and can be retried at zero cost.
const DefaultFirstEventTimeout = 2 * time.Minute

// defaultKillGrace is the SIGTERM→SIGKILL grace window, enforced by
// configureKill's own group-kill timer and reap sweep (WaitDelay sits
// slightly past it purely as the pipe-close backstop): long enough for a CLI
// to flush and exit cleanly, short enough that a SIGTERM-ignoring process
// doesn't stall the queue. It also bounds the post-result drain — how long a
// finished turn waits for a lingering process before cutting it loose.
const defaultKillGrace = 60 * time.Second

// TimeoutError is the typed terminal state of a timed-out turn, so callers
// (registry, watch, collect, budget rows) can report "timeout" instead of a
// bare "signal: killed" and decide recovery per phase.
type TimeoutError struct {
	CLI          string
	Phase        TimeoutPhase
	Limit        time.Duration
	LastActivity string // last board summary before the stall ("" if none)
	SawOutput    bool   // output lines were seen before the kill fired — for
	// spawn timeouts this is retry evidence: the CLI was doing something
	// (protocol drift, not a hung spawn), so a re-run is not free
}

func (e *TimeoutError) Error() string {
	switch e.Phase {
	case TimeoutSpawn:
		if e.SawOutput {
			return fmt.Sprintf("%s emitted output but no parseable event within %s of launch (protocol drift?)", e.CLI, e.Limit)
		}
		return fmt.Sprintf("%s produced no output within %s of launch (hung spawn)", e.CLI, e.Limit)
	case TimeoutStall:
		if e.LastActivity != "" {
			return fmt.Sprintf("%s stalled: no output for %s (last activity: %s)", e.CLI, e.Limit, e.LastActivity)
		}
		return fmt.Sprintf("%s stalled: no output for %s", e.CLI, e.Limit)
	default:
		return fmt.Sprintf("%s hit the %s wall-clock limit while still active", e.CLI, e.Limit)
	}
}

// AsTimeout unwraps err to its TimeoutError, if it is one.
func AsTimeout(err error) (*TimeoutError, bool) {
	var te *TimeoutError
	if errors.As(err, &te) {
		return te, true
	}
	return nil, false
}
