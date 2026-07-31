package chat

// Handoff: when the live session's context crosses the threshold, styx
// extracts a summary and continues on a fresh session of the SAME host,
// invisibly to the user. The extraction never disturbs the live session on
// claude — `--fork-session` is the verified byte-safe primitive — and on
// codex (no headless fork) the summary is rendered over the rollout
// transcript by a local model, falling back to one appended summarization
// turn on a session that is being retired anyway.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/ishaanbatra/styx/internal/agent"
)

// DefaultHandoffPct is the context fill that triggers a handoff — safely
// below claude's ~95% auto-compact and codex's auto-compact limit, so styx
// acts before the host does.
const DefaultHandoffPct = 80

// handoffPrompt is the summary extraction prompt (the verified fork
// invocation's payload).
const handoffPrompt = `Summarize the state of this session for handoff to a fresh session: the goal, decisions made, files and paths involved, what's done, and what's next. Short dense bullets.`

// NeedsHandoff reports the current context fill and whether it crossed the
// handoff threshold. Call after a turn completes — never mid-turn.
func (c *Conversation) NeedsHandoff() (float64, bool) {
	pct, ok := c.ContextPct()
	if !ok {
		return 0, false
	}
	limit := c.opts.HandoffPct
	if limit <= 0 {
		limit = DefaultHandoffPct
	}
	return pct, pct >= limit
}

// Handoff extracts a summary of the live session and retires it; the next
// Turn starts a fresh session on the same host seeded with the summary.
// The caller narrates (one-line notice) — this method is silent.
func (c *Conversation) Handoff(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.thread.Snapshot()
	if st.SessionID == "" {
		return errors.New("chat: nothing to hand off (no live session)")
	}
	var summary string
	var err error
	switch st.CLI {
	case "claude":
		summary, err = c.claudeForkSummary(ctx, st.SessionID)
	case "codex":
		summary, err = c.codexSummary(ctx)
	default:
		return fmt.Errorf("chat: no handoff path for host %q", st.CLI)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(summary) == "" {
		return errors.New("chat: empty handoff summary; keeping the live session")
	}
	c.thread.Reseed(summary)
	if err := c.opts.Store.Save(); err != nil {
		return fmt.Errorf("save handoff state: %w", err)
	}
	return nil
}

// Switch moves the conversation to a different host — the ONLY way a chat
// changes hosts (routing and budget signals never do). The live session's
// state travels: a summary is extracted from the old host (same paths as
// Handoff) and seeds the first turn on the new one.
func (c *Conversation) Switch(ctx context.Context, host string) error {
	if err := validHost(host); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.thread.Snapshot()
	if st.CLI == host {
		return fmt.Errorf("chat: already on %s", host)
	}
	summary := st.LastDistillation // a never-started session keeps its seed
	if st.SessionID != "" {
		var err error
		switch st.CLI {
		case "claude":
			summary, err = c.claudeForkSummary(ctx, st.SessionID)
		case "codex":
			summary, err = c.codexSummary(ctx)
		}
		if err != nil {
			return fmt.Errorf("extract switch summary: %w", err)
		}
	}
	c.thread.SwitchCLI(host, summary)
	c.adapter = c.adapterFor(host)
	c.writable = false // a sandbox grant never crosses hosts
	if err := c.opts.Store.Save(); err != nil {
		return fmt.Errorf("save switch state: %w", err)
	}
	return nil
}

// claudeForkSummary asks a throwaway fork of the live session for the
// handoff summary: `claude -p --resume <sid> --fork-session` is verified to
// leave the original transcript byte-identical while the fork inherits full
// context. The fork's session id is discarded.
func (c *Conversation) claudeForkSummary(ctx context.Context, sid string) (string, error) {
	if c.opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.Timeout)
		defer cancel()
	}
	args := []string{"--resume", sid, "--fork-session"}
	if c.opts.Model != "" {
		args = append(args, "--model", c.opts.Model)
	}
	args = append(args, "-p", handoffPrompt, "--output-format", "json")
	cmd := exec.CommandContext(ctx, c.adapter.Bin(), args...)
	if c.opts.WorkDir != "" {
		cmd.Dir = c.opts.WorkDir
	}
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("fork summary: claude exited %d: %s", ee.ExitCode(), strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("fork summary: %w", err)
	}
	var res struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
		return "", fmt.Errorf("parse fork summary: %w", err)
	}
	if res.IsError {
		return "", fmt.Errorf("fork summary errored: %s", res.Result)
	}
	return res.Result, nil
}

// codexSummary renders the handoff summary over the rollout transcript via
// the local Summarize hook (ollama); when the transcript or the hook is
// unavailable it falls back to one appended summarization turn — the
// session is being retired, so the growth is harmless.
func (c *Conversation) codexSummary(ctx context.Context) (string, error) {
	if c.opts.Summarize != nil {
		dir := c.opts.CodexSessionsDir
		if dir == "" {
			var err error
			if dir, err = agent.CodexSessionsDir(); err != nil {
				dir = ""
			}
		}
		if dir != "" {
			st := c.thread.Snapshot()
			if msgs, ok := agent.CodexRolloutMessages(dir, st.SessionID); ok {
				s, err := c.opts.Summarize(ctx, handoffPrompt+"\n\n"+strings.Join(msgs, "\n"))
				if err == nil && strings.TrimSpace(s) != "" {
					return s, nil
				}
			}
		}
	}
	run := &agent.Runner{
		Adapter:           c.adapter,
		Thread:            c.thread,
		WorkDir:           c.opts.WorkDir,
		Timeout:           c.opts.Timeout,
		StallTimeout:      c.opts.Stall,
		FirstEventTimeout: agent.DefaultFirstEventTimeout,
	}
	res, err := run.Send(ctx, handoffPrompt, c.opts.Model, c.turnArgs(), true)
	if err != nil {
		return "", fmt.Errorf("appended summary turn: %w", err)
	}
	return res.Text, nil
}
