package chat

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProfileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat", "k.settings.json")
	p, err := LoadProfile(path)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	// The settings file must exist immediately: --settings is passed on the
	// very first turn.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("settings file not created: %v", err)
	}

	if err := p.AllowAlways("Bash(go test ./...)"); err != nil {
		t.Fatal(err)
	}
	revert, err := p.AllowOnce("Write(main.go)")
	if err != nil {
		t.Fatal(err)
	}

	// On-disk shape is claude's settings schema.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("settings file not valid JSON: %v", err)
	}
	if len(doc.Permissions.Allow) != 2 {
		t.Fatalf("allow = %v", doc.Permissions.Allow)
	}

	if err := revert(); err != nil {
		t.Fatalf("revert: %v", err)
	}
	reloaded, err := LoadProfile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Allow) != 1 || reloaded.Allow[0] != "Bash(go test ./...)" {
		t.Errorf("after revert, allow = %v (once-grant must not survive)", reloaded.Allow)
	}
}

func TestClaudeTurnCarriesSettings(t *testing.T) {
	t.Setenv("FAKEAGENT_SESSION", "sid-perm")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	settings := filepath.Join(t.TempDir(), "conv.settings.json")
	if _, err := LoadProfile(settings); err != nil {
		t.Fatal(err)
	}
	c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
		AdapterFor: fakeAdapterFor(t), SettingsPath: settings,
		Timeout: 10 * time.Second})
	if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "--settings "+settings) {
		t.Errorf("claude turn missing --settings: %s", args)
	}
}

func TestGrantWritesWidensCodexSandboxOnly(t *testing.T) {
	t.Setenv("FAKEAGENT_PROTO", "codex")
	t.Setenv("FAKEAGENT_SESSION", "tid-grant")
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", argsLog)

	c := newTestConv(t, Options{Store: testStore(t), Host: "codex",
		AdapterFor: fakeAdapterFor(t), Timeout: 10 * time.Second})
	if err := c.GrantWrites(); err != nil {
		t.Fatalf("GrantWrites: %v", err)
	}
	if _, err := c.Turn(context.Background(), "write it", nil); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "--sandbox workspace-write") {
		t.Errorf("granted codex turn missing workspace-write: %s", args)
	}

	// A grant never crosses hosts: switching resets it, and claude refuses
	// the codex grant axis outright.
	if err := c.Switch(context.Background(), "claude"); err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if c.Writable() {
		t.Error("write grant survived a host switch")
	}
	if err := c.GrantWrites(); err == nil {
		t.Error("GrantWrites on claude must error (claude mediates via --settings)")
	}
}
