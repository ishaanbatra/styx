// Package chat implements the styx chat engine (Architecture A of the
// 2026-07-24 chat CLI design): the user talks to styx, and styx drives ONE
// persistent host session — claude or codex — underneath via short-lived
// headless resume turns. The host never changes unless explicitly commanded;
// processes are ephemeral and the host CLI's own transcript on disk is the
// conversation. This is a library package: the `styx chat` TUI and the
// planned desktop GUI are both frontends over it.
package chat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
)

// Options configures a conversation. Model is pinned for the conversation's
// lifetime: every resume must carry identical settings so the host's
// prompt-cache prefix stays stable (the verified token-cost parity of
// Architecture A depends on it).
type Options struct {
	WorkDir    string
	Store      *agent.ThreadStore // the owning project's thread store
	ThreadName string             // "" = "chat"
	Host       string             // host for a NEW conversation ("claude" | "codex"; "" = "claude"); an existing thread's host wins
	Model      string             // "" = the host CLI's own default
	Timeout    time.Duration      // per-turn wall-clock backstop; 0 = none
	Stall      time.Duration      // per-turn no-output kill; 0 = disabled
	// AdapterFor overrides adapter construction for tests; nil = the
	// production adapter for each host.
	AdapterFor func(host string) agent.Adapter
	HandoffPct float64 // context fill that triggers handoff; 0 = DefaultHandoffPct
	// HostInfo senses the live session's real context fill from the host
	// CLI's on-disk records; nil = agent.HostSessionFor (tests stub it).
	HostInfo func(cli, workdir, sessionID string) (agent.HostSession, bool)
	// Summarize renders a codex handoff summary over the rollout transcript
	// with a local model (ollama); nil = fall back to one appended
	// summarization turn.
	Summarize func(ctx context.Context, text string) (string, error)
	// CodexSessionsDir overrides the rollout location for tests; "" =
	// ~/.codex/sessions.
	CodexSessionsDir string
	// SettingsPath is the claude permission profile passed as --settings on
	// every claude turn (see permissions.go). "" runs without a profile —
	// every un-preapproved tool call is denied.
	SettingsPath string
}

// Conversation is one chat: a host-sticky thread resumed turn by turn. Turns
// are serialized per Conversation (mu) — one session has exactly one owner,
// and two processes appending turns to the same host session would interleave
// its transcript.
type Conversation struct {
	mu       sync.Mutex
	opts     Options
	adapter  agent.Adapter
	thread   *agent.Thread
	writable bool // codex sandbox widened via GrantWrites; session-scoped
}

// New opens (or starts) the named conversation. Host stickiness: when the
// thread already exists, its recorded CLI wins over Options.Host — routing
// and budget signals never move a conversation between hosts; only an
// explicit switch (which starts a fresh thread) does.
func New(opts Options) (*Conversation, error) {
	if opts.Store == nil {
		return nil, errors.New("chat: Options.Store is required")
	}
	if opts.ThreadName == "" {
		opts.ThreadName = "chat"
	}
	if opts.Host == "" {
		opts.Host = "claude"
	}
	if err := validHost(opts.Host); err != nil {
		return nil, err
	}
	th := opts.Store.Get(opts.ThreadName, opts.Host)
	c := &Conversation{opts: opts, thread: th}
	host := c.Host()
	if err := validHost(host); err != nil {
		return nil, fmt.Errorf("existing thread %q: %w", opts.ThreadName, err)
	}
	c.adapter = c.adapterFor(host)
	return c, nil
}

// adapterFor builds the adapter driving one host (Options.AdapterFor in
// tests, the production adapters otherwise). Callers validate host first.
func (c *Conversation) adapterFor(host string) agent.Adapter {
	if c.opts.AdapterFor != nil {
		return c.opts.AdapterFor(host)
	}
	if host == "codex" {
		return agent.NewCodexAdapter()
	}
	return agent.NewClaudeAdapter()
}

func validHost(host string) error {
	if host != "claude" && host != "codex" {
		return fmt.Errorf("chat: unsupported host %q (claude or codex)", host)
	}
	return nil
}

// Host is the CLI actually driving this conversation (the thread's record).
func (c *Conversation) Host() string {
	return c.thread.Snapshot().CLI
}

// SessionID is the live host session id ("" before the first turn).
func (c *Conversation) SessionID() string {
	return c.thread.Snapshot().SessionID
}

// Turn runs one headless resume turn: a short-lived host invocation that
// appends to the host's own transcript and exits. Events stream to onEvent
// (may be nil). The thread store is saved after every turn — a crash never
// loses the session id — and a save failure is returned alongside the
// result, whose text is still valid.
//
// Chat turns never pre-grant permissions: claude runs WITHOUT
// --dangerously-skip-permissions (un-preapproved tool calls are denied and
// surfaced in TurnResult.Denials), and codex keeps its default read-only
// sandbox. Permission mediation (per-conversation --settings profile)
// upgrades this; until then safe-by-default.
func (c *Conversation) Turn(ctx context.Context, msg string, onEvent func(agent.Event)) (agent.TurnResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	msg = c.seedMessage(msg)
	run := &agent.Runner{
		Adapter:           c.adapter,
		Thread:            c.thread,
		WorkDir:           c.opts.WorkDir,
		Timeout:           c.opts.Timeout,
		StallTimeout:      c.opts.Stall,
		FirstEventTimeout: agent.DefaultFirstEventTimeout,
		OnEvent:           onEvent,
	}
	// readOnly=false widens ONLY the codex sandbox (workspace-write); on
	// claude it would mean --dangerously-skip-permissions, which chat never
	// passes — claude grants flow through the --settings profile instead.
	readOnly := !(c.Host() == "codex" && c.writable)
	res, err := run.Send(ctx, msg, c.opts.Model, c.turnArgs(), readOnly)
	if serr := c.opts.Store.Save(); serr != nil && err == nil {
		err = fmt.Errorf("save chat thread: %w", serr)
	}
	return res, err
}

// seedMessage prepends the stored handoff summary when this turn starts a
// fresh session after a handoff — the new session inherits the retired
// one's state without a visible extra turn.
func (c *Conversation) seedMessage(msg string) string {
	st := c.thread.Snapshot()
	if st.SessionID != "" || st.LastDistillation == "" {
		return msg
	}
	seed := "Handoff from the previous session of this conversation:\n" + st.LastDistillation
	if c.opts.WorkDir != "" {
		seed += "\n\nWorking directory: " + c.opts.WorkDir
	}
	return seed + "\n\n" + msg
}

// turnArgs are the pinned per-turn extra flags. Codex always gets
// --skip-git-repo-check: chat runs wherever the user is, repo or not
// (verified: codex exec hard-fails outside a git repo without it). Claude
// gets the permission profile via --settings — same flag and path every
// turn, keeping the invocation (and prompt-cache prefix) stable while the
// file's contents carry the grants.
func (c *Conversation) turnArgs() []string {
	if c.Host() == "codex" {
		return []string{"--skip-git-repo-check"}
	}
	if c.opts.SettingsPath != "" {
		return []string{"--settings", c.opts.SettingsPath}
	}
	return nil
}
