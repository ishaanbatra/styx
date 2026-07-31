//go:build windows

package agent

import (
	"os/exec"
	"syscall"
	"time"
)

// detachedProcess is DETACHED_PROCESS: the child gets no console at all
// (its stdio are files), so closing the terminal window hosting the styx
// stack cannot take the turn down with it.
const detachedProcess = 0x00000008

// detachSysProcAttr (Windows): a new process group exempts the CLI from
// this console's ctrl events, and DETACHED_PROCESS unbinds it from the
// console entirely so the turn survives the window closing — the closest
// Windows gets to unix Setsid. (A host that wraps its children in a
// kill-on-close job object can still take the turn down; documented
// tiered-platform caveat.)
func detachSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess}
}

// killDetachedGroup (Windows): no reliable group signal and nothing
// graceful to offer a detached pid, so terminate immediately (matching the
// attached runner's Windows hard-kill semantics; grandchild trees are
// orphaned — the same documented tiered-platform asymmetry) and confirm
// death boundedly so the caller's post-kill drain sees the final flush.
func killDetachedGroup(pid int, grace time.Duration, exitCh chan struct{}) {
	if h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		_ = syscall.TerminateProcess(h, 1)
		_ = syscall.CloseHandle(h)
	}
	confirm := time.Now().Add(2 * time.Second)
	for time.Now().Before(confirm) && detachedAlive(pid, exitCh) {
		time.Sleep(10 * time.Millisecond)
	}
}

// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION,
// absent from the std syscall package.
const processQueryLimitedInformation = 0x1000

// pidAlive probes a non-child pid via its exit code (259 = STILL_ACTIVE).
func pidAlive(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}
