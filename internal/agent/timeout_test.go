package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
)

// TestRunnerStallTimeoutKillsHungTurn: a CLI that emits its init event and
// then goes silent is killed by the stall watchdog well before the sleep
// finishes, with a typed stall TimeoutError — not a bare "signal: killed".
func TestRunnerStallTimeoutKillsHungTurn(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-stall")
	t.Setenv("FAKEAGENT_STALL", "20")
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:      &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:       th,
		StallTimeout: 150 * time.Millisecond,
	}
	start := time.Now()
	_, err := r.Send(context.Background(), "go", "", nil, false)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("stall watchdog did not kill the turn (took %s)", elapsed)
	}
	te, ok := AsTimeout(err)
	if !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	if te.Phase != TimeoutStall {
		t.Errorf("phase = %q, want %q", te.Phase, TimeoutStall)
	}
	if te.LastActivity != "session started" {
		t.Errorf("LastActivity = %q, want %q", te.LastActivity, "session started")
	}
	if th.SessionID != "sess-stall" {
		t.Errorf("SessionID = %q — a stall kill must keep the session for resume", th.SessionID)
	}
}

// TestRunnerUnparsedOutputIsLiveness: a CLI streaming lines that are not
// protocol events (codex deltas, unknown event types) is alive, not stalled —
// the stall watchdog must count every output line, or a chatty healthy turn
// gets killed as a hang.
func TestRunnerUnparsedOutputIsLiveness(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-chatter")
	t.Setenv("FAKEAGENT_TEXT", "done")
	t.Setenv("FAKEAGENT_CHATTER", "20") // 20 noise lines, 0.1s apart (~2s span)
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:      &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:       th,
		StallTimeout: 700 * time.Millisecond, // < chatter span, 7x the line interval
	}
	res, err := r.Send(context.Background(), "go", "", nil, false)
	if err != nil {
		t.Fatalf("chatty turn killed: %v", err)
	}
	if res.Text != "done" {
		t.Errorf("text = %q", res.Text)
	}
}

// TestRunnerResultDisarmsStallWatchdog: once the result event has parsed the
// turn is semantically complete — a CLI that takes a while to exit afterwards
// must not be killed and reported as a stall timeout for a turn whose output
// was fully received.
func TestRunnerResultDisarmsStallWatchdog(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-linger")
	t.Setenv("FAKEAGENT_TEXT", "done")
	t.Setenv("FAKEAGENT_LINGER", "1") // exit 1s after the result event
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:      &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:       th,
		StallTimeout: 150 * time.Millisecond, // < linger
	}
	res, err := r.Send(context.Background(), "go", "", nil, false)
	if err != nil {
		t.Fatalf("lingering CLI reported as failed turn: %v", err)
	}
	if res.Text != "done" {
		t.Errorf("text = %q", res.Text)
	}
}

// TestRunnerFirstEventTimeoutKillsHungSpawn: a CLI that never produces a
// first byte is killed by the spawn watchdog with the spawn phase.
func TestRunnerFirstEventTimeoutKillsHungSpawn(t *testing.T) {
	t.Setenv("FAKEAGENT_SLEEP", "20")
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:           &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:            th,
		FirstEventTimeout: 150 * time.Millisecond,
	}
	start := time.Now()
	_, err := r.Send(context.Background(), "go", "", nil, false)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("spawn watchdog did not kill the turn (took %s)", elapsed)
	}
	te, ok := AsTimeout(err)
	if !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	if te.Phase != TimeoutSpawn {
		t.Errorf("phase = %q, want %q", te.Phase, TimeoutSpawn)
	}
}

// TestRunnerDeadlineBackstop: the wall-clock backstop still bounds
// non-streaming adapters (no event stream to watch) and reports the
// deadline phase.
func TestRunnerDeadlineBackstop(t *testing.T) {
	th := &Thread{Name: "agy", CLI: "agy"}
	r := &Runner{
		Adapter: &PlainAdapter{
			CLIName: "agy",
			BinPath: "sleep",
			ArgsFn:  func(msg, model string, extra []string) []string { return []string{"20"} },
		},
		Thread:  th,
		Timeout: 150 * time.Millisecond,
	}
	start := time.Now()
	_, err := r.Send(context.Background(), "go", "", nil, false)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("backstop did not kill the turn (took %s)", elapsed)
	}
	te, ok := AsTimeout(err)
	if !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	if te.Phase != TimeoutDeadline {
		t.Errorf("phase = %q, want %q", te.Phase, TimeoutDeadline)
	}
}

// TestRunnerCallerCancelIsNotATimeout: cancelling the caller's own context
// (user interrupt, server shutdown) must not be classified as a timeout.
func TestRunnerCallerCancelIsNotATimeout(t *testing.T) {
	t.Setenv("FAKEAGENT_STALL", "20")
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{Adapter: &ClaudeAdapter{BinPath: fakeBin(t)}, Thread: th}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, err := r.Send(ctx, "go", "", nil, false)
	if err == nil {
		t.Fatal("want error after cancel")
	}
	if _, ok := AsTimeout(err); ok {
		t.Fatalf("caller cancel misclassified as timeout: %v", err)
	}
}

// TestRunnerPostResultDrainIsBounded: after the result event the watchdog
// disarms — but not forever. A process (or a pipe-holding straggler in its
// group) that lingers past the kill grace is cut, and the turn still returns
// its fully-parsed result as a success: the output was complete, only the
// exit was missing.
func TestRunnerPostResultDrainIsBounded(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-cut")
	t.Setenv("FAKEAGENT_TEXT", "done")
	t.Setenv("FAKEAGENT_LINGER", "20") // far past the grace below
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:      &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:       th,
		StallTimeout: 150 * time.Millisecond,
		KillGrace:    300 * time.Millisecond,
	}
	start := time.Now()
	res, err := r.Send(context.Background(), "go", "", nil, false)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("post-result drain unbounded (took %s)", elapsed)
	}
	if err != nil {
		t.Fatalf("completed-output turn reported as failed: %v", err)
	}
	if res.Text != "done" {
		t.Errorf("text = %q, want the parsed result to survive the cut", res.Text)
	}
}

// TestRunnerCallerDeadlineIsNotATimeout: a deadline on the CALLER's context
// is the caller's termination, not the runner's — it must not be reported as
// a wall-clock TimeoutError (with Runner.Timeout unset that error would even
// read "hit the 0s wall-clock limit").
func TestRunnerCallerDeadlineIsNotATimeout(t *testing.T) {
	t.Setenv("FAKEAGENT_STALL", "20")
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{Adapter: &ClaudeAdapter{BinPath: fakeBin(t)}, Thread: th}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := r.Send(ctx, "go", "", nil, false)
	if err == nil {
		t.Fatal("want error after caller deadline")
	}
	if _, ok := AsTimeout(err); ok {
		t.Fatalf("caller deadline misclassified as runner timeout: %v", err)
	}
}

// TestRunnerHealthyTurnUnaffectedByWatchdogs: a normal fast turn with both
// watchdogs armed completes as before.
func TestRunnerHealthyTurnUnaffectedByWatchdogs(t *testing.T) {
	t.Setenv("FAKEAGENT_TEXT", "fine")
	th := &Thread{Name: "claude", CLI: "claude"}
	r := &Runner{
		Adapter:           &ClaudeAdapter{BinPath: fakeBin(t)},
		Thread:            th,
		Timeout:           30 * time.Second,
		StallTimeout:      10 * time.Second,
		FirstEventTimeout: 10 * time.Second,
	}
	res, err := r.Send(context.Background(), "go", "", nil, false)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Text != "fine" {
		t.Errorf("text = %q", res.Text)
	}
}

// TestManagerStallTimeoutNoRerunKeepsSession: a stall timeout must NOT
// trigger the crash-recovery re-run (which would silently redo the task and
// double the damage) and must keep the session id so the next dispatch to
// the thread resumes the interrupted work. The board records the timeout
// outcome so watch can render it distinctly.
func TestManagerStallTimeoutNoRerunKeepsSession(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_SESSION", "sess-keep")
	t.Setenv("FAKEAGENT_STALL", "20")

	fx := newManagerFixture(t, 200000)
	fx.m.Limits = map[string]CLILimits{"claude": {Timeout: 30 * time.Second, Stall: 150 * time.Millisecond}}
	fx.m.Board = activity.NewBoard()

	_, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "long task"}, nil)
	if _, ok := AsTimeout(err); !ok {
		t.Fatalf("want TimeoutError, got %v", err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	// One log entry per CLI invocation; the seeded message spans multiple
	// lines, so count invocations by a per-invocation flag instead of lines.
	if n := strings.Count(string(b), "--output-format"); n != 1 {
		t.Fatalf("dispatch ran %d times; a timeout must never silently re-run the task", n)
	}
	th := fx.m.Threads.Get("claude", "claude")
	if th.SessionID != "sess-keep" {
		t.Errorf("SessionID = %q — timeout must preserve the session for resume", th.SessionID)
	}
	snap := fx.m.Board.Snapshot()
	if len(snap) != 1 || snap[0].Outcome != activity.OutcomeTimeout || !snap[0].Done {
		t.Errorf("board = %+v, want done with timeout outcome", snap)
	}
}

// TestManagerSpawnTimeoutRetriesOnce: a hung spawn produced nothing, so one
// fresh attempt is free — and exactly one.
func TestManagerSpawnTimeoutRetriesOnce(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_SLEEP", "20")

	fx := newManagerFixture(t, 200000)
	fx.m.FirstEvent = 150 * time.Millisecond

	_, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil)
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutSpawn {
		t.Fatalf("want spawn TimeoutError, got %v", err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if n := strings.Count(string(b), "--output-format"); n != 2 {
		t.Fatalf("spawn timeout ran %d attempts, want exactly 2 (one free retry)", n)
	}
}

// TestManagerLateSpawnOutputSuppressesRetry: a spawn-timeout kill whose
// output arrived late — after the watchdog fired, e.g. flushed during the
// kill grace — established a real session. Re-running would resume the killed
// session and re-deliver the same message; the retry must be suppressed and
// the late session id preserved for resume.
func TestManagerLateSpawnOutputSuppressesRetry(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_SESSION", "sess-late")
	t.Setenv("FAKEAGENT_TRAP_TERM", "1") // survive the SIGTERM, flush the stream
	t.Setenv("FAKEAGENT_SLEEP", "1")     // silent past the spawn watchdog

	fx := newManagerFixture(t, 200000)
	fx.m.FirstEvent = 150 * time.Millisecond

	_, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil)
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutSpawn {
		t.Fatalf("want spawn TimeoutError, got %v", err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if n := strings.Count(string(b), "--output-format"); n != 1 {
		t.Fatalf("dispatch ran %d times; late output means work may have happened — never blindly re-run", n)
	}
	th := fx.m.Threads.Get("claude", "claude")
	if th.SessionID != "sess-late" {
		t.Errorf("SessionID = %q — the late session must be preserved for resume", th.SessionID)
	}
}

// TestManagerDriftSpawnTimeoutSuppressesRetry: a spawn timeout that fired
// while output WAS flowing (nothing parseable — protocol drift) is not a free
// retry: the CLI was doing real, possibly repo-mutating work. Surface the
// timeout instead of re-running.
func TestManagerDriftSpawnTimeoutSuppressesRetry(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_PROTO", "codex") // no claude-parseable init line
	t.Setenv("FAKEAGENT_STALL", "60")
	t.Setenv("FAKEAGENT_SESSION", "sess-drift")

	fx := newManagerFixture(t, 200000)
	fx.m.FirstEvent = 300 * time.Millisecond

	_, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil)
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutSpawn {
		t.Fatalf("want spawn TimeoutError, got %v", err)
	}
	if !te.SawOutput {
		t.Errorf("SawOutput = false — the codex-protocol line before the fire is output evidence")
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if n := strings.Count(string(b), "--output-format"); n != 1 {
		t.Fatalf("dispatch ran %d times; output before the fire means no free retry", n)
	}
}

// TestManagerLateUnparseableOutputSuppressesRetry: output that flushes only
// AFTER the spawn watchdog fires — during the kill grace — and never parses
// (no session id lands) is still evidence the CLI ran: SawOutput must cover
// the whole kill window, not just up to the fire, or the "free" retry re-runs
// real work.
func TestManagerLateUnparseableOutputSuppressesRetry(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_PROTO", "codex") // unparseable under the claude adapter
	t.Setenv("FAKEAGENT_TRAP_TERM", "1") // survive the SIGTERM, flush late
	t.Setenv("FAKEAGENT_SLEEP", "1")     // silent past the spawn watchdog

	fx := newManagerFixture(t, 200000)
	fx.m.FirstEvent = 150 * time.Millisecond

	_, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil)
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutSpawn {
		t.Fatalf("want spawn TimeoutError, got %v", err)
	}
	if !te.SawOutput {
		t.Errorf("SawOutput = false — the late flush is output evidence")
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if n := strings.Count(string(b), "--output-format"); n != 1 {
		t.Fatalf("dispatch ran %d times; late output means no free retry", n)
	}
}

// TestManagerCallerCancelPreservesSession: caller cancellation (Ctrl-C, MCP
// server shutdown) is not a crash — routing it into crash-recovery would
// clear the session id and attempt a re-run on a dead context, destroying
// exactly the resumable state a restart needs.
func TestManagerCallerCancelPreservesSession(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-cancel")
	t.Setenv("FAKEAGENT_STALL", "20")

	fx := newManagerFixture(t, 200000)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// Cancel only once the init event has landed (SessionID set), so the
		// test never races the process spawn on a loaded machine.
		th := fx.m.Threads.Get("claude", "claude")
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			th.mu.Lock()
			sid := th.SessionID
			th.mu.Unlock()
			if sid != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	_, err := fx.m.Dispatch(ctx, DispatchSpec{CLI: "claude", Message: "go"}, nil)
	if err == nil {
		t.Fatal("want error after cancel")
	}
	if _, ok := AsTimeout(err); ok {
		t.Fatalf("caller cancel misclassified as timeout: %v", err)
	}
	th := fx.m.Threads.Get("claude", "claude")
	if th.SessionID != "sess-cancel" {
		t.Errorf("SessionID = %q — caller cancel must preserve the session for resume", th.SessionID)
	}
}

// TestManagerErrorOutcomeOnBoard: a plain failure records the error outcome.
func TestManagerErrorOutcomeOnBoard(t *testing.T) {
	t.Setenv("FAKEAGENT_EXIT", "1")
	fx := newManagerFixture(t, 200000)
	fx.m.Board = activity.NewBoard()
	if _, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil); err == nil {
		t.Fatal("want error")
	}
	snap := fx.m.Board.Snapshot()
	if len(snap) != 1 || snap[0].Outcome != activity.OutcomeError {
		t.Errorf("board = %+v, want error outcome", snap)
	}
}

// TestManagerPerDispatchStallOverride: DispatchSpec.Stall > 0 overrides the
// per-CLI stall limit for one dispatch.
func TestManagerPerDispatchStallOverride(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-so")
	t.Setenv("FAKEAGENT_STALL", "20")
	fx := newManagerFixture(t, 200000)
	fx.m.Limits = map[string]CLILimits{"claude": {Timeout: 2 * time.Second}} // no CLI stall

	_, err := fx.m.Dispatch(context.Background(),
		DispatchSpec{CLI: "claude", Message: "go", Stall: 150 * time.Millisecond}, nil)
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutStall {
		t.Fatalf("want stall TimeoutError from the per-dispatch override, got %v", err)
	}
}

// TestManagerPerDispatchStallDisable: DispatchSpec.Stall < 0 disables stall
// detection for one dispatch — the escape hatch for work that is legitimately
// silent longer than the CLI's stall limit.
func TestManagerPerDispatchStallDisable(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-sd")
	t.Setenv("FAKEAGENT_STALL", "1")
	fx := newManagerFixture(t, 200000)
	fx.m.Limits = map[string]CLILimits{"claude": {Timeout: 30 * time.Second, Stall: 150 * time.Millisecond}}

	if _, err := fx.m.Dispatch(context.Background(),
		DispatchSpec{CLI: "claude", Message: "go", Stall: -1}, nil); err != nil {
		t.Fatalf("stall-disabled dispatch killed: %v", err)
	}
}

// TestManagerPerDispatchTimeoutOverride: DispatchSpec.Timeout overrides the
// per-CLI backstop for one dispatch.
func TestManagerPerDispatchTimeoutOverride(t *testing.T) {
	t.Setenv("FAKEAGENT_SLEEP", "20") // silent before first byte; only the backstop is armed
	fx := newManagerFixture(t, 200000)
	fx.m.Limits = map[string]CLILimits{"claude": {Timeout: 30 * time.Second}}

	start := time.Now()
	_, err := fx.m.Dispatch(context.Background(),
		DispatchSpec{CLI: "claude", Message: "go", Timeout: 150 * time.Millisecond}, nil)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("override ignored (took %s)", elapsed)
	}
	te, ok := AsTimeout(err)
	if !ok || te.Phase != TimeoutDeadline {
		t.Fatalf("want deadline TimeoutError, got %v", err)
	}
}
