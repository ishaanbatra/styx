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

func fakeBin(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../testdata/fakeagent")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeAdapterFor builds fakeagent-backed adapters per host, so a switched
// conversation keeps working against the fixture.
func fakeAdapterFor(t *testing.T) func(host string) agent.Adapter {
	t.Helper()
	bin := fakeBin(t)
	return func(host string) agent.Adapter {
		if host == "codex" {
			return &agent.CodexAdapter{BinPath: bin}
		}
		return &agent.ClaudeAdapter{BinPath: bin}
	}
}

func testStore(t *testing.T) *agent.ThreadStore {
	t.Helper()
	ts, err := agent.LoadThreadsFrom(filepath.Join(t.TempDir(), "threads.json"))
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func newTestConv(t *testing.T, opts Options) *Conversation {
	t.Helper()
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestNewValidatesOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("want error for missing store")
	}
	if _, err := New(Options{Store: testStore(t), Host: "gemini"}); err == nil {
		t.Error("want error for unsupported host")
	}
}

func TestHostStickiness(t *testing.T) {
	store := testStore(t)
	store.Get("chat", "codex") // an earlier conversation ran on codex

	c := newTestConv(t, Options{Store: store, Host: "claude",
		AdapterFor: fakeAdapterFor(t)})
	if c.Host() != "codex" {
		t.Errorf("Host() = %q, want the existing thread's codex", c.Host())
	}
}

func TestTurnClaudeStreamsAndPersists(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sid-chat-1")
	t.Setenv("FAKEAGENT_TEXT", "hello from claude")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	storePath := filepath.Join(t.TempDir(), "threads.json")
	store, err := agent.LoadThreadsFrom(storePath)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestConv(t, Options{Store: store, Host: "claude",
		AdapterFor: fakeAdapterFor(t), Timeout: 10 * time.Second})

	var events []agent.Event
	res, err := c.Turn(context.Background(), "hi", func(e agent.Event) { events = append(events, e) })
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if res.Text != "hello from claude" {
		t.Errorf("Text = %q", res.Text)
	}
	if len(events) == 0 {
		t.Error("no events streamed")
	}
	if c.SessionID() != "sid-chat-1" {
		t.Errorf("SessionID = %q", c.SessionID())
	}

	// Chat turns must never pre-grant permissions.
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "--dangerously-skip-permissions") {
		t.Errorf("claude chat turn pre-granted permissions: %s", args)
	}

	// The session id must be on disk (crash-safe), and a reopened
	// conversation must resume it.
	reloaded, err := agent.LoadThreadsFrom(storePath)
	if err != nil {
		t.Fatal(err)
	}
	c2 := newTestConv(t, Options{Store: reloaded, AdapterFor: fakeAdapterFor(t),
		Timeout: 10 * time.Second})
	if c2.SessionID() != "sid-chat-1" {
		t.Errorf("reloaded SessionID = %q", c2.SessionID())
	}
	if _, err := c2.Turn(context.Background(), "again", nil); err != nil {
		t.Fatalf("second Turn: %v", err)
	}
	args, err = os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "--resume sid-chat-1") {
		t.Errorf("second turn did not resume: %s", args)
	}
}

func TestTurnCodexSkipsGitRepoCheck(t *testing.T) {
	t.Setenv("FAKEAGENT_PROTO", "codex")
	t.Setenv("FAKEAGENT_SESSION", "tid-1")
	t.Setenv("FAKEAGENT_TEXT", "hello from codex")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	c := newTestConv(t, Options{Store: testStore(t), Host: "codex",
		AdapterFor: fakeAdapterFor(t), Timeout: 10 * time.Second})
	res, err := c.Turn(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if res.Text != "hello from codex" {
		t.Errorf("Text = %q", res.Text)
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(args)
	if !strings.Contains(got, "--skip-git-repo-check") {
		t.Errorf("codex chat turn missing --skip-git-repo-check: %s", got)
	}
	if strings.Contains(got, "--sandbox") {
		t.Errorf("codex chat turn widened its sandbox: %s", got)
	}
}

func TestTurnSurfacesDenials(t *testing.T) {
	t.Setenv("FAKEAGENT_DENY_TOOL", "Bash")

	c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
		AdapterFor: fakeAdapterFor(t), Timeout: 10 * time.Second})
	res, err := c.Turn(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if len(res.Denials) != 1 || res.Denials[0].Tool != "Bash" || res.Denials[0].Target != "denied-cmd" {
		t.Errorf("Denials = %v, want one Bash denied-cmd entry", res.Denials)
	}
}
