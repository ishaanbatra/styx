package main

// Conductor tools give a frontier-brain MCP consumer (e.g. Claude Code) a
// dispatch surface onto styx's existing agent-thread machinery: send work to
// a persistent claude/codex/agy thread (or a one-shot local ollama/MLX task) and
// inspect thread status. Ship-risk dispatches are gated by internal/shipgate
// before any project is even resolved. See docs/ARCHITECTURE.md "Conductor
// MCP tools" and the conductor spec (docs/superpowers/specs/).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/attribution"
	"github.com/ishaanbatra/styx/internal/budget"
	"github.com/ishaanbatra/styx/internal/channel"
	channelmlx "github.com/ishaanbatra/styx/internal/channel/mlx"
	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/mcpserver"
	"github.com/ishaanbatra/styx/internal/memory"
	"github.com/ishaanbatra/styx/internal/paths"
	"github.com/ishaanbatra/styx/internal/pipeline"
	"github.com/ishaanbatra/styx/internal/progress"
	"github.com/ishaanbatra/styx/internal/project"
	"github.com/ishaanbatra/styx/internal/shipgate"
	"github.com/ishaanbatra/styx/internal/signals"
	"github.com/ishaanbatra/styx/internal/target"
)

// managed is one project's dispatch bundle (mirrors replSession.bind).
type managed struct {
	mgr *agent.Manager
	mem *memory.Store
}

// conductorDeps carries shared state for the conductor tool handlers.
type conductorDeps struct {
	a      *app
	gate   *shipgate.Gate
	emb    memory.Embedder
	reg    *taskRegistry   // background dispatch registry (nil-safe on read paths)
	board  *activity.Board // shared session liveness board (fed by every Manager)
	mirror func() error    // Task 9: debounced disk mirror of board; nil if unavailable

	// mirrorPath is the on-disk path d.mirror writes to (mirrors the field
	// above; kept alongside it so shutdown() can remove the file without
	// recomputing the path). Empty when d.mirror is nil.
	mirrorPath string

	mu       sync.Mutex
	managers map[string]*managed
	gmem     *memory.Store // lazy global.db handle for learning kinds
}

// newConductorDeps wires conductorDeps the same way cmdMCP wires the rest of
// the app: real ollama embedder, ship gate + background-task cap from
// routing.toml's [conductor] section, task registry rooted on the server's
// context (background work dies with the server — no daemons).
func newConductorDeps(a *app, rootCtx context.Context) *conductorDeps {
	board := activity.NewBoard()
	d := &conductorDeps{
		a:        a,
		gate:     shipgate.New(shipgate.Mode(a.routing.Conductor.ShipGate)),
		emb:      memory.NewOllamaEmbedder(a.routing.Ollama.Host, a.routing.Brain.EmbedModel),
		board:    board,
		reg:      newTaskRegistry(rootCtx, a.routing.Conductor.MaxBackgroundTasks, board),
		managers: map[string]*managed{},
	}
	// Throttled disk mirror of the board (Task 9), keyed by the server's cwd
	// project — the launcher starts `styx mcp` in the project directory
	// (managerFor's comment), the same directory a `styx watch` process
	// invoked alongside it runs in, and `styx watch` resolves its project the
	// same way (resolveGlobalTarget("")). That shared resolution is what
	// guarantees the writer and reader paths agree; best-effort — a
	// resolution or state-dir failure logs and leaves d.mirror nil rather
	// than blocking server startup.
	if proj, perr := resolveGlobalTarget(""); perr != nil {
		logStatus("watch mirror unavailable: %v", perr)
	} else if stateDir, serr := paths.StateDir(); serr != nil {
		logStatus("watch mirror unavailable: %v", serr)
	} else {
		mirrorDir := filepath.Join(stateDir, "watch")
		if err := paths.EnsureDir(mirrorDir); err != nil {
			logStatus("watch mirror dir: %v", err)
		} else {
			d.mirrorPath = filepath.Join(mirrorDir, proj.ID+".json")
			d.mirror = activity.MirrorThrottle(board, d.mirrorPath, 2*time.Second)
		}
	}

	// Mechanical pulse: keeps the disk mirror live for background AND awaited
	// work with no ollama dependency (awaited-dispatch spec). Only wired when
	// the mirror itself is (same best-effort posture).
	if d.mirror != nil {
		go d.pulse(rootCtx)
	}

	// The ollama watcher summarizes cross-agent liveness into the board note,
	// which the piggyback bg line and thread_status surface. Off the server's
	// root context (dies with the server — no daemons); best-effort like the
	// REPL's, gated on Task 5's ollama_enabled upgrade flag.
	if a.routing.Watch.OllamaEnabled {
		w := &activity.Watcher{
			BaseURL:   a.routing.Ollama.Host,
			Model:     a.routing.Brain.Model,
			KeepAlive: a.routing.Ollama.KeepAlive,
			Board:     board,
			Interval:  a.routing.Watch.Interval(),
			Stall:     a.routing.Watch.StallThreshold(),
		}
		go w.Run(rootCtx)
	}
	return d
}

// mirrorNow drives the disk mirror (Task 9), if wired. Debounced internally
// (activity.MirrorThrottle); write failures are narrated, never swallowed.
func (d *conductorDeps) mirrorNow() {
	if d.mirror == nil {
		return
	}
	if err := d.mirror(); err != nil {
		logStatus("watch mirror: %v", err)
	}
}

// removeMirror deletes the disk mirror file on server shutdown so a later
// `styx watch` shows the "no live activity" nudge instead of this session's
// stale final frame (mirrors the REPL's identical cleanup step in repl.go).
// A missing file is not an error; any other removal failure is narrated,
// never fatal — shutdown must still complete.
func (d *conductorDeps) removeMirror() {
	if d.mirrorPath == "" {
		return
	}
	if err := os.Remove(d.mirrorPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logStatus("watch mirror cleanup: %v", err)
	}
}

// pulseTick is the mechanical mirror cadence; MirrorThrottle (2s) dedupes the
// actual disk writes. A var so tests can shrink it.
var pulseTick = 1 * time.Second

// pulse drives the disk mirror while agents or tasks are live, plus one
// unthrottled flush on the live→idle transition so `styx watch` shows final
// ✓ done states instead of a stale last action. This is the mechanical layer
// closing Task 9's deferred limitation (mirror frozen mid-run for background
// tasks): it runs whenever the server runs — no ollama dependency, no config
// gate — and dies with ctx (the server's root context; no daemons).
func (d *conductorDeps) pulse(ctx context.Context) {
	t := time.NewTicker(pulseTick)
	defer t.Stop()
	wasLive := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			live := d.anyLive()
			switch {
			case live:
				d.mirrorNow()
			case wasLive:
				// Bypass the throttle for the final frame: the debounce could
				// swallow it, and nothing else writes once everything is idle.
				if err := activity.WriteMirror(d.mirrorPath, d.board.Snapshot(), d.board.WatcherNote()); err != nil {
					logStatus("watch mirror: %v", err)
				}
			}
			wasLive = live
		}
	}
}

// anyLive reports whether the board has an unfinished agent or the registry
// a queued/running task.
func (d *conductorDeps) anyLive() bool {
	for _, s := range d.board.Snapshot() {
		if !s.Done {
			return true
		}
	}
	for _, tk := range d.reg.Snapshot() {
		if tk.State == taskQueued || tk.State == taskRunning {
			return true
		}
	}
	return false
}

// progressFnWriter adapts an MCP progress emitter into the io.Writer a
// progress.Tracker narrates to (non-TTY mode: one plain line per event).
// Each complete line becomes one notifications/progress message, so the host
// sees "Round 2/6: critiquing draft" instead of a silent multi-minute call.
// The count is dimensionless but monotonic, as MCP progress requires.
type progressFnWriter struct {
	mu  sync.Mutex
	fn  func(progress float64, message string)
	buf []byte
	n   float64
}

func (w *progressFnWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := strings.TrimSpace(strings.TrimPrefix(string(w.buf[:i]), "[styx] "))
		w.buf = w.buf[i+1:]
		if line == "" {
			continue
		}
		w.notifyLocked(line)
	}
}

func (w *progressFnWriter) notify(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notifyLocked(message)
}

func (w *progressFnWriter) notifyLocked(message string) {
	w.n++
	w.fn(w.n, message)
}

// startPipelineHeartbeat keeps an otherwise-silent pipeline visible to MCP
// hosts. It shares progressFnWriter's counter with stage narration so progress
// values remain monotonic even when a heartbeat and narration race.
func startPipelineHeartbeat(ctx context.Context, w *progressFnWriter, pipelineName string, interval time.Duration) func() {
	heartbeatCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				elapsedMinutes := int(time.Since(started) / time.Minute)
				w.notify(fmt.Sprintf("%s: still running (%dm elapsed)", pipelineName, elapsedMinutes))
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// capPctFor returns the routing.toml cap_pct for a channel (0 = no cap).
func capPctFor(r config.Routing, cli string) float64 {
	switch cli {
	case "claude":
		return r.Budget.Claude.CapPct
	case "codex":
		return r.Budget.Codex.CapPct
	case "agy":
		return r.Budget.Agy.CapPct
	}
	return 0
}

// spawnBudgetCheck refuses a background spawn when the target channel is
// circuit-open or over its budget cap — spawn-time failures must be
// synchronous errors, never background losses discovered at collect time.
func (d *conductorDeps) spawnBudgetCheck(ctx context.Context, cli string) error {
	if broken, err := d.a.tracker.ShouldCircuitBreak(ctx, cli, budget.BreakerThreshold, budget.BreakerWindow); err != nil {
		return fmt.Errorf("spawn budget check: %w", err)
	} else if broken {
		return fmt.Errorf("channel %s circuit is open (recent failures) — check channel_health before dispatching", cli)
	}
	pct, err := d.a.tracker.UsedPct(ctx, cli)
	if err != nil {
		return fmt.Errorf("spawn budget check: %w", err)
	}
	if cap := capPctFor(d.a.routing, cli); cap > 0 && pct >= cap {
		return fmt.Errorf("channel %s is over budget (%.0f%% used, cap %.0f%%) — pick another channel or wait", cli, pct, cap)
	}
	return nil
}

// managerFor lazily binds a project. An empty alias resolves to the server's
// cwd project — the launcher starts `styx mcp` in the launch directory, so
// cwd IS the caller's project for the conductor (same rule pipeline_run
// already uses). A named alias resolves strictly (no fallback); resolution
// failures list the registry so an MCP consumer can self-correct — it cannot
// "pass --dir" or "cd into a repo".
func (d *conductorDeps) managerFor(alias string) (*managed, error) {
	var p project.Project
	var err error
	if alias == "" {
		p, err = resolveGlobalTarget("")
	} else {
		p, err = target.Resolve(target.Spec{Alias: alias})
	}
	if err != nil {
		return nil, fmt.Errorf("resolve project %q: %w (registered projects: %s)",
			alias, err, registeredProjectNames())
	}
	return d.managerForProject(p)
}

// globalMem lazily opens the shared global memory store. user-preference and
// retrospective memories describe the user, not a repo, so they live in
// global.db — the same store launch-time guidance injection reads.
func (d *conductorDeps) globalMem() (*memory.Store, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gmem != nil {
		return d.gmem, nil
	}
	memDir, err := paths.MemoryDir()
	if err != nil {
		return nil, err
	}
	if err := paths.EnsureDir(memDir); err != nil {
		return nil, err
	}
	s, err := memory.Open(filepath.Join(memDir, "global.db"))
	if err != nil {
		return nil, fmt.Errorf("open global memory: %w", err)
	}
	d.gmem = s
	return s, nil
}

// registeredProjectNames renders the registry for MCP error messages.
func registeredProjectNames() string {
	projs, err := config.LoadProjects()
	if err != nil || len(projs) == 0 {
		return "none"
	}
	names := make([]string, len(projs))
	for i, p := range projs {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

// dispatchSignals tags the dispatch message with routing signals for the
// outcome row (comma-joined). The conductor picks the cli explicitly, so the
// signals are recorded for learning, not for routing.
func dispatchSignals(message string) string {
	return strings.Join(signals.Extract("dispatch", []string{message}, config.Project{}), ",")
}

// outcomeErrKind classifies a completed command's error for the outcome row:
// the agent turn's timeout, the channel's classified kind when available,
// else "other". "" on success.
func outcomeErrKind(err error) string {
	if err == nil {
		return ""
	}
	if _, ok := agent.AsTimeout(err); ok {
		return "timeout"
	}
	var ce *channel.ClassifiedError
	if errors.As(err, &ce) {
		return string(ce.Kind)
	}
	return "other"
}

// dispatchMeta carries what finishDispatch needs to append an outcome row
// and shape the result map — the post-dispatch bookkeeping shared by the
// synchronous handler and background task completions.
type dispatchMeta struct {
	ProjectID  string
	Thread     string
	CLI        string
	Model      string
	Risk       string
	Signals    string
	TaskID     string // "" for sync dispatches
	Background bool
	Start      time.Time
}

// finishDispatch appends the outcome row (success and failure alike; record
// errors are narrated, never fail the dispatch — budget events are already
// recorded inside Manager.Dispatch) and shapes the dispatch result map.
func (d *conductorDeps) finishDispatch(ctx context.Context, meta dispatchMeta, res agent.TurnResult, dispatchErr error) (map[string]any, error) {
	if errors.Is(dispatchErr, agent.ErrWatchDetached) {
		// The turn is not terminal — the watch died with this server. No
		// outcome row: the lifetime that sees the real end records it.
		return nil, dispatchErr
	}
	durS := math.Round(time.Since(meta.Start).Seconds()*10) / 10
	model := meta.Model
	if model == "" {
		// The dispatch named no model; the host's own session record says
		// which one it actually used (sensed by the Manager) — report that
		// instead of "".
		model = res.Model
	}
	if rerr := d.a.tracker.RecordOutcome(ctx, budget.Outcome{
		Project: meta.ProjectID, Thread: meta.Thread, TaskID: meta.TaskID,
		CLI: meta.CLI, Model: model, Signals: meta.Signals, Risk: meta.Risk,
		DurationS: durS, TokensIn: res.InputTokens, TokensOut: res.OutputTokens,
		ErrorKind: outcomeErrKind(dispatchErr), Background: meta.Background,
	}); rerr != nil {
		logStatus("outcome record (%s) failed: %v", meta.CLI, rerr)
	}
	if dispatchErr != nil {
		return nil, fmt.Errorf("dispatch %s: %w", meta.CLI, dispatchErr)
	}
	return map[string]any{
		"thread": meta.Thread, "cli": meta.CLI, "text": res.Text,
		"tokens_in": res.InputTokens, "tokens_out": res.OutputTokens,
		"model": model, "duration_s": durS,
	}, nil
}

// managerForProject binds an already-resolved project (cached by project ID).
// pipeline_run's research branch uses it with the server's cwd project, which
// the pipelines themselves resolve via resolveGlobalTarget.
func (d *conductorDeps) managerForProject(p project.Project) (*managed, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, ok := d.managers[p.ID]; ok {
		return m, nil
	}
	memDir, err := paths.MemoryDir()
	if err != nil {
		return nil, err
	}
	if err := paths.EnsureDir(memDir); err != nil {
		return nil, err
	}
	mem, err := memory.Open(filepath.Join(memDir, p.ID+".db"))
	if err != nil {
		return nil, fmt.Errorf("open project memory: %w", err)
	}
	threads, err := agent.LoadThreads(p.ID)
	if err != nil {
		mem.Close()
		return nil, err
	}
	och := rawChannel(d.a.channels["ollama"])
	m := &managed{mem: mem, mgr: &agent.Manager{
		Project:   p,
		ProjectID: p.ID,
		RunID:     pipeline.NewRunID("conductor-" + p.Name),
		Threads:   threads,
		Adapters: map[string]agent.Adapter{
			"claude": agent.NewClaudeAdapter(),
			"codex":  agent.NewCodexAdapter(),
			"agy":    agent.NewAgyAdapter(),
		},
		Budget: d.a.tracker,
		Mem:    mem,
		Emb:    d.emb,
		Summarize: func(ctx context.Context, text string) (string, error) {
			resp, err := och.Send(ctx, channel.Request{
				Model:  d.a.routing.Brain.Model,
				Prompt: "Compress this conversation state into a dense summary preserving decisions, open questions, and file references:\n\n" + text,
			})
			return resp.Text, err
		},
		ThresholdPct: d.a.routing.Brain.ContextThresholdPct,
		DistillModel: d.a.routing.Tiers["haiku"],
		Limits:       agentLimits(d.a.routing),
		FirstEvent:   agent.DefaultFirstEventTimeout,
		HostInfo:     agent.HostSessionFor,
		Logf:         logStatus,
		Board:        d.board,
	}}
	d.managers[p.ID] = m
	return m, nil
}

// adoptRunningTask re-attaches one prior-lifetime detached dispatch: the
// manager watches its pid + output file to a terminal state through the
// normal dispatch lifecycle (board, budget outcome row, thread bookkeeping,
// turn limits re-armed from the persisted start time). A dead pid resolves
// immediately — to the recovered result when the output file holds one, or
// to a died-without-result error. The project binds by the persisted STABLE
// id, never the alias — `""` would re-resolve to whatever directory this
// server happens to run in, attaching project A's session to project B's
// threads. An unresolvable id refuses adoption and leaves the file
// untouched for a correctly-homed server; any other pre-watch failure kills
// the pid group first — a detached process must never outlive its
// supervision unsupervised.
func (d *conductorDeps) adoptRunningTask(tf taskFile) {
	m, err := d.managerForID(tf.ProjectID)
	if err != nil {
		logStatus("task %s not adopted (%v) — it keeps running; a styx mcp that can resolve project %q will adopt it", tf.ID, err, tf.ProjectID)
		return
	}
	run := func(bctx context.Context, id string) (map[string]any, error) {
		start := tf.Started
		if start.IsZero() {
			start = time.Now()
		}
		meta := dispatchMeta{ProjectID: tf.ProjectID, Thread: tf.Thread, CLI: tf.CLI,
			Model: tf.Model, Risk: tf.Risk, Signals: tf.Signals,
			TaskID: id, Background: tf.Background, Start: start}
		spec := agent.DispatchSpec{Thread: tf.Thread, CLI: tf.CLI, Model: tf.Model,
			ReadOnly: tf.Risk == "read",
			Detach: &agent.DetachedIO{OutputPath: tf.Output, ErrPath: tf.Stderr,
				AdoptPID: tf.PID, AdoptStarted: tf.Started}}
		d.mirrorNow()
		res, derr := m.mgr.Dispatch(bctx, spec, nil)
		d.mirrorNow()
		if derr != nil && !errors.Is(derr, agent.ErrWatchDetached) {
			if _, isTimeout := agent.AsTimeout(derr); !isTimeout && agent.PIDAlive(tf.PID) {
				logStatus("task %s adoption failed (%v) — killing pid %d so it cannot run unsupervised", id, derr, tf.PID)
				agent.KillDetached(tf.PID, 10*time.Second)
			}
		}
		return d.finishDispatch(bctx, meta, res, derr)
	}
	d.reg.adoptRunning(tf, run)
}

// managerForID binds a project by its persisted stable id — the adoption
// path's resolution, immune to what directory this server was launched in.
func (d *conductorDeps) managerForID(projectID string) (*managed, error) {
	if projectID == "" {
		return nil, fmt.Errorf("no project id persisted")
	}
	projects, err := config.LoadProjects()
	if err != nil {
		return nil, fmt.Errorf("load projects: %w", err)
	}
	for _, p := range projects {
		if p.ID == projectID {
			return d.managerForProject(p)
		}
	}
	// The launch-dir project may be unregistered; it still resolves when
	// this server runs in it.
	if p, rerr := resolveGlobalTarget(""); rerr == nil && p.ID == projectID {
		return d.managerForProject(p)
	}
	return nil, fmt.Errorf("project %q not registered here", projectID)
}

// collectOne shapes one task's collect payload. Finished tasks (done, error,
// timeout, orphaned) are claimed by being collected; live tasks report
// status only. Every payload carries queued_s (registry wait before the run
// started) so queue time is never mistaken for execution time — duration_s
// in results is run-only.
func collectOne(reg *taskRegistry, tk bgTask) map[string]any {
	switch tk.State {
	case taskQueued, taskRunning:
		out := map[string]any{
			"task_id": tk.ID, "status": tk.State,
			"elapsed_s": math.Round(time.Since(tk.Created).Seconds()*10) / 10,
			"queued_s":  queuedSeconds(tk),
		}
		if tk.QueuedBehind != "" {
			out["queued_behind"] = tk.QueuedBehind
		}
		return out
	case taskDone:
		out := map[string]any{"task_id": tk.ID, "status": taskDone,
			"queued_s": queuedSeconds(tk)}
		for k, v := range tk.Result {
			out[k] = v
		}
		reg.Claim(tk.ID)
		return out
	default: // error, timeout, orphaned
		reg.Claim(tk.ID)
		out := map[string]any{
			"task_id": tk.ID, "status": tk.State, "error": tk.Err,
			"thread": tk.Spec.Thread, "cli": tk.Spec.CLI,
			"queued_s": queuedSeconds(tk),
		}
		if tk.State == taskTimeout {
			out["timeout_phase"] = tk.TimeoutPhase
			out["note"] = timeoutNote(tk.Spec.CLI, tk.TimeoutPhase, tk.TimeoutSawOutput)
		}
		return out
	}
}

// queuedSeconds is the registry wait before a task's run started, rounded to
// 0.1s: Started−Created once running, time-since-Created while still queued.
func queuedSeconds(tk bgTask) float64 {
	wait := time.Since(tk.Created)
	switch {
	case !tk.Started.IsZero():
		wait = tk.Started.Sub(tk.Created)
	case !tk.Finished.IsZero():
		// Never ran (orphaned while queued): the wait ended when it died,
		// not at collect time — a dead-server gap is not queue time.
		wait = tk.Finished.Sub(tk.Created)
	}
	if wait < 0 {
		wait = 0
	}
	return math.Round(wait.Seconds()*10) / 10
}

// timeoutNote tells the conductor what a timeout kill actually left behind,
// per phase, CLI, and evidence — promising a resumable session that doesn't
// exist (evidence-clean spawn kills ran nothing; agy has no session resume),
// or claiming "nothing ran" when the CLI demonstrably produced output, would
// make it re-do or skip the wrong work.
func timeoutNote(cli, phase string, sawOutput bool) string {
	if phase == string(agent.TimeoutSpawn) {
		if sawOutput {
			return "killed before any parseable protocol event, but the CLI DID produce output (protocol drift?) — real work may have run; check the workspace before re-dispatching"
		}
		return "the spawn produced no work — nothing ran and there is nothing to recover; re-dispatch the same message if still needed"
	}
	if cli == "agy" {
		return "timed out mid-run — agy sessions cannot be resumed; the workspace survives, check it for completed work before re-doing anything"
	}
	return "timed out mid-run — the session and workspace survive; dispatch to the same thread to resume, and check the workspace for completed work before re-doing anything"
}

// attributedMessage appends the styx commit-trailer instruction to
// write-capable dispatch messages so agent commits credit styx.
// Read-risk agents never commit; their messages pass through untouched.
// (Local one-shots never route through here — they don't commit.)
func attributedMessage(msg, risk string) string {
	if risk == "read" {
		return msg
	}
	return msg + "\n\n" + attribution.CommitInstruction
}

type dispatchArgs struct {
	Project        string   `json:"project"`
	Thread         string   `json:"thread"`
	CLI            string   `json:"cli"`
	Message        string   `json:"message"`
	Model          string   `json:"model"`
	Risk           string   `json:"risk"`
	ExtraRoots     []string `json:"extra_roots"`
	ConfirmToken   string   `json:"confirm_token"`
	Background     bool     `json:"background"`
	TimeoutMinutes int      `json:"timeout_minutes"` // per-dispatch wall-clock override; 0 = defaults
	StallMinutes   int      `json:"stall_minutes"`   // per-dispatch stall override; <0 disables, 0 = defaults
}

// agentDispatchSpec renders MCP dispatch args as the manager's DispatchSpec —
// the one place the timeout_minutes/stall_minutes overrides cross into the
// agent layer, shared by dispatch and dispatch_parallel so neither path can
// silently drop them.
func agentDispatchSpec(in dispatchArgs, model string) agent.DispatchSpec {
	spec := agent.DispatchSpec{
		Thread: in.Thread, CLI: in.CLI, Model: model,
		Message: attributedMessage(in.Message, in.Risk), ExtraRoots: in.ExtraRoots,
		ReadOnly: in.Risk == "read",
		Timeout:  time.Duration(in.TimeoutMinutes) * time.Minute,
	}
	if in.StallMinutes < 0 {
		spec.Stall = -1 // legitimately silent work: backstop only
	} else {
		spec.Stall = time.Duration(in.StallMinutes) * time.Minute
	}
	return spec
}

// checkOneShotArgs rejects agent-turn limit args on ollama/mlx one-shots:
// they have no agent turn, so the overrides would be silently ignored — and
// the conductor cannot observe an ignored argument.
func checkOneShotArgs(in dispatchArgs) error {
	if in.TimeoutMinutes != 0 || in.StallMinutes != 0 {
		return fmt.Errorf("%s one-shots take no timeout_minutes/stall_minutes — those bound agent turns (claude/codex/agy); drop them", in.CLI)
	}
	return nil
}

// checkAgentLimitArgs rejects limit args an agent dispatch would silently
// ignore: agy has no event stream, so stall_minutes never applies to it (its
// only limit is timeout_minutes), and a negative timeout_minutes has no
// meaning (unlike stall_minutes, where negative = disable).
func checkAgentLimitArgs(in dispatchArgs) error {
	if in.CLI == "agy" && in.StallMinutes != 0 {
		return fmt.Errorf("agy has no event stream — stall_minutes does not apply; only timeout_minutes bounds agy dispatches")
	}
	if in.TimeoutMinutes < 0 {
		return fmt.Errorf("timeout_minutes must be >= 0 (got %d); to disable stall detection use stall_minutes: -1", in.TimeoutMinutes)
	}
	return nil
}

// awaitedResult shapes an awaited dispatch's terminal payload. A timeout
// returns the structured collect map — the task was just claimed, so
// flattening it to an error string would discard the resume note for good.
// Other failures surface as plain errors, as before.
func awaitedResult(r map[string]any) (any, error) {
	switch r["status"] {
	case taskDone, taskTimeout:
		return r, nil
	default:
		return nil, fmt.Errorf("%v", r["error"])
	}
}

// conductorTools builds the dispatch + thread_status tool set bound to d.
// Task 5 appends memory_save + pipeline_run to the same slice.
func conductorTools(d *conductorDeps) []mcpserver.Tool {
	return conductorToolsWithHeartbeatInterval(d, time.Minute)
}

func conductorToolsWithHeartbeatInterval(d *conductorDeps, heartbeatInterval time.Duration) []mcpserver.Tool {
	return []mcpserver.Tool{
		{
			Name: "dispatch",
			Description: "Send work to a persistent agent thread (claude/codex/agy) or a one-shot local ollama/MLX task. " +
				"By default this WAITS: live progress streams while the agent works and the result returns inline — " +
				"use it for anything the user is waiting on. background:true detaches instead (returns a task_id; " +
				"collect fetches the result) — only when the user explicitly wants to keep working meanwhile. " +
				"For several agents at once use dispatch_parallel. risk: read|edit|ship. ship requires the confirm_token handshake. " +
				"Note: codex edit dispatches run sandboxed with NO network — the agent cannot git push; publish via a " +
				"ship-risk dispatch instead. Linked-worktree projects get their main repo auto-granted (--add-dir).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project":         map[string]any{"type": "string", "description": "registered project alias; empty = the project styx was launched in"},
					"thread":          map[string]any{"type": "string", "description": "thread name; empty = cli name"},
					"cli":             map[string]any{"type": "string", "enum": []string{"claude", "codex", "agy", "ollama", "mlx"}},
					"message":         map[string]any{"type": "string"},
					"model":           map[string]any{"type": "string", "description": "tier (opus|sonnet|haiku) or raw model id; empty = channel default (ollama uses the routing brain model; mlx uses its adapter default)"},
					"risk":            map[string]any{"type": "string", "enum": []string{"read", "edit", "ship"}},
					"extra_roots":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"confirm_token":   map[string]any{"type": "string"},
					"background":      map[string]any{"type": "boolean", "description": "true = return a task_id immediately and run in the background; collect fetches the result"},
					"timeout_minutes": map[string]any{"type": "integer", "description": "wall-clock cap for this dispatch, agent CLIs only — rejected on ollama/mlx one-shots (empty = generous default; negative rejected). Hangs are caught by output-stall detection, so only set this to bound a task you want stopped even while it is still active. On unix, kills allow a short flush grace, so the cap is soft by up to a minute"},
					"stall_minutes":   map[string]any{"type": "integer", "description": "no-output stall cap for this dispatch, claude/codex only — rejected on agy (no event stream; only timeout_minutes bounds it) and on one-shots (empty = default, ~15m). Set higher — or negative to disable stall detection entirely — for work that is legitimately silent longer than that; the wall clock still bounds it"},
				},
				"required": []string{"cli", "message", "risk"},
			},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in dispatchArgs
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("dispatch args: %w", err)
				}
				switch in.CLI {
				case "claude", "codex", "agy", "ollama", "mlx":
				default:
					return nil, fmt.Errorf("unknown cli %q (claude|codex|agy|ollama|mlx)", in.CLI)
				}
				if in.Message == "" {
					return nil, fmt.Errorf("message is required")
				}
				if in.Risk != "read" && in.Risk != "edit" && in.Risk != "ship" {
					return nil, fmt.Errorf("risk must be read|edit|ship, got %q", in.Risk)
				}
				oneShot := in.CLI == "ollama" || in.CLI == "mlx"
				if oneShot {
					if err := checkOneShotArgs(in); err != nil {
						return nil, err
					}
				} else if err := checkAgentLimitArgs(in); err != nil {
					return nil, err
				}
				if in.Background {
					if in.Risk == "ship" {
						return nil, fmt.Errorf("ship-risk dispatch cannot run in background — the confirmation handshake is interactive; dispatch it synchronously")
					}
					if oneShot {
						return nil, fmt.Errorf("%s one-shots are synchronous (local) — drop background", in.CLI)
					}
					if d.reg == nil {
						return nil, fmt.Errorf("background dispatch unavailable (no task registry)")
					}
					if err := d.spawnBudgetCheck(ctx, in.CLI); err != nil {
						return nil, err
					}
				}
				start := time.Now()
				if in.Risk == "ship" {
					res, err := d.gate.Check("dispatch:"+in.CLI, in.ConfirmToken)
					if err != nil {
						return nil, err
					}
					if !res.Allowed {
						return res, nil // brain reads token+message from the result
					}
				}
				if oneShot { // local subprocess/HTTP call, no thread machinery
					ch, ok := d.a.channels[in.CLI]
					if !ok {
						return nil, fmt.Errorf("dispatch %s: %s channel unavailable", in.CLI, in.CLI)
					}
					model := in.Model
					if model == "" && in.CLI == "ollama" {
						model = d.a.routing.Brain.Model // seeded default: qwen2.5-coder:7b
					}
					if model == "" && in.CLI == "ollama" {
						model = "qwen2.5-coder:7b"
					}
					if model == "" {
						model = channelmlx.DefaultModel
					}
					resp, err := ch.Send(ctx, channel.Request{
						Model: model, Prompt: in.Message,
					})
					errKind := ""
					if err != nil {
						errKind = "other"
					}
					if rerr := d.a.tracker.Record(ctx, budget.Event{
						Channel: in.CLI, Verb: "one-shot", Model: model,
						TokensIn: resp.EstTokensIn, TokensOut: resp.EstTokensOut,
						Success: err == nil, ErrorKind: errKind,
					}); rerr != nil {
						logStatus("budget record (%s one-shot) failed: %v", in.CLI, rerr)
					}
					if rerr := d.a.tracker.RecordOutcome(ctx, budget.Outcome{
						CLI: in.CLI, Model: model, Signals: dispatchSignals(in.Message),
						Risk: in.Risk, DurationS: math.Round(time.Since(start).Seconds()*10) / 10,
						TokensIn: resp.EstTokensIn, TokensOut: resp.EstTokensOut,
						ErrorKind: outcomeErrKind(err),
					}); rerr != nil {
						logStatus("outcome record (%s one-shot) failed: %v", in.CLI, rerr)
					}
					if err != nil {
						return nil, fmt.Errorf("%s dispatch: %w", in.CLI, err)
					}
					return map[string]any{"cli": in.CLI, "text": resp.Text,
						"model": model, "duration_s": math.Round(time.Since(start).Seconds()*10) / 10}, nil
				}
				m, err := d.managerFor(in.Project)
				if err != nil {
					return nil, err
				}
				model := in.Model
				if resolved, ok := d.a.routing.Tiers[model]; ok {
					model = resolved
				}
				thread := in.Thread
				if thread == "" {
					thread = in.CLI
				}
				meta := dispatchMeta{
					ProjectID: m.mgr.ProjectID, Thread: thread, CLI: in.CLI,
					Model: model, Risk: in.Risk, Signals: dispatchSignals(in.Message),
					Start: start,
				}
				spec := agentDispatchSpec(in, model)
				if in.Background {
					runFn := func(bctx context.Context, id string) (map[string]any, error) {
						// bctx is the server's root context: the task survives
						// this tool call returning and dies with the server.
						// The mechanical pulse mirrors mid-run; these brackets
						// keep the start/end frames prompt.
						bmeta := meta
						bmeta.Background = true
						bmeta.TaskID = id
						bmeta.Start = time.Now() // run start: queue wait is not execution time
						dspec := spec
						dspec.Detach = d.reg.detachIO(id) // survives this server; nil (attached) in tests
						d.mirrorNow()
						res, derr := m.mgr.Dispatch(bctx, dspec, nil)
						d.mirrorNow()
						return d.finishDispatch(bctx, bmeta, res, derr)
					}
					id, state := d.reg.Spawn(taskSpec{
						Project: in.Project, ProjectID: m.mgr.ProjectID, Thread: thread,
						CLI: in.CLI, Model: model, Risk: in.Risk, Signals: meta.Signals, Background: true,
					}, runFn)
					return map[string]any{"task_id": id, "thread": thread, "cli": in.CLI, "status": state}, nil
				}
				// Awaited (the default): spawn through the same registry as
				// background work — the ordering rules queue a thread collision
				// instead of erroring — and observe until terminal, streaming
				// board-derived progress. Cancellation (host Esc) detaches: the
				// task keeps running and stays collectible; work is never lost
				// (spec: awaited = observed background).
				if d.reg == nil {
					return nil, fmt.Errorf("dispatch unavailable (no task registry)")
				}
				runFn := func(bctx context.Context, id string) (map[string]any, error) {
					ameta := meta
					ameta.TaskID = id
					ameta.Start = time.Now() // run start: queue wait is not execution time
					dspec := spec
					dspec.Detach = d.reg.detachIO(id) // survives this server; nil (attached) in tests
					d.mirrorNow()
					res, derr := m.mgr.Dispatch(bctx, dspec, nil)
					d.mirrorNow()
					return d.finishDispatch(bctx, ameta, res, derr)
				}
				id, _ := d.reg.Spawn(taskSpec{
					Project: in.Project, ProjectID: m.mgr.ProjectID, Thread: thread,
					CLI: in.CLI, Model: model, Risk: in.Risk, Signals: meta.Signals,
				}, runFn)
				notify, _ := mcpserver.ProgressFn(ctx)
				out := d.awaitTasks(ctx, []string{id}, notify)
				if out.Detached {
					return map[string]any{"detached": true, "task_id": id,
						"note": "await interrupted; the task keeps running — collect fetches its result"}, nil
				}
				return awaitedResult(out.Results[0])
			},
		},
		{
			Name:        "thread_status",
			Description: "List this project's persistent agent threads with turn counts and context usage.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "registered project alias; empty = the project styx was launched in"}}},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Project string `json:"project"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("thread_status args: %w", err)
				}
				m, err := d.managerFor(in.Project)
				if err != nil {
					return nil, err
				}
				tasks := []string{}
				for _, tk := range d.reg.Snapshot() {
					if tk.State == taskQueued || tk.State == taskRunning || !tk.Claimed {
						tasks = append(tasks, taskLine(tk))
					}
				}
				return map[string]any{"threads": m.mgr.StatusLines(), "tasks": tasks}, nil
			},
		},
		{
			Name:        "memory_save",
			Description: "Persist a durable fact, decision, todo, or routing preference to styx memory.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "registered project alias; empty = the project styx was launched in"},
				"kind":    map[string]any{"type": "string", "enum": []string{"fact", "decision", "todo", "routing-preference", "user-preference", "retrospective"}},
				"text":    map[string]any{"type": "string"},
				"scope":   map[string]any{"type": "string"},
			}, "required": []string{"kind", "text"}},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Project, Kind, Text, Scope string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("memory_save args: %w", err)
				}
				switch memory.Kind(in.Kind) {
				case memory.KindFact, memory.KindDecision, memory.KindTodo, memory.KindRoutingPreference,
					memory.KindUserPreference, memory.KindRetrospective:
				default:
					return nil, fmt.Errorf("unknown kind %q", in.Kind)
				}
				if in.Text == "" {
					return nil, fmt.Errorf("text is required")
				}
				kind := memory.Kind(in.Kind)
				var store *memory.Store
				projectName := ""
				defaultScope := "project"
				if kind == memory.KindRoutingPreference || kind == memory.KindUserPreference || kind == memory.KindRetrospective {
					// Routing and learning kinds are about the user/session, not one repo:
					// they live in global.db (no project resolution needed).
					g, err := d.globalMem()
					if err != nil {
						return nil, err
					}
					store, defaultScope = g, "global"
				} else {
					m, err := d.managerFor(in.Project)
					if err != nil {
						return nil, err
					}
					store, projectName = m.mem, m.mgr.Project.Name
				}
				vec, err := d.emb.Embed(ctx, in.Text)
				if err != nil {
					return nil, fmt.Errorf("embed (is ollama up?): %w", err)
				}
				scope := in.Scope
				if scope == "" {
					scope = defaultScope
				}
				id, err := store.Add(ctx, memory.Item{
					Kind: kind, Text: in.Text, Source: "conductor",
					Project: projectName, Scope: scope, Confidence: 0.9, Embedding: vec,
				})
				if err != nil {
					return nil, fmt.Errorf("save memory: %w", err)
				}
				return map[string]any{"saved": true, "id": id}, nil
			},
		},
		{
			Name:        "pipeline_run",
			Serial:      true,
			Description: "Run a styx pipeline: research | review | intel | auto | debug | ship. debug is ultraFerdDebug: an agy repository sweep plus independent codex/claude review, diagnosis-only with no edits. auto ships (branch→push→PR) and requires the confirm_token handshake. ship publishes the current branch's committed work as a validated PR (truth-rendered body, static fallback) and requires the confirm_token handshake.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"pipeline":      map[string]any{"type": "string", "enum": []string{"research", "review", "intel", "auto", "debug", "ship"}},
				"arg":           map[string]any{"type": "string"},
				"confirm_token": map[string]any{"type": "string"},
			}, "required": []string{"pipeline"}},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Pipeline     string `json:"pipeline"`
					Arg          string `json:"arg"`
					ConfirmToken string `json:"confirm_token"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("pipeline_run args: %w", err)
				}
				switch in.Pipeline {
				case "research", "review", "intel", "auto", "debug", "ship":
				default:
					return nil, fmt.Errorf("unknown pipeline %q", in.Pipeline)
				}
				if in.Pipeline == "auto" || in.Pipeline == "ship" {
					action := "pipeline:" + in.Pipeline
					res, err := d.gate.Check(action, in.ConfirmToken)
					if err != nil {
						return nil, err
					}
					if !res.Allowed {
						return res, nil // brain reads token+message from the result
					}
				}
				// Long pipelines narrate rounds to the host when it asked for
				// progress (params._meta.progressToken) — a 20-minute research
				// run must not look identical to a hang.
				prog := d.a.progress
				if fn, ok := mcpserver.ProgressFn(ctx); ok {
					progressWriter := &progressFnWriter{fn: fn}
					prog = progress.New(progressWriter, false, false)
					stopHeartbeat := startPipelineHeartbeat(ctx, progressWriter, in.Pipeline, heartbeatInterval)
					defer stopHeartbeat()
				}
				switch in.Pipeline { // same calls as the REPL pipelines map (repl.go:625)
				case "research":
					if err := cmdResearch(ctx, d.a, prog, []string{in.Arg}); err != nil {
						return nil, fmt.Errorf("pipeline research: %w", err)
					}
					// Mirror the REPL's research entry: index the newest brief
					// into project memory for recall. Best-effort like
					// indexNewestBrief itself — failures are narrated on
					// stderr, never fail the already-completed research.
					if proj, err := resolveGlobalTarget(""); err != nil {
						logStatus("pipeline research: brief not indexed: %v", err)
					} else if m, err := d.managerForProject(proj); err != nil {
						logStatus("pipeline research: brief not indexed: %v", err)
					} else {
						indexNewestBrief(ctx, m.mem, d.emb, filepath.Join(proj.Path, proj.ResearchDir))
					}
				case "debug":
					if err := cmdDebug(ctx, d.a, prog, []string{in.Arg}); err != nil {
						return nil, fmt.Errorf("pipeline debug: %w", err)
					}
					if proj, err := resolveGlobalTarget(""); err != nil {
						logStatus("pipeline debug: report not indexed: %v", err)
					} else if m, err := d.managerForProject(proj); err != nil {
						logStatus("pipeline debug: report not indexed: %v", err)
					} else {
						debugDir := proj.DebugDir
						if debugDir == "" {
							debugDir = "styx/debug"
						}
						indexNewestReport(ctx, m.mem, d.emb, filepath.Join(proj.Path, debugDir))
					}
				case "review":
					if err := cmdReview(ctx, d.a, nil); err != nil {
						return nil, fmt.Errorf("pipeline review: %w", err)
					}
				case "intel":
					// Mirror the REPL's intel entry (cmdIntel with the focused
					// project's name): the MCP server's "current" project is
					// its cwd project — the launcher starts `styx mcp` in the
					// project dir — resolved via resolveGlobalTarget exactly
					// like research/review/auto resolve theirs internally.
					proj, err := resolveGlobalTarget("")
					if err != nil {
						return nil, fmt.Errorf("pipeline intel: %w", err)
					}
					if err := cmdIntel(ctx, d.a, []string{proj.Name}); err != nil {
						return nil, fmt.Errorf("pipeline intel: %w", err)
					}
				case "auto":
					if err := cmdAuto(ctx, d.a, []string{in.Arg}); err != nil {
						return nil, fmt.Errorf("pipeline auto: %w", err)
					}
				case "ship":
					run, err := runShip(ctx, d.a, []string{in.Arg})
					if err != nil {
						return nil, fmt.Errorf("pipeline ship: %w", err)
					}
					return map[string]any{
						"pipeline":        in.Pipeline,
						"done":            true,
						"pr_url":          run.PRURL,
						"metadata_errors": append([]string{}, run.MetadataErrors...),
						"note":            "artifacts under styx/research/, styx/debug/, and styx/plans/; runs ls for pipeline state",
					}, nil
				}
				return map[string]any{"pipeline": in.Pipeline, "done": true,
					"note": "artifacts under styx/research/, styx/debug/, and styx/plans/; runs ls for pipeline state"}, nil
			},
		},
		{
			Name: "rate_dispatch",
			Description: "Rate a recent dispatch outcome as notably good or bad (feeds styx learn). " +
				"Rate only notable outcomes — not every dispatch.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"thread_or_task": map[string]any{"type": "string", "description": "thread name or background task id; the most recent matching outcome is rated"},
				"ok":             map[string]any{"type": "boolean", "description": "true = notably good, false = notably bad"},
				"note":           map[string]any{"type": "string", "description": "one line on why (optional)"},
			}, "required": []string{"thread_or_task", "ok"}},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					ThreadOrTask string `json:"thread_or_task"`
					OK           bool   `json:"ok"`
					Note         string `json:"note"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("rate_dispatch args: %w", err)
				}
				if in.ThreadOrTask == "" {
					return nil, fmt.Errorf("thread_or_task is required")
				}
				id, err := d.a.tracker.RateOutcome(ctx, in.ThreadOrTask, in.OK, in.Note)
				if err != nil {
					return nil, err
				}
				return map[string]any{"rated": true, "outcome_id": id, "target": in.ThreadOrTask}, nil
			},
		},
		{
			Name: "collect",
			Description: "Fetch background dispatch results. With task_id: that task's result (or its " +
				"live status). Without task_id: every finished-unclaimed result plus one-line summaries " +
				"of running/queued tasks. Set wait:true to BLOCK until the target task(s) — or, with no " +
				"task_id, ALL currently-outstanding background tasks — finish, streaming live progress; " +
				"this is how you wait on background work — never poll with timers. timeout_s caps the " +
				"wait (default: none); on timeout the call returns current status and the tasks keep running.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"task_id":   map[string]any{"type": "string", "description": "task id from dispatch background:true; omit to collect/await everything outstanding"},
				"wait":      map[string]any{"type": "boolean", "description": "block until the target task(s) reach a terminal state; streams heartbeats while blocked"},
				"timeout_s": map[string]any{"type": "integer", "description": "max seconds to block when wait:true; omit for no timeout"},
			}},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					TaskID  string `json:"task_id"`
					Wait    bool   `json:"wait"`
					Timeout int    `json:"timeout_s"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("collect args: %w", err)
				}
				if in.Timeout < 0 {
					return nil, fmt.Errorf("timeout_s must be non-negative")
				}

				collectAll := func() map[string]any {
					results := []map[string]any{}
					pending := []string{}
					for _, tk := range d.reg.Snapshot() {
						switch tk.State {
						case taskQueued, taskRunning:
							pending = append(pending, taskLine(tk))
						default:
							if !tk.Claimed {
								results = append(results, collectOne(d.reg, tk))
							}
						}
					}
					return map[string]any{"results": results, "pending": pending}
				}

				if !in.Wait {
					if in.TaskID == "" {
						return collectAll(), nil
					}
					tk, ok := d.reg.Get(in.TaskID)
					if !ok {
						return nil, fmt.Errorf("unknown task %q — thread_status lists live and unclaimed tasks", in.TaskID)
					}
					return collectOne(d.reg, tk), nil
				}

				ids := []string{}
				if in.TaskID != "" {
					if _, ok := d.reg.Get(in.TaskID); !ok {
						return nil, fmt.Errorf("unknown task %q — thread_status lists live and unclaimed tasks", in.TaskID)
					}
					ids = append(ids, in.TaskID)
				} else {
					for _, tk := range d.reg.Snapshot() {
						if tk.State == taskQueued || tk.State == taskRunning {
							ids = append(ids, tk.ID)
						}
					}
					if len(ids) == 0 {
						return collectAll(), nil
					}
				}

				obsCtx := ctx
				if in.Timeout > 0 {
					var cancel context.CancelFunc
					obsCtx, cancel = context.WithTimeout(ctx, time.Duration(in.Timeout)*time.Second)
					defer cancel()
				}
				notify, _ := mcpserver.ProgressFn(ctx)
				out := d.awaitTasks(obsCtx, ids, notify)
				if !out.Detached {
					if in.TaskID != "" {
						if len(out.Results) == 0 {
							return nil, fmt.Errorf("collect awaited task %q disappeared", in.TaskID)
						}
						return out.Results[0], nil
					}
					return map[string]any{"results": out.Results, "pending": []string{}}, nil
				}

				timedOut := in.Timeout > 0 && ctx.Err() == nil
				if in.TaskID != "" {
					if timedOut {
						tk, ok := d.reg.Get(in.TaskID)
						if !ok {
							return nil, fmt.Errorf("collect timed-out task %q disappeared", in.TaskID)
						}
						res := collectOne(d.reg, tk)
						res["timed_out"] = true
						return res, nil
					}
					return map[string]any{
						"detached": true, "task_id": in.TaskID,
						"note": "await interrupted; the task keeps running — collect fetches its result",
					}, nil
				}
				res := collectAll()
				if timedOut {
					res["timed_out"] = true
				} else {
					res["detached"] = true
					res["note"] = "await interrupted; tasks keep running — collect fetches their results"
				}
				return res, nil
			},
		},
		{
			Name: "dispatch_parallel",
			Description: "Run several agent dispatches in parallel and WAIT for all of them: live combined " +
				"progress streams while they work and every result returns inline, in input order. This is the " +
				"default for multi-agent work the user is waiting on. read|edit risk only (no ship, no local one-shots); " +
				"thread/project collisions queue per the ordering rules. Cancelling detaches: tasks keep running, " +
				"collect fetches their results.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tasks": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"project":         map[string]any{"type": "string", "description": "registered project alias; empty = the project styx was launched in"},
								"thread":          map[string]any{"type": "string", "description": "thread name; empty = cli name"},
								"cli":             map[string]any{"type": "string", "enum": []string{"claude", "codex", "agy"}},
								"message":         map[string]any{"type": "string"},
								"model":           map[string]any{"type": "string", "description": "tier (opus|sonnet|haiku) or raw model id; empty = channel default"},
								"risk":            map[string]any{"type": "string", "enum": []string{"read", "edit"}},
								"extra_roots":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"timeout_minutes": map[string]any{"type": "integer", "description": "wall-clock cap for this task (empty = generous default; negative rejected); on unix, soft by up to a minute of flush grace"},
								"stall_minutes":   map[string]any{"type": "integer", "description": "no-output stall cap for this task, claude/codex only — rejected on agy (empty = default, ~15m; negative disables stall detection)"},
							},
							"required": []string{"cli", "message", "risk"},
						},
					},
				},
				"required": []string{"tasks"},
			},
			Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Tasks []dispatchArgs `json:"tasks"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("dispatch_parallel args: %w", err)
				}
				if len(in.Tasks) == 0 {
					return nil, fmt.Errorf("tasks is required (at least one)")
				}
				if d.reg == nil {
					return nil, fmt.Errorf("dispatch_parallel unavailable (no task registry)")
				}
				results := make([]map[string]any, len(in.Tasks))
				var ids []string
				idIndex := map[string]int{}
				for i, tin := range in.Tasks {
					fail := func(err error) {
						results[i] = map[string]any{"status": taskError, "error": err.Error(),
							"cli": tin.CLI, "thread": tin.Thread}
					}
					switch tin.CLI {
					case "claude", "codex", "agy":
					default:
						fail(fmt.Errorf("unknown cli %q (claude|codex|agy — ollama/mlx one-shots and ship risk are single-dispatch only)", tin.CLI))
						continue
					}
					if tin.Message == "" {
						fail(fmt.Errorf("message is required"))
						continue
					}
					if tin.Risk != "read" && tin.Risk != "edit" {
						fail(fmt.Errorf("risk must be read|edit in a parallel dispatch, got %q", tin.Risk))
						continue
					}
					if err := checkAgentLimitArgs(tin); err != nil {
						fail(err)
						continue
					}
					if err := d.spawnBudgetCheck(ctx, tin.CLI); err != nil {
						fail(err)
						continue
					}
					m, err := d.managerFor(tin.Project)
					if err != nil {
						fail(err)
						continue
					}
					model := tin.Model
					if resolved, ok := d.a.routing.Tiers[model]; ok {
						model = resolved
					}
					thread := tin.Thread
					if thread == "" {
						thread = tin.CLI
					}
					meta := dispatchMeta{
						ProjectID: m.mgr.ProjectID, Thread: thread, CLI: tin.CLI,
						Model: model, Risk: tin.Risk, Signals: dispatchSignals(tin.Message),
						Start: time.Now(),
					}
					spec := agentDispatchSpec(tin, model)
					mgr := m.mgr
					runFn := func(bctx context.Context, id string) (map[string]any, error) {
						ameta := meta
						ameta.TaskID = id
						ameta.Start = time.Now() // run start: queue wait is not execution time
						dspec := spec
						dspec.Detach = d.reg.detachIO(id) // survives this server; nil (attached) in tests
						d.mirrorNow()
						res, derr := mgr.Dispatch(bctx, dspec, nil)
						d.mirrorNow()
						return d.finishDispatch(bctx, ameta, res, derr)
					}
					id, _ := d.reg.Spawn(taskSpec{
						Project: tin.Project, ProjectID: m.mgr.ProjectID, Thread: thread,
						CLI: tin.CLI, Model: model, Risk: tin.Risk, Signals: meta.Signals,
					}, runFn)
					ids = append(ids, id)
					idIndex[id] = i
				}
				if len(ids) == 0 {
					return map[string]any{"results": results, "detached": false}, nil
				}
				notify, _ := mcpserver.ProgressFn(ctx)
				out := d.awaitTasks(ctx, ids, notify)
				if out.Detached {
					return map[string]any{"detached": true, "task_ids": ids, "results": results,
						"note": "await interrupted; tasks keep running — collect fetches their results"}, nil
				}
				for j, id := range ids {
					results[idIndex[id]] = out.Results[j]
				}
				return map[string]any{"results": results, "detached": false}, nil
			},
		},
	}
}
