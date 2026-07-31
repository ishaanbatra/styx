package main

// Background task registry for conductor dispatches (B1, spec
// docs/superpowers/specs/2026-07-07-styx-async-dispatch-design.md).
// In-memory, mutex-guarded; WATCH goroutines derive from the MCP server's
// root context and die with it, but the agent subprocesses themselves run
// detached (agent.DetachedRunner) and survive it — no daemons, just
// orphan-adoptable children. State files under ~/.config/styx/state/tasks/
// carry each task's full collect payload plus the detached adoption seed
// (pid, output file), so a restarted server re-adopts live turns and
// recovers finished ones; only work that never produced anything is
// reported lost.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/mcpserver"
	"github.com/ishaanbatra/styx/internal/memguard"
	"github.com/ishaanbatra/styx/internal/pipeline"
)

// Task states. queued|running are "live"; done|error|timeout|orphaned are
// terminal and stay visible until claimed via collect. timeout is distinct
// from error because its recovery differs: the agent's session survives a
// timeout kill, so dispatching to the same thread resumes the work.
const (
	taskQueued   = "queued"
	taskRunning  = "running"
	taskDone     = "done"
	taskError    = "error"
	taskTimeout  = "timeout"
	taskOrphaned = "orphaned"
)

// taskSpec is what the registry needs about a dispatch for ordering rules
// and status rendering.
type taskSpec struct {
	Project    string // registry alias as passed ("" = launch-dir project)
	ProjectID  string // resolved stable project id (ordering key)
	Thread     string // resolved thread name (cli-defaulted)
	CLI        string
	Model      string
	Risk       string // read | edit (ship is rejected at spawn)
	Signals    string // routing signals of the message; persisted so an adopted completion's outcome row keeps them
	Background bool   // true = background:true dispatch; persisted so adopted outcome rows keep the flag
}

// bgTask is one background dispatch. Fields are guarded by the registry
// mutex; Get/Snapshot hand out copies.
type bgTask struct {
	ID               string // t1, t2, … monotonic within a server lifetime (o<n> for adopted orphans)
	RunID            string // collision-free id used for the state file name
	Spec             taskSpec
	State            string
	QueuedBehind     string // blocking task id ("" = waiting on capacity, or not queued)
	Created          time.Time
	Started          time.Time
	Finished         time.Time
	Result           map[string]any
	Err              string
	TimeoutPhase     string // spawn|stall|deadline when State is timeout; keys the collect note
	TimeoutSawOutput bool   // output was seen before the kill completed (spawn evidence)
	PID              int    // detached subprocess pid; the adoption seed after a restart
	Output           string // detached stdout stream file
	Stderr           string // detached stderr file
	Claimed          bool

	run func(context.Context, string) (map[string]any, error)
}

// taskRegistry owns every background task of one `styx mcp` process.
type taskRegistry struct {
	mu      sync.Mutex
	limit   int
	seq     int
	rootCtx context.Context
	tasks   map[string]*bgTask
	order   []string        // creation order, stable listing
	dir     string          // state-file mirror dir; "" disables persistence (unit tests)
	board   *activity.Board // liveness source for the piggyback bg line; nil ok
	level   func() memguard.Level

	memoryStalled bool // true after this Critical-pressure episode was narrated
}

// newTaskRegistry builds a registry. Run goroutines derive from rootCtx —
// the server's root context, NOT any tool call's — so tasks survive the
// spawning call returning; when the server dies only the WATCHES die
// (ErrWatchDetached), the detached subprocesses keep running. board (nil ok)
// is the shared conductor liveness board the piggyback status line reads
// each task's last action from.
func newTaskRegistry(rootCtx context.Context, limit int, board *activity.Board, levels ...func() memguard.Level) *taskRegistry {
	if limit <= 0 {
		limit = 4
	}
	level := memguard.Current
	if len(levels) > 0 && levels[0] != nil {
		level = levels[0]
	}
	return &taskRegistry{
		limit:   limit,
		rootCtx: rootCtx,
		tasks:   map[string]*bgTask{},
		board:   board,
		level:   level,
	}
}

// Spawn registers a task and starts it immediately when the cap and ordering
// rules allow, else leaves it queued. Returns the task id and initial state.
// The run func receives the assigned id so completion bookkeeping (outcome
// rows) can reference the task.
func (r *taskRegistry) Spawn(spec taskSpec, run func(context.Context, string) (map[string]any, error)) (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := fmt.Sprintf("t%d", r.seq)
	t := &bgTask{
		ID:      id,
		RunID:   pipeline.NewRunID("task-" + id + "-" + spec.CLI),
		Spec:    spec,
		State:   taskQueued,
		Created: time.Now(),
		run:     run,
	}
	r.tasks[id] = t
	r.order = append(r.order, id)
	r.startEligibleLocked()
	r.persistLocked(t)
	return id, t.State
}

// startEligibleLocked promotes queued tasks in creation order while capacity
// and the ordering rules allow. Callers hold r.mu.
func (r *taskRegistry) startEligibleLocked() {
	hasQueued := false
	for _, id := range r.order {
		if r.tasks[id].State == taskQueued {
			hasQueued = true
			break
		}
	}
	level := r.level
	if level == nil {
		level = memguard.Current
	}
	if hasQueued && level() == memguard.Critical {
		if !r.memoryStalled {
			logStatus("background task queue stalled: host under critical memory pressure; close apps or retry")
			r.memoryStalled = true
		}
		return
	}
	r.memoryStalled = false

	running := 0
	for _, id := range r.order {
		if r.tasks[id].State == taskRunning {
			running++
		}
	}
	for _, id := range r.order {
		t := r.tasks[id]
		if t.State != taskQueued {
			continue
		}
		if blocker := r.conflictLocked(t); blocker != "" {
			t.QueuedBehind = blocker
			continue
		}
		if running >= r.limit {
			t.QueuedBehind = "" // waiting on capacity, not on a specific task
			continue
		}
		t.State = taskRunning
		t.QueuedBehind = ""
		t.Started = time.Now()
		running++
		logStatus("task %s started (%s, thread %s)", t.ID, t.Spec.CLI, t.Spec.Thread)
		go r.execute(t)
	}
}

// conflictLocked returns the id of the running task that blocks t, or "".
// Rule 1 — per-thread serialization: same project+thread never runs
// concurrently (session resume is stateful). Rule 2 — per-project write
// queue: an edit-risk task waits for any running edit-risk task on the same
// project; read-risk tasks run freely in parallel.
func (r *taskRegistry) conflictLocked(t *bgTask) string {
	for _, id := range r.order {
		o := r.tasks[id]
		if o.State != taskRunning {
			continue
		}
		if o.Spec.ProjectID == t.Spec.ProjectID && o.Spec.Thread == t.Spec.Thread {
			return o.ID
		}
		if t.Spec.Risk != "read" && o.Spec.Risk != "read" && o.Spec.ProjectID == t.Spec.ProjectID {
			return o.ID
		}
	}
	return ""
}

// execute runs one task to completion on its own goroutine, then promotes
// whatever its completion unblocked.
func (r *taskRegistry) execute(t *bgTask) {
	res, err := t.run(r.rootCtx, t.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if errors.Is(err, agent.ErrWatchDetached) {
		// The WATCH died (server shutting down), not the turn: the detached
		// subprocess keeps running. Leave the task running on disk — its pid
		// and output file are the next lifetime's adoption seed.
		logStatus("task %s watch detached — the turn keeps running; a restarted styx mcp re-adopts it", t.ID)
		r.persistLocked(t)
		return
	}
	t.Finished = time.Now()
	if err != nil {
		t.State = taskError
		t.Err = err.Error()
		if te, ok := agent.AsTimeout(err); ok {
			t.State = taskTimeout
			t.TimeoutPhase = string(te.Phase)
			t.TimeoutSawOutput = te.SawOutput
		}
		logStatus("task %s %s: %v", t.ID, t.State, err)
	} else {
		t.State = taskDone
		t.Result = res
		logStatus("task %s done (%s) — collect to read it", t.ID, t.Spec.CLI)
	}
	r.persistLocked(t)
	r.startEligibleLocked()
}

// Get returns a copy of the task (safe to read without the lock).
func (r *taskRegistry) Get(id string) (bgTask, bool) {
	if r == nil {
		return bgTask{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok {
		return bgTask{}, false
	}
	return *t, true
}

// Claim marks a finished task collected so it stops resurfacing.
func (r *taskRegistry) Claim(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tasks[id]; ok {
		t.Claimed = true
		r.persistLocked(t)
	}
}

// Snapshot returns copies of all tasks in creation order. Nil-safe.
func (r *taskRegistry) Snapshot() []bgTask {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]bgTask, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, *r.tasks[id])
	}
	return out
}

// liveStatusLine renders the compact piggyback line for queued and running
// tasks. "" when there is nothing live to report. Nil-safe.
func (r *taskRegistry) liveStatusLine() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var parts []string
	for _, id := range r.order {
		t := r.tasks[id]
		switch t.State {
		case taskRunning:
			line := fmt.Sprintf("%s running (%s, %s)", t.ID, t.Spec.CLI, elapsedShort(time.Since(t.Started)))
			if r.board != nil {
				// Match the project-qualified board key, not the bare thread:
				// the board is shared across every project, so two projects each
				// running a "codex" task would otherwise cross-attribute (the
				// Manager keys entries as agent.BoardLabel(projectID, thread)).
				key := agent.BoardLabel(t.Spec.ProjectID, t.Spec.Thread)
				for _, st := range r.board.Snapshot() {
					if st.Label == key && st.Last != "" {
						line += " — " + st.Last
						break
					}
				}
			}
			parts = append(parts, line)
		case taskQueued:
			if t.QueuedBehind != "" {
				parts = append(parts, fmt.Sprintf("%s queued behind %s (%s)", t.ID, t.QueuedBehind, elapsedShort(time.Since(t.Created))))
			} else {
				parts = append(parts, fmt.Sprintf("%s queued at cap (%s)", t.ID, elapsedShort(time.Since(t.Created))))
			}
		}
	}
	return strings.Join(parts, "; ")
}

// doneStatusLine renders unclaimed terminal tasks as a distinct, loud notice
// so completions cannot be buried in routine live-task status. Nil-safe.
func (r *taskRegistry) doneStatusLine() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var parts []string
	for _, id := range r.order {
		t := r.tasks[id]
		if !isTerminal(t.State) || t.Claimed {
			continue
		}
		state := ""
		if t.State != taskDone {
			state = " " + t.State
		}
		parts = append(parts, fmt.Sprintf("DONE: %s%s (%s, thread %s) — call collect",
			t.ID, state, t.Spec.CLI, t.Spec.Thread))
	}
	return strings.Join(parts, " · ")
}

// taskLine renders one task for thread_status / collect pending summaries.
func taskLine(t bgTask) string {
	switch t.State {
	case taskRunning:
		return fmt.Sprintf("%s %s (%s, thread %s, %s)", t.ID, t.State, t.Spec.CLI, t.Spec.Thread, elapsedShort(time.Since(t.Started)))
	case taskQueued:
		behind := "at cap"
		if t.QueuedBehind != "" {
			behind = "behind " + t.QueuedBehind
		}
		return fmt.Sprintf("%s queued %s (%s, thread %s, %s)", t.ID, behind, t.Spec.CLI, t.Spec.Thread, elapsedShort(time.Since(t.Created)))
	default:
		claimed := ""
		if !t.Claimed {
			claimed = " unclaimed"
		}
		return fmt.Sprintf("%s %s%s (%s, thread %s)", t.ID, t.State, claimed, t.Spec.CLI, t.Spec.Thread)
	}
}

// elapsedShort renders a duration as 12s / 4m03s / 1h12m for status lines.
func elapsedShort(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

// persistLocked mirrors task state to disk. No-op when r.dir is unset
// (disabled in unit tests that don't need persistence). Callers hold r.mu.
func (r *taskRegistry) persistLocked(t *bgTask) {
	if r.dir == "" {
		return
	}
	writeTaskFile(r.dir, t)
}

// taskFile is the JSON state mirror of one task: the full collect payload
// (result, error, timeout phase/evidence) plus the detached adoption seed
// (pid, stream files, signals, background flag, owner pid), enabling result
// recovery and live re-adoption after a restart. Only never-started work is
// a reported loss.
type taskFile struct {
	RunID            string         `json:"run_id"`
	ID               string         `json:"id"`
	State            string         `json:"state"`
	Project          string         `json:"project"`
	ProjectID        string         `json:"project_id"`
	Thread           string         `json:"thread"`
	CLI              string         `json:"cli"`
	Model            string         `json:"model"`
	Risk             string         `json:"risk"`
	Created          time.Time      `json:"created"`
	Started          time.Time      `json:"started,omitempty"`
	Finished         time.Time      `json:"finished,omitempty"`
	Err              string         `json:"error,omitempty"`
	TimeoutPhase     string         `json:"timeout_phase,omitempty"`
	TimeoutSawOutput bool           `json:"timeout_saw_output,omitempty"`
	PID              int            `json:"pid,omitempty"`
	OwnerPID         int            `json:"owner_pid,omitempty"`
	Background       bool           `json:"background,omitempty"`
	Output           string         `json:"output,omitempty"`
	Stderr           string         `json:"stderr,omitempty"`
	Signals          string         `json:"signals,omitempty"`
	Result           map[string]any `json:"result,omitempty"`
	Claimed          bool           `json:"claimed"`
}

// writeTaskFile mirrors one task to <dir>/<run-id>.json (atomic tmp+rename).
// Best-effort: a mirror failure is narrated, never fails the task.
func writeTaskFile(dir string, t *bgTask) {
	tf := taskFile{
		RunID: t.RunID, ID: t.ID, State: t.State,
		Project: t.Spec.Project, ProjectID: t.Spec.ProjectID, Thread: t.Spec.Thread,
		CLI: t.Spec.CLI, Model: t.Spec.Model, Risk: t.Spec.Risk, Signals: t.Spec.Signals,
		Created: t.Created, Started: t.Started, Finished: t.Finished,
		Err: t.Err, TimeoutPhase: t.TimeoutPhase, TimeoutSawOutput: t.TimeoutSawOutput,
		PID: t.PID, Output: t.Output, Stderr: t.Stderr, Result: t.Result,
		OwnerPID: os.Getpid(), Background: t.Spec.Background,
		Claimed: t.Claimed,
	}
	b, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		logStatus("task mirror %s: %v", t.ID, err)
		return
	}
	path := filepath.Join(dir, tf.RunID+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		logStatus("task mirror %s: %v", t.ID, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		logStatus("task mirror %s: %v", t.ID, err)
	}
}

// adoptOrphanedTaskFiles scans dir at server start. Files owned by another
// LIVE styx mcp (owner_pid probe) are left entirely alone — adopting them
// would double-supervise one turn. Reconstructible unclaimed files survive
// as themselves (timeout/error/done-with-result/running-with-pid); only
// genuinely lost states — queued, running without a pid, done without a
// persisted result — flip to orphaned on disk. Everything unclaimed (and
// unowned) is returned for adoption. Claimed files finished more than
// maxClaimedAge ago are pruned along with their stream files. Best-effort
// throughout: unreadable files are narrated and skipped.
//
// Deviation from the task brief: the brief's on-disk orphan-flip write
// (MarshalIndent/WriteFile/Rename) swallowed its errors. That violates the
// project's never-swallow-errors invariant, so both failure paths are
// narrated via logStatus below, matching writeTaskFile's convention. A
// MarshalIndent failure skips the write but still returns the in-memory
// orphan — the loss is real and must be reported this session even if the
// on-disk flip couldn't be persisted; the next scan will retry the flip.
func adoptOrphanedTaskFiles(dir string, maxClaimedAge time.Duration) []taskFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			logStatus("task scan: %v", err)
		}
		return nil
	}
	var orphans []taskFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			logStatus("task scan %s: %v", e.Name(), err)
			continue
		}
		var tf taskFile
		if err := json.Unmarshal(b, &tf); err != nil {
			logStatus("task scan %s: %v", e.Name(), err)
			continue
		}
		if tf.Claimed {
			if !tf.Finished.IsZero() && time.Since(tf.Finished) > maxClaimedAge {
				for _, p := range []string{path, tf.Output, tf.Stderr} {
					if p == "" {
						continue
					}
					if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
						logStatus("task prune %s: %v", filepath.Base(p), err)
					}
				}
			}
			continue
		}
		if tf.OwnerPID > 0 && tf.OwnerPID != os.Getpid() && agent.PIDAlive(tf.OwnerPID) {
			// Another live styx mcp owns this task (two hosts, one state
			// dir): adopting it would give two watchers kill authority over
			// one turn and double-record its outcome. Leave it entirely
			// alone.
			continue
		}
		// Fully-reconstructible tasks survive the restart as themselves:
		// their entire collect payload — or, for running detached tasks, the
		// adoption seed (pid + output file) — is on disk. Only genuinely
		// lost states flip to orphaned below.
		switch {
		case tf.State == taskTimeout, // state, error, phase all persisted
			tf.State == taskError,                    // the error string IS the payload
			tf.State == taskDone && tf.Result != nil, // detached results persist
			tf.State == taskRunning && tf.PID > 0:    // live (or recoverable) detached turn
			orphans = append(orphans, tf)
			continue
		}
		prior := tf.State
		tf.State = taskOrphaned
		if tf.Err == "" || prior == taskQueued || prior == taskRunning || prior == taskDone {
			tf.Err = fmt.Sprintf("lost when styx mcp exited (state was %q); no result — re-dispatch if still needed", prior)
		}
		nb, err := json.MarshalIndent(tf, "", "  ")
		if err != nil {
			logStatus("task orphan-flip %s: %v", e.Name(), err)
		} else {
			tmp := path + ".tmp"
			if err := os.WriteFile(tmp, nb, 0o644); err != nil {
				logStatus("task orphan-flip %s: %v", e.Name(), err)
			} else if err := os.Rename(tmp, path); err != nil {
				logStatus("task orphan-flip %s: %v", e.Name(), err)
			}
		}
		orphans = append(orphans, tf)
	}
	return orphans
}

// adoptOrphans inserts prior-lifetime tasks as o1, o2, … entries so collect
// and the piggyback line report them: orphan-flipped losses stay orphaned,
// timeout tasks keep their state and phase. Claiming persists to their
// original run-id file.
func (r *taskRegistry) adoptOrphans(files []taskFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tf := range files {
		id := fmt.Sprintf("o%d", len(r.order)+1) // shared numbering with adoptRunning
		t := &bgTask{
			ID: id, RunID: tf.RunID,
			Spec: taskSpec{Project: tf.Project, ProjectID: tf.ProjectID, Thread: tf.Thread,
				CLI: tf.CLI, Model: tf.Model, Risk: tf.Risk, Signals: tf.Signals, Background: tf.Background},
			State: tf.State, Created: tf.Created, Started: tf.Started,
			Finished: tf.Finished, Err: tf.Err, Result: tf.Result,
			TimeoutPhase: tf.TimeoutPhase, TimeoutSawOutput: tf.TimeoutSawOutput,
			PID: tf.PID, Output: tf.Output, Stderr: tf.Stderr,
		}
		r.tasks[id] = t
		r.order = append(r.order, id)
	}
}

// adoptRunning inserts one prior-lifetime detached task as a RUNNING o<n>
// entry and starts its adopt-watch run fn immediately — the subprocess is
// already consuming its resources, so it bypasses queueing and the cap. The
// run fn (built by the caller with the manager machinery) watches the pid +
// output file to a terminal state; a dead pid resolves instantly to the
// recovered result or a died-without-result error.
func (r *taskRegistry) adoptRunning(tf taskFile, run func(context.Context, string) (map[string]any, error)) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := fmt.Sprintf("o%d", len(r.order)+1) // shared numbering with adoptOrphans
	t := &bgTask{
		ID: id, RunID: tf.RunID,
		Spec: taskSpec{Project: tf.Project, ProjectID: tf.ProjectID, Thread: tf.Thread,
			CLI: tf.CLI, Model: tf.Model, Risk: tf.Risk, Signals: tf.Signals, Background: tf.Background},
		State: taskRunning, Created: tf.Created, Started: tf.Started,
		PID: tf.PID, Output: tf.Output, Stderr: tf.Stderr,
		run: run,
	}
	r.tasks[id] = t
	r.order = append(r.order, id)
	logStatus("task %s re-adopted from a previous session (%s, thread %s, pid %d)", id, tf.CLI, tf.Thread, tf.PID)
	go r.execute(t)
	return id
}

// setPID persists a freshly-spawned detached subprocess's pid — the adoption
// seed a later lifetime needs.
func (r *taskRegistry) setPID(id string, pid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tasks[id]; ok {
		t.PID = pid
		r.persistLocked(t)
	}
}

// detachIO builds the detached-IO wiring for one task: stream files named by
// the task's run id in the state dir, and a pid hook persisting the adoption
// seed. Nil when persistence is disabled (unit tests) — the dispatch then
// runs attached, exactly as before detachment existed.
func (r *taskRegistry) detachIO(id string) *agent.DetachedIO {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok || r.dir == "" {
		return nil
	}
	t.Output = filepath.Join(r.dir, t.RunID+".out.jsonl")
	t.Stderr = filepath.Join(r.dir, t.RunID+".err.log")
	r.persistLocked(t)
	return &agent.DetachedIO{
		OutputPath: t.Output,
		ErrPath:    t.Stderr,
		OnStart:    func(pid int) { r.setPID(id, pid) },
	}
}

// setKey adds a sibling string field to JSON object-shaped results. Structs
// are converted through JSON so their public wire shape stays unchanged;
// arrays, scalars, nil, and values that cannot be marshaled pass through.
func setKey(res any, key, value string) any {
	if m, ok := res.(map[string]any); ok && m != nil {
		m[key] = value
		return m
	}
	raw, err := json.Marshal(res)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		return res
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return res
	}
	m[key] = value
	return m
}

// withBackgroundStatus is the piggyback decoration point (spec §Piggyback):
// every object-shaped tool result carries routine live status under "bg" and
// unclaimed completions under the distinct "background_done" key. The name
// avoids colliding with pipeline_run's existing boolean "done" result. Bare-
// array and scalar results cannot carry sibling keys; errors pass through.
func withBackgroundStatus(tools []mcpserver.Tool, reg *taskRegistry) []mcpserver.Tool {
	out := make([]mcpserver.Tool, len(tools))
	for i, tl := range tools {
		inner := tl.Handler
		tl.Handler = func(ctx context.Context, raw json.RawMessage) (any, error) {
			res, err := inner(ctx, raw)
			if err != nil {
				return res, err
			}
			if line := reg.liveStatusLine(); line != "" {
				res = setKey(res, "bg", line)
			}
			if line := reg.doneStatusLine(); line != "" {
				res = setKey(res, "background_done", line)
			}
			return res, nil
		}
		out[i] = tl
	}
	return out
}
