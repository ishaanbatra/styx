package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ishaanbatra/styx/internal/memory"
)

func TestPrefsListAndForget(t *testing.T) {
	store, err := memory.Open(filepath.Join(t.TempDir(), "global.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	id, err := store.Add(ctx, memory.Item{
		Kind: memory.KindRoutingPreference, Source: "conductor", Confidence: 0.8,
		Text:      "codex for specced work",
		Embedding: []float32{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A non-preference memory must never be listed: only the kinds injected
	// into guidance are this command's business.
	if _, err := store.Add(ctx, memory.Item{
		Kind: memory.KindDecision, Text: "use sqlite", Embedding: []float32{1},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := prefsList(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "codex for specced work") || !strings.Contains(out, "conductor") {
		t.Fatalf("ls must show text + provenance:\n%s", out)
	}
	if strings.Contains(out, "use sqlite") {
		t.Fatalf("ls must list preferences only:\n%s", out)
	}
	if _, err := prefsForget(ctx, store, id); err != nil {
		t.Fatalf("forget: %v", err)
	}
	out, err = prefsList(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no saved preferences") {
		t.Fatalf("forgotten preference must be gone:\n%s", out)
	}
	if _, err := prefsForget(ctx, store, 999); err == nil {
		t.Fatal("forgetting an unknown id must error")
	}
}

func TestPrefsArgParsing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "bare lists", args: nil},
		{name: "ls lists", args: []string{"ls"}},
		{name: "ls rejects extras", args: []string{"ls", "x"}, wantErr: "takes no arguments"},
		{name: "forget needs id", args: []string{"forget"}, wantErr: "needs one memory id"},
		{name: "forget rejects non-numeric", args: []string{"forget", "abc"}, wantErr: "bad id"},
		{name: "forget unknown id", args: []string{"forget", "42"}, wantErr: "42"},
		{name: "unknown subcommand", args: []string{"digest"}, wantErr: "unknown prefs subcommand"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := cmdPrefs(tt.args)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("cmdPrefs(%v): %v", tt.args, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("cmdPrefs(%v) error = %v, want %q", tt.args, err, tt.wantErr)
			}
		})
	}
}
