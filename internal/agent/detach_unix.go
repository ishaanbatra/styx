//go:build unix

package agent

import (
	"os/exec"
	"syscall"
	"time"
)

// detachSysProcAttr puts a detached turn's CLI in its own session (and
// therefore its own process group, pgid == pid): it survives the spawning
// server's death, receives no terminal signals, and remains group-killable
// by pid alone from any later styx lifetime.
func detachSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// killDetachedGroup delivers the standard graceful kill to a detached
// turn's whole process group by pid alone: SIGTERM, up to grace for the
// group to flush and exit (observed via the reaper channel when this
// process spawned it, a pid probe otherwise), then a group SIGKILL sweep —
// ESRCH (already gone) is the happy case. It returns only once the direct
// process is confirmed dead (bounded), so the caller's post-kill drain sees
// the final flush and a retry's O_TRUNC re-spawn cannot race a dying
// writer.
func killDetachedGroup(pid int, grace time.Duration, exitCh chan struct{}) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) && detachedAlive(pid, exitCh) {
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	confirm := time.Now().Add(2 * time.Second) // SIGKILL is not ignorable; this converges fast
	for time.Now().Before(confirm) && detachedAlive(pid, exitCh) {
		time.Sleep(10 * time.Millisecond)
	}
}

// pidAlive probes a non-child pid (signal 0). EPERM still means alive.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
