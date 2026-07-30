//go:build windows

package agent

import (
	"os/exec"
	"time"
)

// configureKill (Windows): there is no SIGTERM/process-group equivalent that
// CLIs reliably handle, so cancellation keeps Go's default hard kill; the
// grace window still applies via WaitDelay for the pipe-drain path, and the
// reap func is a no-op (child-process trees are orphaned on Windows — a known
// tiered-platform asymmetry with unix). Must be called before cmd.Start.
func configureKill(cmd *exec.Cmd, grace time.Duration) (reap func()) {
	cmd.WaitDelay = grace
	return func() {}
}
