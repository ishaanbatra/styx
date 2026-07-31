package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ishaanbatra/styx/internal/activity"
	"github.com/ishaanbatra/styx/internal/budget"
	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/memory"
)

// distillPrompt asks a thread for a structured handoff before restart.
const distillPrompt = `Summarize the state of this work as a structured handoff for a fresh session: decisions made, files touched, work in flight, and dead ends to avoid. Short bullet lists; be dense.`

// DispatchSpec is one routed message to an agent thread.
type DispatchSpec struct {
	Thread     string // thread name; "" defaults to the CLI name
	CLI        string // claude | codex | agy
	Model      string // resolved model id (tier mapping already applied)
	Message    string
	Extra      []string      // extra CLI options from the brain (e.g. --add-dir)
	ExtraRoots []string      // absolute repo roots attached via --add-dir (cross-repo dispatch)
	ReadOnly   bool          // true for read-class work; adapters should avoid pre-granted writes
	Timeout    time.Duration // per-dispatch wall-clock backstop override; 0 = manager default
	Stall      time.Duration // per-dispatch stall override; >0 = limit, <0 = disable, 0 = manager default
	Detach     *DetachedIO   // non-nil: run detached (survives this process); see DetachedRunner
}

// DetachedIO routes a dispatch through the DetachedRunner: the subprocess
// writes its stream to OutputPath, persists its pid via OnStart, and
// outlives whichever styx process spawned it. AdoptPID (>0) switches the
// dispatch into watch-only adoption of a prior lifetime's turn.
type DetachedIO struct {
	OutputPath   string
	ErrPath      string
	OnStart      func(pid int)
	AdoptPID     int
	AdoptStarted time.Time
}

// CLILimits are one CLI's turn limits: a wall-clock backstop and, for
// streaming CLIs, a no-output stall kill (see Runner for semantics).
type CLILimits struct {
	Timeout time.Duration // wall-clock backstop; 0 = fall back to Manager.Timeout
	Stall   time.Duration // no-output kill; 0 = disabled
}

// Manager owns a project's agent threads: lazy start, context metering,
// distill-and-restart, crash recovery, budget recording, interactive handoff.
type Manager struct {
	Project      config.Project
	ProjectID    string // stable id of the bound project; tags budget events
	RunID        string // session run-id; tags budget events
	Threads      *ThreadStore
	Adapters     map[string]Adapter
	Budget       *budget.Tracker                                          // nil ok (tests)
	Mem          *memory.Store                                            // nil ok; distillations land here
	Emb          memory.Embedder                                          // nil ok
	Summarize    func(ctx context.Context, text string) (string, error)   // cheap local summarizer
	ThresholdPct float64                                                  // distill when context exceeds this percent of window
	DistillModel string                                                   // model for distill turns (haiku tier)
	Timeout      time.Duration                                            // wall-clock backstop for CLIs without a Limits entry
	Limits       map[string]CLILimits                                     // per-CLI turn limits; nil ok
	FirstEvent   time.Duration                                            // hung-spawn watchdog for streaming CLIs; 0 = disabled
	OnCompact    func(threadName string)                                  // REPL shows "thread compacted"; may be nil
	Logf         func(format string, args ...any)                         // non-fatal bookkeeping errors; nil ok
	Board        *activity.Board                                          // liveness board for /watch + heartbeat; nil ok
	HostInfo     func(cli, workdir, sessionID string) (HostSession, bool) // host-session sensor (HostSessionFor); nil disables

	wtMu       sync.Mutex // guards the lazy git-layout detection below
	wtResolved bool       // a definitive answer is cached (probe failures retry)
	wtRoots    []string   // extra --add-dir roots for edit-risk codex dispatches
}

// limitsFor resolves one CLI's turn limits, falling back to the legacy
// single Timeout for CLIs without an entry.
func (m *Manager) limitsFor(cli string) CLILimits {
	l := m.Limits[cli]
	if l.Timeout <= 0 {
		l.Timeout = m.Timeout
	}
	return l
}

// distillModelFor keeps the claude-tier distill model out of other CLIs'
// argv: tier names like "haiku" only resolve on the claude CLI, so codex/agy
// threads distill on their CLI's own default model instead.
func (m *Manager) distillModelFor(cli string) string {
	if cli == "claude" {
		return m.DistillModel
	}
	return ""
}

// BoardLabel namespaces an activity-board key by project so two projects each
// running a like-named thread (e.g. both "codex") never collide on the single
// board a conductor server or REPL session shares across every bound project.
// Format: "<projectID>/<thread>"; renderers strip the "<projectID>/" prefix for
// display (see internal/activity.Render).
func BoardLabel(projectID, thread string) string {
	return projectID + "/" + thread
}

// Dispatch sends one message to a thread, lazily creating it, and handles
// the full lifecycle: seeding, crash recovery, real-usage budget recording,
// and distill-and-restart at the context threshold.
func (m *Manager) Dispatch(ctx context.Context, spec DispatchSpec, onEvent func(Event)) (TurnResult, error) {
	start := time.Now()
	ad, ok := m.Adapters[spec.CLI]
	if !ok {
		return TurnResult{}, fmt.Errorf("no adapter for CLI %q", spec.CLI)
	}
	name := spec.Thread
	if name == "" {
		name = spec.CLI
	}
	label := BoardLabel(m.ProjectID, name)
	th := m.Threads.Get(name, spec.CLI)
	limits := m.limitsFor(spec.CLI)
	if spec.Timeout > 0 {
		limits.Timeout = spec.Timeout
	}
	if spec.Stall > 0 {
		limits.Stall = spec.Stall
	} else if spec.Stall < 0 {
		// This dispatch is legitimately silent mid-run: stall detection off.
		// The spawn watchdog stays armed (healthy CLIs emit their init event
		// immediately regardless of how silent the work is) and the wall
		// clock still backstops it.
		limits.Stall = 0
	}
	var run interface {
		Send(ctx context.Context, msg, model string, extra []string, readOnly bool) (TurnResult, error)
	}
	adopting := false
	if spec.Detach != nil {
		adopting = spec.Detach.AdoptPID > 0
		run = &DetachedRunner{Adapter: ad, Thread: th, WorkDir: m.Project.Path,
			Timeout: limits.Timeout, StallTimeout: limits.Stall, FirstEventTimeout: m.FirstEvent,
			OnEvent: onEvent, Board: m.Board, Label: label,
			OutputPath: spec.Detach.OutputPath, ErrPath: spec.Detach.ErrPath,
			OnStart:  spec.Detach.OnStart,
			AdoptPID: spec.Detach.AdoptPID, AdoptStarted: spec.Detach.AdoptStarted}
	} else {
		run = &Runner{Adapter: ad, Thread: th, WorkDir: m.Project.Path,
			Timeout: limits.Timeout, StallTimeout: limits.Stall, FirstEventTimeout: m.FirstEvent,
			OnEvent: onEvent, Board: m.Board, Label: label}
	}

	extra := append(append([]string{}, spec.Extra...), addDirArgs(spec.ExtraRoots)...)
	if spec.CLI == "codex" && !spec.ReadOnly {
		// Sandbox pre-flight: a linked-worktree (or submodule) project's real
		// git dir lives outside codex's workspace-write scope — grant it or
		// the agent's commits silently fail.
		extra = append(extra, addDirArgs(m.codexSandboxRoots())...)
	}
	msg := m.seedMessage(th, ad, spec.Message)
	th.mu.Lock()
	sidBefore := th.SessionID
	th.mu.Unlock()
	res, err := run.Send(ctx, msg, spec.Model, extra, spec.ReadOnly)
	if err != nil {
		if te, ok := AsTimeout(err); ok {
			// Timeouts never silently re-run the task: a stall/deadline kill
			// leaves real work behind and the session intact — the next
			// dispatch to this thread resumes it. A hung spawn is one free
			// retry, but only with evidence that nothing ran: no output seen
			// before the kill and no session established (output flushed
			// during the kill grace can land a session id after the watchdog
			// fires — re-running would resume the killed session and
			// re-deliver the same message).
			th.mu.Lock()
			sidNow := th.SessionID
			th.mu.Unlock()
			if !adopting && te.Phase == TimeoutSpawn && !te.SawOutput && sidNow == sidBefore {
				res, err = run.Send(ctx, msg, spec.Model, extra, spec.ReadOnly)
			}
		} else if ctx.Err() == nil && !adopting && !errors.Is(err, ErrWatchDetached) {
			// Caller cancellation (user interrupt, server shutdown) is not a
			// crash: the session is intact and resumable — recovery would
			// clear it and re-run on a dead context.
			th.mu.Lock()
			sid := th.SessionID
			th.mu.Unlock()
			if sid != "" && ad.SupportsResume() {
				// Crash recovery: the CLI's session may be gone. Roll back to the last
				// checkpoint and rebuild from distillation + rolling summary.
				th.mu.Lock()
				th.SessionID = ""
				th.mu.Unlock()
				msg = m.seedMessage(th, ad, spec.Message)
				res, err = run.Send(ctx, msg, spec.Model, extra, spec.ReadOnly)
			}
		}
	}
	if errors.Is(err, ErrWatchDetached) {
		// The turn is still running — only this watch died. No budget event,
		// no board Done (the entry stays live for the mirror), no save churn:
		// the lifetime that observes the real end does the bookkeeping.
		return TurnResult{}, err
	}
	if err == nil {
		m.senseHost(spec.CLI, th, &res)
	}
	m.record(ctx, spec, res, err)
	if m.Board != nil {
		m.Board.Done(label, time.Since(start), outcomeFor(err))
	}
	if err != nil {
		_ = m.Threads.Save()
		return TurnResult{}, err
	}
	if !ad.SupportsResume() {
		m.updateRollingSummary(ctx, th, spec.Message, res.Text)
	}
	m.maybeDistill(ctx, th, ad)
	if err := m.Threads.Save(); err != nil {
		return res, fmt.Errorf("save threads: %w", err)
	}
	return res, nil
}

// senseHost adopts the host CLI's own session record after a successful
// turn: the model it actually used (backfilling results whose dispatch named
// none) and the real context size/window, replacing styx's drift-prone
// per-turn token sums — the fix for thread_status percentages that once read
// >2000%. Best-effort: no sensor or no record leaves the meter's values.
func (m *Manager) senseHost(cli string, th *Thread, res *TurnResult) {
	if m.HostInfo == nil {
		return
	}
	th.mu.Lock()
	sid := th.SessionID
	th.mu.Unlock()
	hs, ok := m.HostInfo(cli, m.Project.Path, sid)
	if !ok {
		return
	}
	if res.Model == "" {
		res.Model = hs.Model
	}
	th.mu.Lock()
	if hs.ContextTokens > 0 {
		th.ContextTokens = hs.ContextTokens
	}
	if hs.ContextWindow > 0 {
		th.ContextWindow = hs.ContextWindow
	}
	th.mu.Unlock()
}

// outcomeFor maps a dispatch error to the board's terminal outcome so watch
// renders failures and timeouts distinctly from real completions.
func outcomeFor(err error) string {
	switch {
	case err == nil:
		return activity.OutcomeOK
	default:
		if _, ok := AsTimeout(err); ok {
			return activity.OutcomeTimeout
		}
		return activity.OutcomeError
	}
}

// seedMessage prepares the outbound message according to the thread's state:
// fresh threads get a role line, restarted threads get the last distillation,
// non-resume threads get the rolling summary.
func (m *Manager) seedMessage(th *Thread, ad Adapter, msg string) string {
	th.mu.Lock()
	defer th.mu.Unlock()
	if ad.SupportsResume() {
		if th.SessionID != "" {
			return msg
		}
		var parts []string
		if th.LastDistillation != "" {
			parts = append(parts, "Handoff from the previous session of this thread:\n"+th.LastDistillation)
		} else if th.Summary != "" {
			// One-time transition: threads created while this CLI was
			// summary-based (pre-native-resume codex) seed from that summary.
			parts = append(parts, "Context from earlier in this conversation:\n"+th.Summary)
		} else if th.Turns == 0 {
			parts = append(parts, fmt.Sprintf(
				"You are the long-running %q agent thread of styx for project %s. Project context auto-loads from .claude/context.md when present.",
				th.Name, m.Project.Name))
		}
		parts = append(parts, msg)
		return strings.Join(parts, "\n\n")
	}
	if th.Summary == "" {
		return msg
	}
	return "Context from earlier in this conversation:\n" + th.Summary + "\n\nUser: " + msg
}

// record logs real token usage (from stream-json events) to the budget DB,
// replacing len/4 estimates for cloud channels.
func (m *Manager) record(ctx context.Context, spec DispatchSpec, res TurnResult, sendErr error) {
	if m.Budget == nil {
		return
	}
	kind := ""
	if sendErr != nil {
		kind = "other"
		if _, ok := AsTimeout(sendErr); ok {
			kind = "timeout"
		}
	}
	model := spec.Model
	if model == "" {
		model = res.Model // host-sensed actual model (senseHost); "" if unsensed
	}
	if err := m.Budget.Record(ctx, budget.Event{
		Channel:   spec.CLI,
		Verb:      "thread",
		Model:     model,
		TokensIn:  res.InputTokens,
		TokensOut: res.OutputTokens,
		Success:   sendErr == nil,
		ErrorKind: kind,
		Project:   m.ProjectID,
		RunID:     m.RunID,
	}); err != nil {
		if m.Logf != nil {
			m.Logf("record thread usage (%s) failed: %v", spec.CLI, err)
		}
	}
}

// maybeDistill restarts a resume-capable thread when its context crosses the
// threshold: ask the session itself for a handoff (cheap tier), save it to
// memory, and clear the session so the next turn seeds fresh.
func (m *Manager) maybeDistill(ctx context.Context, th *Thread, ad Adapter) {
	th.mu.Lock()
	sid := th.SessionID
	ctxTokens := th.ContextTokens
	win := th.ContextWindow // host-sensed; more honest than the adapter's guess
	th.mu.Unlock()
	if win <= 0 {
		win = ad.ContextWindow()
	}
	if !ad.SupportsResume() || sid == "" || win <= 0 || m.ThresholdPct <= 0 {
		return
	}
	pct := float64(ctxTokens) / float64(win) * 100
	if pct < m.ThresholdPct {
		return
	}
	lim := m.limitsFor(th.CLI)
	run := &Runner{Adapter: ad, Thread: th, WorkDir: m.Project.Path,
		Timeout: lim.Timeout, StallTimeout: lim.Stall, FirstEventTimeout: m.FirstEvent}
	res, err := run.Send(ctx, distillPrompt, m.distillModelFor(th.CLI), nil, false)
	if err != nil || res.Text == "" {
		return // best-effort; the next turn will retry
	}
	th.mu.Lock()
	th.LastDistillation = res.Text
	th.SessionID = ""
	th.ContextTokens = 0
	th.mu.Unlock()
	if m.OnCompact != nil {
		m.OnCompact(th.Name)
	}
	m.saveMemory(ctx, memory.KindDistillation, res.Text, "thread/"+th.Name)
}

// updateRollingSummary maintains styx-side continuity for non-resume CLIs.
func (m *Manager) updateRollingSummary(ctx context.Context, th *Thread, userMsg, reply string) {
	if m.Summarize == nil {
		return
	}
	th.mu.Lock()
	convo := th.Summary + "\nUser: " + userMsg + "\nAgent: " + reply
	th.mu.Unlock()
	if sum, err := m.Summarize(ctx, convo); err == nil && sum != "" {
		th.mu.Lock()
		th.Summary = sum
		th.mu.Unlock()
	}
}

// saveMemory embeds and stores text; failures are non-fatal (memory is an
// enhancement, never a blocker).
func (m *Manager) saveMemory(ctx context.Context, kind memory.Kind, text, source string) {
	if m.Mem == nil || m.Emb == nil {
		return
	}
	vec, err := m.Emb.Embed(ctx, text)
	if err != nil {
		return
	}
	_, _ = m.Mem.Add(ctx, memory.Item{
		Kind: kind, Text: text, Source: source,
		Project: m.Project.Name, Scope: "thread", Confidence: 0.8, Embedding: vec,
	})
}

// addDirArgs renders extra repo roots as repeated --add-dir <root> flags.
// All three agent CLIs (claude, codex, agy) accept --add-dir.
func addDirArgs(roots []string) []string {
	var out []string
	for _, r := range roots {
		if r != "" {
			out = append(out, "--add-dir", r)
		}
	}
	return out
}

// StatusLines renders one line per thread for the brain and /status. Takes
// a field snapshot under lock (m.Threads.mu for the map, th.mu per thread)
// before formatting, since a background dispatch can be mutating the same
// *Thread on another goroutine concurrently (piggyback status, B1).
func (m *Manager) StatusLines() []string {
	type row struct {
		cli   string
		turns int
		ctx   int
		win   int // host-sensed window; 0 = use the adapter's
	}
	m.Threads.mu.Lock()
	names := make([]string, 0, len(m.Threads.Threads))
	for n := range m.Threads.Threads {
		names = append(names, n)
	}
	sort.Strings(names)
	rows := make(map[string]row, len(names))
	for _, n := range names {
		th := m.Threads.Threads[n]
		th.mu.Lock()
		rows[n] = row{cli: th.CLI, turns: th.Turns, ctx: th.ContextTokens, win: th.ContextWindow}
		th.mu.Unlock()
	}
	m.Threads.mu.Unlock()

	out := []string{}
	for _, n := range names {
		r := rows[n]
		win := 200000
		if ad, ok := m.Adapters[r.cli]; ok && ad.ContextWindow() > 0 {
			win = ad.ContextWindow()
		}
		if r.win > 0 {
			win = r.win // the host's own number beats the adapter's guess
		}
		pct := float64(r.ctx) / float64(win) * 100
		out = append(out, fmt.Sprintf("%s (%s): %d turns, context %.0f%%", n, r.cli, r.turns, pct))
	}
	return out
}

// Handoff opens interactive claude on the thread's session (zoom-in), then
// ingests a summary back into the thread and memory on exit.
//
// Note: claude's interactive --resume forks the session, so the post-handoff
// summary turn sees the pre-handoff context; the ingest is best-effort.
func (m *Manager) Handoff(ctx context.Context, threadName string) error {
	m.Threads.mu.Lock()
	th, ok := m.Threads.Threads[threadName]
	m.Threads.mu.Unlock()
	if !ok {
		return fmt.Errorf("handoff requires an existing claude thread (got %q)", threadName)
	}
	th.mu.Lock()
	cli := th.CLI
	sid := th.SessionID
	th.mu.Unlock()
	if cli != "claude" {
		return fmt.Errorf("handoff requires an existing claude thread (got %q)", threadName)
	}
	ad := m.Adapters["claude"]
	args := []string{}
	if sid != "" {
		args = append(args, "--resume", sid)
	}
	cmd := exec.CommandContext(ctx, ad.Bin(), args...)
	cmd.Dir = m.Project.Path
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("interactive claude: %w", err)
	}
	lim := m.limitsFor("claude")
	run := &Runner{Adapter: ad, Thread: th, WorkDir: m.Project.Path,
		Timeout: lim.Timeout, StallTimeout: lim.Stall, FirstEventTimeout: m.FirstEvent}
	res, err := run.Send(ctx,
		"An interactive working session on this thread just ended. Summarize what was likely accomplished and what follow-ups remain, based on this conversation so far.",
		m.DistillModel, nil, false)
	if err == nil && res.Text != "" {
		th.mu.Lock()
		th.Summary = res.Text
		th.mu.Unlock()
		m.saveMemory(ctx, memory.KindDistillation, res.Text, "handoff/"+threadName)
	}
	return m.Threads.Save()
}
