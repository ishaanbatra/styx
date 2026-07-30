package chat

// /rc relay: promote the live claude session to a Remote Control server so
// a phone can attach and drive it. `claude remote-control --session-id
// <sid>` is Remote Control's OWN resume surface — combining
// `--remote-control` with `--resume` is not a documented path (verified).
//
// GATED WORK: whether a headless-built session shows its history on the
// phone is the design's one unverified assumption (phone test 2, manual).
// Callers gate this behind [chat] rc_enabled; if the test fails, the
// promotion still uses this path but must re-seed — the architecture does
// not change.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// RCRelay runs the Remote Control promotion as a visible foreground child
// that owns the terminal until the user exits it; the conversation's
// single-owner lock is held throughout, so no chat turn can interleave
// with the phone's. Dies with chat (it IS chat's foreground process while
// running). Claude-only: codex remote control is a daemon (`codex
// remote-control start`) and out of scope for the relay.
func RCRelay(ctx context.Context, c *Conversation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.thread.Snapshot()
	if st.CLI != "claude" {
		return errors.New("chat: /rc is claude-only (codex remote control is a daemon, not a session relay)")
	}
	if st.SessionID == "" {
		return errors.New("chat: no live session to promote — say something first")
	}
	cmd := exec.CommandContext(ctx, c.adapter.Bin(),
		"remote-control", "--session-id", st.SessionID, "--name", "styx-chat")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if c.opts.WorkDir != "" {
		cmd.Dir = c.opts.WorkDir
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("remote-control: %w", err)
	}
	return nil
}
