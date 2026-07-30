package chat

// /rc relay: promote the live claude session to a Remote Control server so
// a phone can attach and drive it. `claude remote-control --session-id
// <sid>` is Remote Control's OWN resume surface — combining
// `--remote-control` with `--resume` is not a documented path (verified).
//
// GATED WORK — test result 2026-07-30: this promotion path DOES NOT work
// for headless-built sessions. `remote-control --session-id` looks the id
// up SERVER-side, and the server only knows its own session namespace
// (`session_01…`), not local transcript UUIDs — the lookup fails before
// any phone is involved ("could not reach the server to look up session",
// a misleading message: baseline `claude remote-control` connects fine
// from the same shell, no TTY needed). The relay must move to the spec's
// re-seed fallback: spawn a fresh remote-control server (which pre-creates
// a server-side session in the cwd) seeded via the handoff summary, and
// hand THAT to the phone. [chat] rc_enabled stays false until the re-seed
// path lands; the architecture does not change.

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
