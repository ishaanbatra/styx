package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
)

// hotSession fakes a host record reporting the given fill percentage of a
// 200k window.
func hotSession(pct float64) func(cli, workdir, sid string) (agent.HostSession, bool) {
	return func(cli, workdir, sid string) (agent.HostSession, bool) {
		return agent.HostSession{ContextTokens: int(pct / 100 * 200000), ContextWindow: 200000}, true
	}
}

func TestNeedsHandoff(t *testing.T) {
	tests := []struct {
		name      string
		fillPct   float64
		threshold float64 // 0 = default 80
		want      bool
	}{
		{"below default threshold", 79, 0, false},
		{"at default threshold", 80, 0, true},
		{"custom threshold honored", 60, 55, true},
		{"custom threshold not crossed", 50, 55, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FAKEAGENT_SESSION", "sid-h")
			c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
				AdapterFor: fakeAdapterFor(t),
				HandoffPct: tt.threshold, HostInfo: hotSession(tt.fillPct),
				Timeout: 10 * time.Second})
			if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
				t.Fatalf("Turn: %v", err)
			}
			if _, got := c.NeedsHandoff(); got != tt.want {
				t.Errorf("NeedsHandoff = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestHandoffClaudeContinuity is the acceptance flow from the brief: a
// conversation crosses a fake threshold, hands off, and the next turn runs
// on a fresh session seeded with the extracted summary.
func TestHandoffClaudeContinuity(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sid-old")
	t.Setenv("FAKEAGENT_FORK_TEXT", "goal: ship chat; next: tests")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
		AdapterFor: fakeAdapterFor(t),
		HostInfo:   hotSession(90), Timeout: 10 * time.Second})
	if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	pct, need := c.NeedsHandoff()
	if !need || pct != 90 {
		t.Fatalf("NeedsHandoff = %v pct %v, want true 90", need, pct)
	}
	if err := c.Handoff(context.Background()); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if c.SessionID() != "" {
		t.Errorf("SessionID = %q, want cleared", c.SessionID())
	}

	// The extraction must have used the byte-safe fork, not resume-in-place.
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	forkLine := ""
	for _, l := range strings.Split(strings.TrimSpace(string(args)), "\n") {
		if strings.Contains(l, "--fork-session") {
			forkLine = l
		}
	}
	if forkLine == "" {
		t.Fatalf("no fork invocation logged: %s", args)
	}
	if !strings.Contains(forkLine, "--resume sid-old") || strings.Contains(forkLine, "stream-json") {
		t.Errorf("fork invocation = %q", forkLine)
	}

	// Next turn: fresh session, seeded with the summary.
	t.Setenv("FAKEAGENT_SESSION", "sid-new")
	if _, err := c.Turn(context.Background(), "continue", nil); err != nil {
		t.Fatalf("post-handoff Turn: %v", err)
	}
	if c.SessionID() != "sid-new" {
		t.Errorf("SessionID = %q, want sid-new", c.SessionID())
	}
	args, err = os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(args)
	if !strings.Contains(got, "Handoff from the previous session of this conversation:\ngoal: ship chat; next: tests") ||
		!strings.Contains(got, "continue") {
		t.Errorf("post-handoff turn not seeded: %q", got)
	}
	// Exactly one --resume across the whole flow: the fork extraction. The
	// first turn had no session and the post-handoff turn must start fresh.
	if n := strings.Count(got, "--resume"); n != 1 {
		t.Errorf("%d --resume invocations, want 1 (fork only): %q", n, got)
	}
}

func TestHandoffCodexLocalRender(t *testing.T) {
	t.Setenv("FAKEAGENT_PROTO", "codex")
	t.Setenv("FAKEAGENT_SESSION", "tid-hot")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	// Rollout fixture in the dated layout CodexRolloutMessages globs.
	sessions := t.TempDir()
	dayDir := filepath.Join(sessions, "2026", "07", "30")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rollout := `{"type":"event_msg","payload":{"type":"user_message","message":"build the thing"}}
{"type":"event_msg","payload":{"type":"agent_message","message":"built it"}}
{"type":"event_msg","payload":{"type":"token_count","message":""}}
`
	if err := os.WriteFile(filepath.Join(dayDir, "rollout-2026-07-30T10-00-00-tid-hot.jsonl"), []byte(rollout), 0o644); err != nil {
		t.Fatal(err)
	}

	var sawTranscript string
	c := newTestConv(t, Options{Store: testStore(t), Host: "codex",
		AdapterFor: fakeAdapterFor(t),
		HostInfo:   hotSession(85), CodexSessionsDir: sessions,
		Summarize: func(ctx context.Context, text string) (string, error) {
			sawTranscript = text
			return "codex summary", nil
		},
		Timeout: 10 * time.Second})
	if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	turnsBefore := countLines(t, argsLog)
	if err := c.Handoff(context.Background()); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if !strings.Contains(sawTranscript, "user: build the thing") ||
		!strings.Contains(sawTranscript, "assistant: built it") {
		t.Errorf("summarizer saw %q", sawTranscript)
	}
	// The local render must not have burned a codex turn.
	if got := countLines(t, argsLog); got != turnsBefore {
		t.Errorf("codex invocations grew %d -> %d during local-render handoff", turnsBefore, got)
	}
	if c.SessionID() != "" {
		t.Errorf("SessionID = %q, want cleared", c.SessionID())
	}
}

func TestHandoffCodexFallsBackToAppendedTurn(t *testing.T) {
	t.Setenv("FAKEAGENT_PROTO", "codex")
	t.Setenv("FAKEAGENT_SESSION", "tid-fb")
	t.Setenv("FAKEAGENT_TEXT", "appended summary")

	c := newTestConv(t, Options{Store: testStore(t), Host: "codex",
		AdapterFor: fakeAdapterFor(t),
		HostInfo:   hotSession(85), Timeout: 10 * time.Second}) // no Summarize
	if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if err := c.Handoff(context.Background()); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	st := c.thread.Snapshot()
	if st.LastDistillation != "appended summary" {
		t.Errorf("LastDistillation = %q", st.LastDistillation)
	}
}

// TestSwitchCarriesStateToNewHost: /switch extracts a summary from the old
// host and the first turn on the new host seeds from it.
func TestSwitchCarriesStateToNewHost(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sid-claude")
	t.Setenv("FAKEAGENT_FORK_TEXT", "carried state")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
		AdapterFor: fakeAdapterFor(t), Timeout: 10 * time.Second})
	if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if err := c.Switch(context.Background(), "claude"); err == nil {
		t.Error("want error switching to the current host")
	}
	if err := c.Switch(context.Background(), "codex"); err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if c.Host() != "codex" || c.SessionID() != "" {
		t.Errorf("post-switch host=%q sid=%q", c.Host(), c.SessionID())
	}

	t.Setenv("FAKEAGENT_PROTO", "codex")
	t.Setenv("FAKEAGENT_SESSION", "tid-new")
	if _, err := c.Turn(context.Background(), "keep going", nil); err != nil {
		t.Fatalf("post-switch Turn: %v", err)
	}
	if c.SessionID() != "tid-new" {
		t.Errorf("SessionID = %q, want tid-new", c.SessionID())
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "Handoff from the previous session of this conversation:\ncarried state") {
		t.Errorf("codex turn not seeded with the claude summary: %q", args)
	}
}

func TestHandoffWithoutSessionErrors(t *testing.T) {
	c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
		AdapterFor: fakeAdapterFor(t)})
	if err := c.Handoff(context.Background()); err == nil {
		t.Error("want error handing off with no live session")
	}
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
}
