package chat

// Permission mediation, Option A (approved 2026-07-30, see
// docs/superpowers/specs/2026-07-30-styx-chat-permission-mediation-design.md):
// styx owns a per-conversation claude settings file passed as `--settings`
// on EVERY turn — the flag and path are pinned, so the prompt-cache prefix
// stays stable; permission rules are enforced client-side and never enter
// model context. Denials prompt the user (allow once / always / deny) and
// the turn retries on the same session, which already holds the denied
// attempt. Codex has no per-tool allowlist headlessly: its mediation axis
// is the sandbox level, granted per conversation via GrantWrites.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Profile is a claude permission allowlist persisted as a settings file
// (`{"permissions":{"allow":[...]}}`). Not safe for concurrent use; chat
// serializes turns and mediation on the conversation lock's owner
// (the frontend loop).
type Profile struct {
	path  string
	Allow []string
}

// LoadProfile opens (or initializes) the profile at path and ensures the
// settings file exists on disk — `--settings` is passed on every turn, so
// the file must be present before the first one.
func LoadProfile(path string) (*Profile, error) {
	p := &Profile{path: path}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return p, p.save()
	}
	if err != nil {
		return nil, fmt.Errorf("read permission profile: %w", err)
	}
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse permission profile %s: %w", path, err)
	}
	p.Allow = doc.Permissions.Allow
	return p, nil
}

// Path is the settings file location (the `--settings` argument).
func (p *Profile) Path() string { return p.path }

// AllowAlways persists a rule durably.
func (p *Profile) AllowAlways(rule string) error {
	if slices.Contains(p.Allow, rule) {
		return nil
	}
	p.Allow = append(p.Allow, rule)
	return p.save()
}

// AllowOnce grants a rule for the next turn and returns the revert func the
// caller MUST run after that turn (best-effort: revert failures surface as
// the returned error).
func (p *Profile) AllowOnce(rule string) (revert func() error, err error) {
	if slices.Contains(p.Allow, rule) {
		return func() error { return nil }, nil
	}
	p.Allow = append(p.Allow, rule)
	if err := p.save(); err != nil {
		return nil, err
	}
	return func() error {
		p.Allow = slices.DeleteFunc(p.Allow, func(r string) bool { return r == rule })
		return p.save()
	}, nil
}

// save writes the settings file atomically (tmp + rename), matching styx's
// state-write convention.
func (p *Profile) save() error {
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return fmt.Errorf("permission profile dir: %w", err)
	}
	doc := map[string]any{"permissions": map[string]any{"allow": p.Allow}}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("write permission profile: %w", err)
	}
	if err := os.Rename(tmp, p.path); err != nil {
		return fmt.Errorf("commit permission profile: %w", err)
	}
	return nil
}

// GrantWrites widens the conversation's codex sandbox to workspace-write
// for the rest of this chat process — the codex arm of permission
// mediation. Deliberately NOT persisted: a write grant is a session-scoped
// decision, re-asked next chat (no durable privileged grants).
func (c *Conversation) GrantWrites() error {
	if c.Host() != "codex" {
		return fmt.Errorf("chat: /grant writes is the codex sandbox axis; %s permissions are granted per denial", c.Host())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writable = true
	return nil
}

// Writable reports whether codex turns run with the widened sandbox.
func (c *Conversation) Writable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writable
}
