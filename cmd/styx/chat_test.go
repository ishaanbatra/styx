package main

import (
	"testing"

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
