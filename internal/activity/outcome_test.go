package activity

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRenderTerminalOutcomes: each terminal outcome renders distinctly — a
// killed dispatch must never be visually identical to a completion.
func TestRenderTerminalOutcomes(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		outcome string
		want    string
	}{
		{OutcomeOK, "✓ done"},
		{"", "✓ done"}, // legacy mirrors without the field stay loadable as OK
		{OutcomeError, "✗ failed"},
		{OutcomeTimeout, "⏱ timeout"},
		// Fail closed: an outcome this renderer doesn't know (a future value,
		// a corrupted mirror) must never read as success.
		{"cancelled", "✗ cancelled"},
	}
	for _, c := range cases {
		t.Run("outcome="+c.outcome, func(t *testing.T) {
			states := []AgentState{{Label: "p1/task", Done: true, Outcome: c.outcome, Elapsed: 20 * time.Minute}}
			lines := Render(states, "", DefaultStall, now)
			if len(lines) != 1 || !strings.Contains(lines[0], c.want) {
				t.Errorf("Render(%q) = %v, want containing %q", c.outcome, lines, c.want)
			}
			if !strings.Contains(lines[0], "20m00s") {
				t.Errorf("Render(%q) = %v, want elapsed 20m00s", c.outcome, lines)
			}
		})
	}
}

// TestMirrorRoundTripsOutcome: the outcome survives the disk mirror, so a
// cross-process `styx watch` renders failures the same way the writer would.
func TestMirrorRoundTripsOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mirror.json")
	in := []AgentState{
		{Label: "a", Done: true, Outcome: OutcomeTimeout, Elapsed: time.Minute},
		{Label: "b", Done: true, Outcome: OutcomeOK, Elapsed: time.Second},
	}
	if err := WriteMirror(path, in, ""); err != nil {
		t.Fatal(err)
	}
	out, _, err := ReadMirror(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Outcome != OutcomeTimeout || out[1].Outcome != OutcomeOK {
		t.Errorf("round trip = %+v", out)
	}
}

// TestBoardDoneRecordsOutcome: Done stores the outcome the snapshot reports.
func TestBoardDoneRecordsOutcome(t *testing.T) {
	b := NewBoard()
	b.Record("x", "working")
	b.Done("x", time.Minute, OutcomeError)
	snap := b.Snapshot()
	if len(snap) != 1 || !snap[0].Done || snap[0].Outcome != OutcomeError {
		t.Errorf("snapshot = %+v", snap)
	}
}
