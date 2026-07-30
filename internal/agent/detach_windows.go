//go:build windows

package agent

import (
	"os/exec"
	"syscall"
	"time"
)

// detachSysProcAttr (Windows): a new process group detaches the CLI from
// this console's ctrl events; children do not die with their parent on
// Windows, so the turn survives the server as on unix.
func detachSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// killDetachedGroup (Windows): no reliable group signal — terminate the
// direct process after the grace (grandchild trees are orphaned, the same
// documented tiered-platform asymmetry as the attached runner's kill).
func killDetachedGroup(pid int, grace time.Duration, exitCh chan struct{}) {
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) && detachedAlive(pid, exitCh) {
		time.Sleep(20 * time.Millisecond)
	}
	if h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		_ = syscall.TerminateProcess(h, 1)
		_ = syscall.CloseHandle(h)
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
