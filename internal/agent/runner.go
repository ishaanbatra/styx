package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
)

// TurnResult is the outcome of one agent turn.
type TurnResult struct {
	Text         string
	InputTokens  int
	OutputTokens int
	Model        string   // model the host actually used, when its records say ("" otherwise)
	Denials      []Denial // tool calls the host denied un-prompted (headless runs deny instead of asking)
}

// errPostResultCut cancels a turn whose output is complete but whose process
// lingered past the kill grace. Send treats it as success, not failure.
var errPostResultCut = errors.New("post-result drain cut: output complete, process lingering")

// Runner executes one turn of one thread: invoke the CLI fresh (per-turn
// resume), stream events, capture session id and real token usage.
//
// Turn limits (all 0 = disabled) follow the CI/Temporal split: liveness comes
// from the event stream, not the clock. FirstEventTimeout catches hung spawns
// (no output at all), StallTimeout catches mid-run hangs (output stopped), and
// Timeout is a generous wall-clock backstop for active-but-looping agents —
// never the primary limit for streaming CLIs. Non-streaming adapters have no
// event signal, so only Timeout applies to them. Kills are graceful: SIGTERM
// to the process group, then SIGKILL after KillGrace (see configureKill).
type Runner struct {
	Adapter           Adapter
	Thread            *Thread
	WorkDir           string
	Timeout           time.Duration   // wall-clock backstop; 0 = no limit
	StallTimeout      time.Duration   // no-event kill for streaming CLIs; 0 = disabled
	FirstEventTimeout time.Duration   // hung-spawn kill for streaming CLIs; 0 = disabled
	KillGrace         time.Duration   // SIGTERM→SIGKILL grace; 0 = defaultKillGrace
	OnEvent           func(Event)     // streaming callback (REPL prints); may be nil
	Board             *activity.Board // liveness sink; may be nil
	Label             string          // board key (thread name); "" disables recording
}

// Send runs one turn. The thread's SessionID and context meter are updated
// in place; the caller is responsible for persisting the ThreadStore.
func (r *Runner) Send(ctx context.Context, msg, model string, extra []string, readOnly bool) (TurnResult, error) {
	if r.Timeout > 0 {
		// The typed cause rides the deadline itself, so attribution is set at
		// fire time — no after-the-fact guessing about whose deadline expired
		// (a caller cancel during the kill grace must not mask our backstop,
		// and a caller deadline must never read as ours).
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, time.Now().Add(r.Timeout),
			&TimeoutError{CLI: r.Adapter.CLI(), Phase: TimeoutDeadline, Limit: r.Timeout})
		defer cancel()
	}
	wctx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)

	r.Thread.mu.Lock()
	sid := r.Thread.SessionID
	r.Thread.mu.Unlock()
	args := r.Adapter.BuildArgs(msg, sid, model, extra, readOnly)
	cmd := exec.CommandContext(wctx, r.Adapter.Bin(), args...)
	if r.WorkDir != "" {
		cmd.Dir = r.WorkDir
	}
	grace := r.KillGrace
	if grace <= 0 {
		grace = defaultKillGrace
	}
	reap := configureKill(cmd, grace)
	defer reap()

	if !r.Adapter.SupportsStream() {
		out, err := cmd.Output()
		if err != nil {
			if te := r.timeoutCause(wctx); te != nil {
				return TurnResult{}, te
			}
			return TurnResult{}, classifyTurnError(r.Adapter.CLI(), err)
		}
		text := strings.TrimRight(string(out), "\n")
		res := TurnResult{Text: text, InputTokens: len(msg) / 4, OutputTokens: len(text) / 4}
		r.finish(res)
		return res, nil
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return TurnResult{}, fmt.Errorf("pipe %s stdout: %w", r.Adapter.CLI(), err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return TurnResult{}, classifyTurnError(r.Adapter.CLI(), err)
	}

	var lastLineAt atomic.Int64  // unix nanos of the last output line; 0 = none yet
	var parsedSeen atomic.Bool   // a protocol event parsed (spawn watchdog disarm)
	var resultSeen atomic.Bool   // result event parsed: turn complete, bounded drain
	var lastSummary atomic.Value // last non-empty board line, for stall reports
	stopWatch := r.startWatchdog(cancelCause, &lastLineAt, &parsedSeen, &resultSeen, &lastSummary, grace)
	defer close(stopWatch)

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024) // results can be large
	var res TurnResult
	var resultErr bool
	var lastText string
	for sc.Scan() {
		// Any output line is liveness: codex deltas and unknown event types
		// parse as not-ok but still prove the CLI is working, not hung.
		lastLineAt.Store(time.Now().UnixNano())
		ev, ok := r.Adapter.ParseEvent(sc.Bytes())
		if !ok {
			continue
		}
		parsedSeen.Store(true)
		if s := summarize(ev); s != "" {
			lastSummary.Store(s)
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
			resultSeen.Store(true)
			res.Text = ev.Text
			res.InputTokens = ev.InputTokens
			res.OutputTokens = ev.OutputTokens
			res.Denials = ev.Denials
			resultErr = ev.IsError
			if ev.SessionID != "" {
				r.Thread.mu.Lock()
				r.Thread.SessionID = ev.SessionID
				r.Thread.mu.Unlock()
			}
		}
	}
	if res.Text == "" {
		res.Text = lastText // codex: text arrives in item.completed, not turn.completed
	}
	// A post-result drain cut is not a failure: the output was complete, only
	// the exit was missing — the parsed result stands, and the wait/scan
	// errors it induced are expected fallout of the cut.
	postCut := errors.Is(context.Cause(wctx), errPostResultCut)
	if err := cmd.Wait(); err != nil && !postCut {
		if te := r.timeoutCause(wctx); te != nil {
			if te.Phase == TimeoutSpawn {
				// Re-stamp the evidence after the drain: output that flushed
				// during the kill grace (after the watchdog fired) still means
				// the CLI ran — the retry gate must see the whole window.
				te.SawOutput = te.SawOutput || lastLineAt.Load() != 0
			}
			return TurnResult{}, te
		}
		return TurnResult{}, fmt.Errorf("%s turn failed: %w: %s",
			r.Adapter.CLI(), err, strings.TrimSpace(stderr.String()))
	}
	if scanErr := sc.Err(); scanErr != nil && !postCut {
		return TurnResult{}, fmt.Errorf("read %s stream: %w", r.Adapter.CLI(), scanErr)
	}
	if resultErr {
		r.finish(res) // usage is still real; meter it
		return res, fmt.Errorf("%s reported an error result: %s", r.Adapter.CLI(), res.Text)
	}
	r.finish(res)
	return res, nil
}

// startWatchdog polls output recency and cancels the turn with a typed cause
// when a liveness limit trips. Liveness is any output line (lastLineAt) — a
// CLI streaming unparseable deltas is alive. The spawn watchdog is stricter:
// it stays armed until a real protocol event parses (parsedSeen), so a CLI
// whose stream format drifted still trips it instead of running blind. Once
// the result event parses (resultSeen) the turn is semantically complete and
// stall/spawn checks stop — a slow exit is not a stall — but the drain is
// bounded: a process (or pipe-holding group straggler) still lingering a full
// grace after the result is cut with errPostResultCut, which Send treats as
// success. Returns the channel the caller must close to stop the watchdog;
// the returned channel is always valid (an inert watchdog is started when
// both limits are disabled).
func (r *Runner) startWatchdog(cancelCause context.CancelCauseFunc, lastLineAt *atomic.Int64, parsedSeen, resultSeen *atomic.Bool, lastSummary *atomic.Value, grace time.Duration) chan struct{} {
	stop := make(chan struct{})
	if r.StallTimeout <= 0 && r.FirstEventTimeout <= 0 {
		return stop
	}
	poll := time.Second
	for _, d := range []time.Duration{r.StallTimeout, r.FirstEventTimeout} {
		if d > 0 && d/4 < poll {
			poll = d / 4
		}
	}
	if poll < 10*time.Millisecond {
		poll = 10 * time.Millisecond
	}
	started := time.Now()
	go func() {
		tick := time.NewTicker(poll)
		defer tick.Stop()
		var resultAt time.Time
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if resultSeen.Load() {
					if resultAt.IsZero() {
						resultAt = time.Now()
						continue
					}
					if time.Since(resultAt) > grace {
						cancelCause(errPostResultCut)
						return
					}
					continue
				}
				if !parsedSeen.Load() {
					if r.FirstEventTimeout > 0 && time.Since(started) > r.FirstEventTimeout {
						cancelCause(&TimeoutError{CLI: r.Adapter.CLI(), Phase: TimeoutSpawn,
							Limit: r.FirstEventTimeout, SawOutput: lastLineAt.Load() != 0})
						return
					}
				}
				last := lastLineAt.Load()
				if last == 0 {
					continue
				}
				if r.StallTimeout > 0 && time.Since(time.Unix(0, last)) > r.StallTimeout {
					act, _ := lastSummary.Load().(string)
					cancelCause(&TimeoutError{CLI: r.Adapter.CLI(), Phase: TimeoutStall, Limit: r.StallTimeout, LastActivity: act})
					return
				}
			}
		}
	}()
	return stop
}

// timeoutCause classifies a failed turn's cancellation: the typed cause a
// watchdog or the runner's own deadline attached (context.Cause walks the
// chain, and only the runner mints *TimeoutError causes). nil for every
// other failure — including any termination of the caller's own context
// (user interrupt, server shutdown, a caller-supplied deadline), whose cause
// is a plain context error and must not masquerade as a timeout.
func (r *Runner) timeoutCause(wctx context.Context) *TimeoutError {
	var te *TimeoutError
	if errors.As(context.Cause(wctx), &te) {
		return te
	}
	return nil
}

func (r *Runner) finish(res TurnResult) { finishTurn(r.Thread, res) }

// summarize renders one event as a board activity line.
func summarize(ev Event) string {
	switch ev.Type {
	case EventInit:
		return "session started"
	case EventTool:
		if ev.Text != "" {
			return ev.Tool + ": " + ev.Text
		}
		return ev.Tool
	case EventText:
		return "thinking"
	case EventResult:
		return "finishing"
	}
	return ""
}

func classifyTurnError(cli string, err error) error {
	if ee, ok := err.(*exec.ExitError); ok {
		return fmt.Errorf("%s exited %d: %s", cli, ee.ExitCode(), strings.TrimSpace(string(ee.Stderr)))
	}
	return fmt.Errorf("run %s: %w", cli, err)
}
