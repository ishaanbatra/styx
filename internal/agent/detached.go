package agent

// Detached turns: the survival half of background dispatch. An attached
// Runner turn dies with the styx process that spawned it; a DetachedRunner
// turn execs the CLI with stdout/stderr redirected to files, in its own
// session/process group, deliberately NOT tied to any context — the work
// outlives the server. Observation is separable from execution: Watch (via
// Send) tails the output file through the same event parser and watchdog
// policy as the attached runner, kills via direct group signals on a
// watchdog trip, and — crucially — treats its context's cancellation as
// "stop watching" (ErrWatchDetached), never as "kill the turn". Any later
// styx lifetime re-adopts by pid + output path: the file replays the stream
// so far (recovering the session id and even the full result of a turn that
// finished while nobody watched), then the tail goes live and the watchdogs
// re-arm. The subprocess-bounding rule holds through supervision: whichever
// server is watching enforces the limits. On adoption the wall-clock
// backstop re-arms from the persisted start time; stall detection restarts
// from adoption (replayed lines carry no timestamps), so a pre-adoption
// stall earns one fresh stall window before the kill.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
)

// ErrWatchDetached reports that the WATCH ended (its context was cancelled —
// typically the server shutting down), not the turn: the subprocess keeps
// running and stays adoptable via its pid and output file.
var ErrWatchDetached = errors.New("watch detached: the turn keeps running; re-adopt to observe it")

// detachedPoll is the tail/liveness cadence of a detached watch.
const detachedPoll = 100 * time.Millisecond

// DetachedRunner executes (or adopts) one detached turn. The exported
// fields mirror Runner where the semantics are shared; OutputPath/ErrPath
// are the on-disk stream, OnStart persists the pid the moment it exists,
// and AdoptPID (+AdoptStarted) switches Send into watch-only mode over an
// existing process.
type DetachedRunner struct {
	Adapter           Adapter
	Thread            *Thread
	WorkDir           string
	Timeout           time.Duration // wall-clock backstop; measured from spawn or AdoptStarted
	StallTimeout      time.Duration // no-output kill; measured from the last tailed line
	FirstEventTimeout time.Duration // hung-spawn kill; disarmed once any event parses
	KillGrace         time.Duration // TERM→KILL grace; 0 = defaultKillGrace
	OnEvent           func(Event)
	Board             *activity.Board
	Label             string

	OutputPath string        // stdout stream-json file (required)
	ErrPath    string        // stderr file; its tail feeds error reports
	OnStart    func(pid int) // persistence hook, called right after spawn

	AdoptPID     int       // >0: skip spawning, watch this existing process
	AdoptStarted time.Time // original spawn time (backstop baseline); zero = now
}

// Send runs (or adopts) one detached turn and watches it to a terminal
// state. Contract differences from Runner.Send: ctx cancellation returns
// ErrWatchDetached without killing anything, and all kill/liveness
// enforcement works from the pid + output file alone so any process can
// perform it.
func (r *DetachedRunner) Send(ctx context.Context, msg, model string, extra []string, readOnly bool) (TurnResult, error) {
	grace := r.KillGrace
	if grace <= 0 {
		grace = defaultKillGrace
	}
	pid := r.AdoptPID
	started := time.Now()
	var exitCh chan struct{}
	if pid > 0 {
		if !r.AdoptStarted.IsZero() {
			started = r.AdoptStarted
		}
	} else {
		var err error
		pid, exitCh, err = r.spawn(msg, model, extra, readOnly)
		if err != nil {
			return TurnResult{}, err
		}
		if r.OnStart != nil {
			r.OnStart(pid)
		}
	}

	tail, err := newTailReader(r.OutputPath)
	if err != nil {
		return TurnResult{}, fmt.Errorf("open detached output %s: %w", r.OutputPath, err)
	}
	defer tail.Close()

	var res TurnResult
	var resultErr, parsedSeen, resultSeen, sawOutput bool
	var lastText, lastSummary string
	var resultAt time.Time
	lastLine := time.Now()

	handleLine := func(line []byte) {
		sawOutput = true
		lastLine = time.Now()
		ev, ok := r.Adapter.ParseEvent(line)
		if !ok {
			return
		}
		parsedSeen = true
		if s := summarize(ev); s != "" {
			lastSummary = s
		}
		if r.OnEvent != nil {
			r.OnEvent(ev)
		}
		if r.Board != nil && r.Label != "" {
			r.Board.Record(r.Label, summarize(ev))
		}
		switch ev.Type {
		case EventInit:
			r.Thread.mu.Lock()
			r.Thread.SessionID = ev.SessionID
			r.Thread.mu.Unlock()
		case EventText:
			lastText = ev.Text
		case EventResult:
			resultSeen = true
			resultAt = time.Now()
			res.Text = ev.Text
			res.InputTokens = ev.InputTokens
			res.OutputTokens = ev.OutputTokens
			resultErr = ev.IsError
			if ev.SessionID != "" {
				r.Thread.mu.Lock()
				r.Thread.SessionID = ev.SessionID
				r.Thread.mu.Unlock()
			}
		}
	}

	kill := func(phase TimeoutPhase, limit time.Duration) *TimeoutError {
		killDetachedGroup(pid, grace, exitCh)
		tail.Drain(handleLine) // grace-time flushes are evidence and state
		return &TimeoutError{CLI: r.Adapter.CLI(), Phase: phase, Limit: limit,
			LastActivity: lastSummary, SawOutput: sawOutput}
	}

	finish := func() (TurnResult, error) {
		if !resultSeen {
			return TurnResult{}, fmt.Errorf("%s detached turn died without a result: %s",
				r.Adapter.CLI(), strings.TrimSpace(r.stderrTail()))
		}
		if res.Text == "" {
			res.Text = lastText // codex: text arrives in item.completed
		}
		finishTurn(r.Thread, res)
		if resultErr {
			return res, fmt.Errorf("%s reported an error result: %s", r.Adapter.CLI(), res.Text)
		}
		return res, nil
	}

	tick := time.NewTicker(detachedPoll)
	defer tick.Stop()
	for {
		tail.Drain(handleLine)
		if !detachedAlive(pid, exitCh) {
			tail.Drain(handleLine) // the final flush raced the liveness check
			return finish()
		}
		switch {
		case resultSeen && time.Since(resultAt) > grace:
			// Output complete, process lingering: cut it loose and keep the
			// parsed result — same contract as the attached runner's
			// post-result drain bound.
			killDetachedGroup(pid, grace, exitCh)
			return finish()
		case !resultSeen && !parsedSeen && r.FirstEventTimeout > 0 && time.Since(started) > r.FirstEventTimeout:
			return TurnResult{}, kill(TimeoutSpawn, r.FirstEventTimeout)
		case !resultSeen && sawOutput && r.StallTimeout > 0 && time.Since(lastLine) > r.StallTimeout:
			// sawOutput gate: zero output is a hung SPAWN (the tripwire above
			// owns it, and only the spawn phase earns the manager's free
			// retry) — matching the attached runner's lastLineAt==0 skip.
			return TurnResult{}, kill(TimeoutStall, r.StallTimeout)
		case !resultSeen && r.Timeout > 0 && time.Since(started) > r.Timeout:
			return TurnResult{}, kill(TimeoutDeadline, r.Timeout)
		}
		select {
		case <-ctx.Done():
			return TurnResult{}, fmt.Errorf("%s: %w", r.Adapter.CLI(), ErrWatchDetached)
		case <-tick.C:
		}
	}
}

// spawn execs the CLI detached: stdout/stderr to files, own session/group,
// no context tie. A reaper goroutine waits on the child (so it never
// zombies while this process lives) and closes exitCh on exit.
func (r *DetachedRunner) spawn(msg, model string, extra []string, readOnly bool) (int, chan struct{}, error) {
	r.Thread.mu.Lock()
	sid := r.Thread.SessionID
	r.Thread.mu.Unlock()
	args := r.Adapter.BuildArgs(msg, sid, model, extra, readOnly)
	cmd := exec.Command(r.Adapter.Bin(), args...)
	if r.WorkDir != "" {
		cmd.Dir = r.WorkDir
	}
	out, err := os.OpenFile(r.OutputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, nil, fmt.Errorf("create detached output: %w", err)
	}
	defer out.Close()
	var errFile *os.File
	if r.ErrPath != "" {
		if errFile, err = os.OpenFile(r.ErrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); err != nil {
			return 0, nil, fmt.Errorf("create detached stderr: %w", err)
		}
		defer errFile.Close()
		cmd.Stderr = errFile
	}
	cmd.Stdout = out
	detachSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return 0, nil, classifyTurnError(r.Adapter.CLI(), err)
	}
	exitCh := make(chan struct{})
	go func() {
		_ = cmd.Wait() // reap; the output file is the source of truth, not the exit code
		close(exitCh)
	}()
	return cmd.Process.Pid, exitCh, nil
}

// stderrTail returns the last stretch of the turn's stderr for error reports.
func (r *DetachedRunner) stderrTail() string {
	if r.ErrPath == "" {
		return "(no stderr captured)"
	}
	b, err := os.ReadFile(r.ErrPath)
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return "(no stderr captured)"
	}
	s := string(bytes.TrimSpace(b))
	if len(s) > 500 {
		s = "…" + s[len(s)-500:]
	}
	return s
}

// detachedAlive reports whether the turn's process still runs: the reaper
// channel when this process spawned it, a pid probe when adopted.
func detachedAlive(pid int, exitCh chan struct{}) bool {
	if exitCh != nil {
		select {
		case <-exitCh:
			return false
		default:
			return true
		}
	}
	return pidAlive(pid)
}

// finishTurn updates a thread's meters after a successful turn (shared by
// the attached and detached runners).
func finishTurn(th *Thread, res TurnResult) {
	th.mu.Lock()
	defer th.mu.Unlock()
	th.ContextTokens = res.InputTokens + res.OutputTokens
	th.Turns++
	th.UpdatedAt = time.Now()
}

// tailLineCap bounds a single buffered line, matching the attached
// scanner's cap; an oversized newline-free stretch is discarded (not fed to
// fn) rather than accumulating without bound.
const tailLineCap = 4 * 1024 * 1024

// tailReader incrementally reads complete lines from a growing file,
// buffering partial writes until their newline arrives.
type tailReader struct {
	f          *os.File
	pending    []byte
	buf        []byte
	discarding bool // an over-cap line is being skipped until its newline
}

func newTailReader(path string) (*tailReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &tailReader{f: f, buf: make([]byte, 64*1024)}, nil
}

// Drain feeds every complete new line to fn.
func (t *tailReader) Drain(fn func([]byte)) {
	for {
		n, err := t.f.Read(t.buf)
		if n > 0 {
			t.pending = append(t.pending, t.buf[:n]...)
		}
		if err != nil || n == 0 {
			break
		}
	}
	for {
		i := bytes.IndexByte(t.pending, '\n')
		if i < 0 {
			if len(t.pending) > tailLineCap {
				t.pending = t.pending[:0]
				t.discarding = true
			}
			return
		}
		line := t.pending[:i]
		t.pending = t.pending[i+1:]
		if t.discarding {
			t.discarding = false // the tail of the oversized line; drop it
			continue
		}
		if len(bytes.TrimSpace(line)) > 0 {
			fn(line)
		}
	}
}

func (t *tailReader) Close() { _ = t.f.Close() }

// PIDAlive reports whether pid is a live process — the ownership/adoption
// probe callers outside this package use on persisted detached pids.
func PIDAlive(pid int) bool { return pidAlive(pid) }

// KillDetached group-kills a detached turn by pid alone. For callers whose
// supervision of an adopted pid is ending in error: a detached process must
// never be left running unsupervised.
func KillDetached(pid int, grace time.Duration) { killDetachedGroup(pid, grace, nil) }
