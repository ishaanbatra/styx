//go:build unix

package agent

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// configureKill makes a turn's subprocess die gracefully and completely: the
// CLI runs in its own process group, and context cancellation delivers
// SIGTERM to the whole group (the agent and its children — test runs, builds
// — together), escalating to a group-wide SIGKILL after the grace window.
// Go's own WaitDelay escalation is not enough here: it hard-kills only the
// direct child, so a SIGTERM-ignoring grandchild would survive forever.
// configureKill owns the escalation instead — a timer SIGKILLs the group at
// grace, and the returned reap func (which the caller must run after Wait
// returns) sweeps any stragglers immediately and stops the timer. WaitDelay
// is still set slightly past grace as the last-resort pipe-close backstop, so
// a pipe-holding straggler outside the group cannot block Wait. Must be
// called before cmd.Start.
func configureKill(cmd *exec.Cmd, grace time.Duration) (reap func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var mu sync.Mutex
	var killTimer *time.Timer
	canceled := false
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		pgid := cmd.Process.Pid
		mu.Lock()
		canceled = true
		if killTimer == nil {
			killTimer = time.AfterFunc(grace, func() {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			})
		}
		mu.Unlock()
		err := syscall.Kill(-pgid, syscall.SIGTERM)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = grace + 5*time.Second
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if killTimer != nil {
			killTimer.Stop()
		}
		if canceled && cmd.Process != nil {
			// The direct child is gone (Wait returned); sweep the rest of the
			// group. ESRCH — the group already empty — is the happy case.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}
