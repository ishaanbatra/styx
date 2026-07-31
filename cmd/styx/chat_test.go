package main

import (
	"bufio"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/chat"
	"github.com/ishaanbatra/styx/internal/project"
)

func TestChatStoreKey(t *testing.T) {
	tests := []struct {
		name string
		p    project.Project
		want string
	}{
		{"registered project uses its ID", project.Project{ID: "styx-abc", Path: "/x"}, "styx-abc"},
		{"plain dir slugs the path", project.Project{Path: "/Users/x/My Notes"}, "dir-Users-x-My-Notes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chatStoreKey(tt.p); got != tt.want {
				t.Errorf("chatStoreKey = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestMediateDenials drives the allow once / always / deny prompt with
// scripted answers and checks what lands in the profile.
func TestMediateDenials(t *testing.T) {
	store, err := agent.LoadThreadsFrom(filepath.Join(t.TempDir(), "threads.json"))
	if err != nil {
		t.Fatal(err)
	}
	fake, err := filepath.Abs("../../testdata/fakeagent")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := chat.New(chat.Options{Store: store, Host: "claude",
		AdapterFor: func(string) agent.Adapter { return &agent.ClaudeAdapter{BinPath: fake} },
		Timeout:    5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := chat.LoadProfile(filepath.Join(t.TempDir(), "p.settings.json"))
	if err != nil {
		t.Fatal(err)
	}

	denials := []agent.Denial{
		{Tool: "Bash", Target: "go test ./..."},
		{Tool: "Write", Target: "main.go"},
		{Tool: "WebFetch", Target: "https://x"},
	}
	in := bufio.NewReader(strings.NewReader("always\no\n\n")) // always, once, default-deny
	reverts, granted := mediateDenials(conv, prof, in, denials)
	if !granted {
		t.Fatal("granted = false")
	}
	if len(reverts) != 1 {
		t.Fatalf("reverts = %d, want 1 (the once-grant)", len(reverts))
	}
	want := []string{"Bash(go test ./...)", "Write(main.go)"}
	if len(prof.Allow) != 2 || prof.Allow[0] != want[0] || prof.Allow[1] != want[1] {
		t.Errorf("allow = %v, want %v (WebFetch denied by default)", prof.Allow, want)
	}
	if err := reverts[0](); err != nil {
		t.Fatal(err)
	}
	if len(prof.Allow) != 1 || prof.Allow[0] != want[0] {
		t.Errorf("after revert, allow = %v, want only the always-grant", prof.Allow)
	}
}

// The /compact mapping must stay the styx-handoff sentinel: chat replaces
// the host's interactive-only compaction with its own handoff.
func TestHostOnlyCommandMap(t *testing.T) {
	note, ok := hostOnlyCommands["/compact"]
	if !ok || note != "" {
		t.Errorf("/compact mapping = (%q, %v), want the handoff sentinel", note, ok)
	}
	for cmd, n := range hostOnlyCommands {
		if cmd != "/compact" && n == "" {
			t.Errorf("%s has an empty notice — only /compact may map to handoff", cmd)
		}
	}
}
