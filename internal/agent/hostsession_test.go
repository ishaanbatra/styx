package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCodexHostSession: the codex rollout file for a session id yields the
// model the CLI actually used, the real context size, and the host-reported
// window — the ground truth behind model backfill and honest context
// percentages.
func TestCodexHostSession(t *testing.T) {
	dir := t.TempDir()
	day := filepath.Join(dir, "2026", "07", "30")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	rollout := `{"type":"session_meta","payload":{"session_id":"sess-cx","cwd":"/w"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1","model_context_window":258400}}
{"type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.6-sol","effort":"high"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":90000,"cached_input_tokens":80000,"output_tokens":9000},"last_token_usage":{"input_tokens":17143,"cached_input_tokens":13056,"output_tokens":635}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":120000,"cached_input_tokens":100000,"output_tokens":12000},"last_token_usage":{"input_tokens":21000,"cached_input_tokens":17000,"output_tokens":800}}}}
`
	path := filepath.Join(day, "rollout-2026-07-30T01-00-00-sess-cx.jsonl")
	if err := os.WriteFile(path, []byte(rollout), 0o644); err != nil {
		t.Fatal(err)
	}
	hs, ok := CodexHostSession(dir, "sess-cx")
	if !ok {
		t.Fatal("want session found")
	}
	if hs.Model != "gpt-5.6-sol" {
		t.Errorf("Model = %q, want gpt-5.6-sol", hs.Model)
	}
	// Context = the LAST turn's input (includes cached) + output — the
	// conversation as the model currently sees it, not cumulative totals.
	if hs.ContextTokens != 21800 {
		t.Errorf("ContextTokens = %d, want 21800", hs.ContextTokens)
	}
	if hs.ContextWindow != 258400 {
		t.Errorf("ContextWindow = %d, want 258400", hs.ContextWindow)
	}
	if _, ok := CodexHostSession(dir, "sess-missing"); ok {
		t.Error("unknown session id must report not-found")
	}
}

// TestManagerHostSessionBackfill: after a turn, the manager reads the host
// CLI's own session record — the actual model backfills an empty-model
// dispatch's result, and the thread's context meter adopts the host's real
// numbers so thread_status percentages reflect the window as the host
// measures it (the fix for the >2000% readings).
func TestManagerHostSessionBackfill(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sess-host")
	fx := newManagerFixture(t, 200000)
	fx.m.HostInfo = func(cli, workdir, sessionID string) (HostSession, bool) {
		if cli != "claude" || sessionID != "sess-host" {
			return HostSession{}, false
		}
		return HostSession{Model: "claude-fable-5", ContextTokens: 21800, ContextWindow: 258400}, true
	}
	res, err := fx.m.Dispatch(context.Background(), DispatchSpec{CLI: "claude", Message: "go"}, nil)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if res.Model != "claude-fable-5" {
		t.Errorf("res.Model = %q, want the host-recorded model backfilled", res.Model)
	}
	th := fx.m.Threads.Get("claude", "claude")
	if th.ContextTokens != 21800 {
		t.Errorf("ContextTokens = %d, want the host-measured 21800", th.ContextTokens)
	}
	lines := fx.m.StatusLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "context 8%") {
		t.Errorf("StatusLines = %v, want context 8%% (21800/258400 via the host window)", lines)
	}
}

// TestClaudeHostSession: the claude project transcript for a session id
// yields the model and the real context size from the last assistant
// message's usage (input + cache creation + cache reads + output).
func TestClaudeHostSession(t *testing.T) {
	dir := t.TempDir()
	workdir := "/Users/x/proj.go"
	projDir := filepath.Join(dir, "-Users-x-proj-go")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"user","message":{"content":"hi"}}
{"type":"assistant","message":{"model":"claude-fable-5","usage":{"input_tokens":2,"cache_creation_input_tokens":700,"cache_read_input_tokens":50000,"output_tokens":900}}}
{"type":"assistant","message":{"model":"claude-fable-5","usage":{"input_tokens":3,"cache_creation_input_tokens":1000,"cache_read_input_tokens":120000,"output_tokens":1500}}}
`
	if err := os.WriteFile(filepath.Join(projDir, "sess-cl.jsonl"), []byte(transcript), 0o644); err != nil {
		t.Fatal(err)
	}
	hs, ok := ClaudeHostSession(dir, workdir, "sess-cl")
	if !ok {
		t.Fatal("want session found")
	}
	if hs.Model != "claude-fable-5" {
		t.Errorf("Model = %q, want claude-fable-5", hs.Model)
	}
	if hs.ContextTokens != 122503 {
		t.Errorf("ContextTokens = %d, want 122503 (3+1000+120000+1500)", hs.ContextTokens)
	}
	if _, ok := ClaudeHostSession(dir, workdir, "sess-nope"); ok {
		t.Error("unknown session id must report not-found")
	}
}

// TestClaudeHostSessionMungeAndFallback: claude replaces EVERY
// non-alphanumeric rune with '-' (underscores included), and when the
// munged dir still misses, the unique session id is found by glob — so
// sensing never silently skips a project over path spelling.
func TestClaudeHostSessionMungeAndFallback(t *testing.T) {
	dir := t.TempDir()
	line := `{"type":"assistant","message":{"model":"m","usage":{"input_tokens":5,"output_tokens":5}}}` + "\n"

	underscoreDir := filepath.Join(dir, "-Users-x-my-repo")
	if err := os.MkdirAll(underscoreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(underscoreDir, "sess-u.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ClaudeHostSession(dir, "/Users/x/my_repo", "sess-u"); !ok {
		t.Error("underscore workdir must munge to '-' and be found")
	}

	// A dir whose name styx cannot predict (claude's long-path hash scheme)
	// is still reachable through the session-id glob.
	oddDir := filepath.Join(dir, "-Users-x-somethi-a1b2c3")
	if err := os.MkdirAll(oddDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oddDir, "sess-g.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ClaudeHostSession(dir, "/Users/x/something-very-different", "sess-g"); !ok {
		t.Error("unpredictable project dir must be found via the session-id glob")
	}
}

// TestHostSessionTruncatedScanIsNotFound: a transcript line past the
// scanner cap aborts the read mid-file — the sensor must report not-found
// (fall back to the meter) rather than serve stale pre-truncation values as
// host truth.
func TestHostSessionTruncatedScanIsNotFound(t *testing.T) {
	dir := t.TempDir()
	projDir := filepath.Join(dir, "-w")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 9*1024*1024) // > the 8MB scanner cap
	for i := range big {
		big[i] = 'a'
	}
	content := `{"type":"assistant","message":{"model":"early","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n" +
		string(big) + "\n"
	if err := os.WriteFile(filepath.Join(projDir, "sess-big.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ClaudeHostSession(dir, "/w", "sess-big"); ok {
		t.Error("truncated scan must report not-found, not stale early values")
	}
}
