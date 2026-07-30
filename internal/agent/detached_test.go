//go:build unix

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
)

func detachedFixture(t *testing.T) (*DetachedRunner, *Thread) {
	t.Helper()
	th := &Thread{Name: "claude", CLI: "claude"}
	dir := t.TempDir()
	return &DetachedRunner{
		Adapter:    &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:     th,
		WorkDir:    dir,
		OutputPath: filepath.Join(dir, "out.jsonl"),
		ErrPath:    filepath.Join(dir, "err.log"),
	}, th
}

// TestDetachedTurnHappyPath: a detached turn writes its stream to the output
// file, and Watch recovers the same TurnResult the attached runner would —
// text, token usage, session id.
func TestDetachedTurnHappyPath(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-det")
	t.Setenv("FAKEAGENT_TEXT", "detached hi")
	t.Setenv("FAKEAGENT_IN", "111")
	t.Setenv("FAKEAGENT_OUT", "22")
	r, th := detachedFixture(t)
	pid := 0
	r.OnStart = func(p int) { pid = p }

	res, err := r.Send(context.Background(), "go", "", nil, false)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Text != "detached hi" || res.InputTokens != 111 || res.OutputTokens != 22 {
		t.Errorf("res = %+v", res)
	}
	if th.SessionID != "sess-det" {
		t.Errorf("SessionID = %q", th.SessionID)
	}
	if pid <= 0 {
		t.Errorf("OnStart pid = %d, want the spawned pid", pid)
	}
	if b, err := os.ReadFile(r.OutputPath); err != nil || len(b) == 0 {
		t.Errorf("output file must hold the stream (err %v, %d bytes)", err, len(b))
	}
}

// TestDetachedWatchCancelDoesNotKillTheTurn: cancelling the WATCHER detaches
// it — the subprocess keeps running (the survival property: a dying server
// takes its watch down, never the work). A fresh adopt-watch then recovers
// the completed result.
func TestDetachedWatchCancelDoesNotKillTheTurn(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-surv")
	t.Setenv("FAKEAGENT_TEXT", "survived")
	t.Setenv("FAKEAGENT_STALL", "1") // still running when the watcher dies
	r, _ := detachedFixture(t)
	var pid int
	r.OnStart = func(p int) { pid = p }

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond) // init lands, then the "server" dies
		cancel()
	}()
	_, err := r.Send(ctx, "go", "", nil, false)
	if !errors.Is(err, ErrWatchDetached) {
		t.Fatalf("want ErrWatchDetached, got %v", err)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the turn must survive its watcher")
	}

	// A new lifetime adopts by pid + output file and recovers the result.
	th2 := &Thread{Name: "claude", CLI: "claude"}
	r2 := &DetachedRunner{
		Adapter: &ClaudeAdapter{BinPath: fakeBin(t)}, Thread: th2,
		OutputPath: r.OutputPath, ErrPath: r.ErrPath,
		AdoptPID: pid, AdoptStarted: time.Now().Add(-time.Second),
	}
	res, err := r2.Send(context.Background(), "", "", nil, false)
	if err != nil {
		t.Fatalf("adopted watch: %v", err)
	}
	if res.Text != "survived" {
		t.Errorf("adopted text = %q", res.Text)
	}
	if th2.SessionID != "sess-surv" {
		t.Errorf("adopted SessionID = %q", th2.SessionID)
	}
}

// TestDetachedAdoptDeadWithResult: a process that finished while no server
// was alive is fully recoverable — the output file holds the whole stream,
// so adoption returns the result instead of declaring a loss.
func TestDetachedAdoptDeadWithResult(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-cold")
	t.Setenv("FAKEAGENT_TEXT", "cold result")
	r, _ := detachedFixture(t)
	var pid int
	r.OnStart = func(p int) { pid = p }
	if _, err := r.Send(context.Background(), "go", "", nil, false); err != nil {
		t.Fatalf("Send: %v", err)
	}

	th2 := &Thread{Name: "claude", CLI: "claude"}
	r2 := &DetachedRunner{
		Adapter: &ClaudeAdapter{BinPath: fakeBin(t)}, Thread: th2,
		OutputPath: r.OutputPath, ErrPath: r.ErrPath,
		AdoptPID: pid, AdoptStarted: time.Now().Add(-time.Minute),
	}
	res, err := r2.Send(context.Background(), "", "", nil, false)
	if err != nil {
		t.Fatalf("cold adopt: %v", err)
	}
	if res.Text != "cold result" {
		t.Errorf("text = %q", res.Text)
	}
}

// TestDetachedStallKillsProcessGroup: the detached watchdogs keep the same
// contract as the attached runner — a stalled turn is group-killed (TERM,
// grace, KILL) with a typed stall TimeoutError, and a TERM-ignoring
// grandchild dies with the group.
func TestDetachedStallKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("FAKEAGENT_SESSION", "sess-dstall")
	t.Setenv("FAKEAGENT_STALL", "60")
	t.Setenv("FAKEAGENT_CHILD_PIDFILE", pidFile)
	r, th := detachedFixture(t)
	r.StallTimeout = 150 * time.Millisecond
	r.KillGrace = 300 * time.Millisecond

	start := time.Now()
	_, err := r.Send(context.Background(), "go", "", nil, false)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("stall kill took %s", elapsed)
	}
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutStall {
		t.Fatalf("want stall TimeoutError, got %v", err)
	}
	if th.SessionID != "sess-dstall" {
		t.Errorf("SessionID = %q — stall kill preserves the session", th.SessionID)
	}
	b, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	child, cerr := strconv.Atoi(strings.TrimSpace(string(b)))
	if cerr != nil {
		t.Fatalf("child pid %q: %v", b, cerr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(child, 0) != nil {
			return // group kill reached the grandchild
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(child, syscall.SIGKILL)
	t.Fatal("grandchild survived the detached group kill")
}

// TestManagerDispatchDetached: a dispatch with Detach IO runs through the
// detached runner but keeps the manager lifecycle — result, session capture,
// board outcome, pid persistence hook.
func TestManagerDispatchDetached(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-mdet")
	t.Setenv("FAKEAGENT_TEXT", "managed detached")
	fx := newManagerFixture(t, 200000)
	fx.m.Board = activity.NewBoard()
	dir := t.TempDir()
	var pid int
	res, err := fx.m.Dispatch(context.Background(), DispatchSpec{
		CLI: "claude", Message: "go",
		Detach: &DetachedIO{
			OutputPath: filepath.Join(dir, "out.jsonl"),
			ErrPath:    filepath.Join(dir, "err.log"),
			OnStart:    func(p int) { pid = p },
		},
	}, nil)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if res.Text != "managed detached" {
		t.Errorf("text = %q", res.Text)
	}
	if pid <= 0 {
		t.Errorf("pid hook not called")
	}
	th := fx.m.Threads.Get("claude", "claude")
	if th.SessionID != "sess-mdet" {
		t.Errorf("SessionID = %q", th.SessionID)
	}
	snap := fx.m.Board.Snapshot()
	if len(snap) != 1 || snap[0].Outcome != activity.OutcomeOK {
		t.Errorf("board = %+v", snap)
	}
}

// TestManagerDispatchAdopt: an adopt-mode dispatch (pid + output file from a
// previous lifetime) recovers the result through the same manager lifecycle
// and never re-runs anything, even when recovery paths would normally fire.
func TestManagerDispatchAdopt(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-madopt")
	t.Setenv("FAKEAGENT_TEXT", "from before")
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)

	// Lifetime 1: run detached to completion.
	fx1 := newManagerFixture(t, 200000)
	dir := t.TempDir()
	io := &DetachedIO{OutputPath: filepath.Join(dir, "out.jsonl"), ErrPath: filepath.Join(dir, "err.log")}
	var pid int
	io.OnStart = func(p int) { pid = p }
	if _, err := fx1.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go", Detach: io}, nil); err != nil {
		t.Fatalf("lifetime 1: %v", err)
	}

	// Lifetime 2: adopt. The dead pid + complete file must yield the result
	// with exactly zero new CLI invocations.
	before, _ := os.ReadFile(log)
	fx2 := newManagerFixture(t, 200000)
	res, err := fx2.m.Dispatch(context.Background(), DispatchSpec{
		CLI: "claude", Message: "",
		Detach: &DetachedIO{OutputPath: io.OutputPath, ErrPath: io.ErrPath,
			AdoptPID: pid, AdoptStarted: time.Now().Add(-time.Minute)},
	}, nil)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.Text != "from before" {
		t.Errorf("text = %q", res.Text)
	}
	after, _ := os.ReadFile(log)
	if len(after) != len(before) {
		t.Errorf("adoption must not invoke the CLI (args log grew by %d bytes)", len(after)-len(before))
	}
}

// TestDetachedSilentSpawnIsSpawnPhase: a detached turn that never produced a
// byte is a hung SPAWN even when the stall limit is tighter than the spawn
// limit — the stall watchdog must not arm before first output, or the
// manager's free spawn-retry never fires for detached dispatches.
func TestDetachedSilentSpawnIsSpawnPhase(t *testing.T) {
	t.Setenv("FAKEAGENT_SLEEP", "20")
	r, _ := detachedFixture(t)
	r.StallTimeout = 150 * time.Millisecond // tighter than the spawn limit
	r.FirstEventTimeout = 500 * time.Millisecond
	r.KillGrace = 200 * time.Millisecond

	_, err := r.Send(context.Background(), "go", "", nil, false)
	te, ok := AsTimeout(err)
	if !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	if te.Phase != TimeoutSpawn {
		t.Fatalf("phase = %q, want spawn — zero output is a hung spawn, not a stall", te.Phase)
	}
	if te.SawOutput {
		t.Error("SawOutput = true for a silent spawn")
	}
}
