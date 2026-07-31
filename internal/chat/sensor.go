package chat

// Context sensing: after each turn the frontend asks how full the live host
// session is, and the handoff engine triggers on the answer. The host's own
// on-disk records are ground truth (agent.HostSessionFor — claude project
// transcript, codex rollout file; both verified against the hosts' own
// meters); the thread's runner meter is only a fallback when the records
// are unreadable. No PTY anywhere — polling files is the verified design.

import "github.com/ishaanbatra/styx/internal/agent"

// ContextPct reports the live session's context fill as a percentage
// (0-100). ok is false before the first turn or when neither the host
// records nor the runner meter can produce a number.
func (c *Conversation) ContextPct() (float64, bool) {
	st := c.thread.Snapshot()
	if st.SessionID == "" {
		return 0, false
	}
	hostInfo := c.opts.HostInfo
	if hostInfo == nil {
		hostInfo = agent.HostSessionFor
	}
	tokens, window := st.ContextTokens, st.ContextWindow
	if hs, ok := hostInfo(st.CLI, c.opts.WorkDir, st.SessionID); ok {
		tokens = hs.ContextTokens
		if hs.ContextWindow > 0 {
			window = hs.ContextWindow
		}
	}
	if window <= 0 {
		window = c.adapter.ContextWindow()
	}
	if tokens <= 0 || window <= 0 {
		return 0, false
	}
	return float64(tokens) / float64(window) * 100, true
}
