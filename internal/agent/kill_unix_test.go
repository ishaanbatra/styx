//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestKillEscalatesToProcessGroup: a SIGTERM-ignoring grandchild of a killed
// turn must be SIGKILLed with the rest of the process group. Go's own
// WaitDelay escalation hard-kills only the direct child — without styx owning
// the group escalation, the agent dies but its wedged build/test grandchild
// lives on unbounded.
func TestKillEscalatesToProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("FAKEAGENT_SESSION", "sess-tree")
	t.Setenv("FAKEAGENT_STALL", "60")
	t.Setenv("FAKEAGENT_CHILD_PIDFILE", pidFile)
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:      &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:       th,
		StallTimeout: 150 * time.Millisecond,
		KillGrace:    300 * time.Millisecond,
	}
	_, err := r.Send(context.Background(), "go", "", nil, false)
	if _, ok := AsTimeout(err); !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	b, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("grandchild pid file: %v", rerr)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
	if perr != nil {
		t.Fatalf("parse pid %q: %v", b, perr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return // dead — the group kill reached it
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL) // don't leak it past the test
	t.Fatal("SIGTERM-ignoring grandchild survived the kill — the process group was never SIGKILLed")
}
