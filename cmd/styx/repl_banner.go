package main

// Welcome-dashboard data gathering for the REPL launch (internal/banner
// renders it). Everything here is cheap and local: binaries on PATH, the
// routing table, thread stores already loaded by bind, and .git/HEAD read
// directly — no subprocesses, no network, so the banner never slows launch.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/banner"
)

// bannerInfo assembles the live dashboard data for this session.
func (s *replSession) bannerInfo() banner.Info {
	info := banner.Info{
		Tagline: "route work across claude / codex / agy / ollama",
		Commands: []banner.Command{
			{Name: "research", Desc: "converged research brief"},
			{Name: "auto", Desc: "full 7-stage pipeline"},
			{Name: "/watch", Desc: "live agent board"},
			{Name: "/budget", Desc: "channel usage windows"},
			{Name: "/why", Desc: "last routing decision"},
		},
		Tips: []string{
			"routing lives in ~/.config/styx/routing.toml — edit freely",
			"styx auto --resume continues an interrupted pipeline",
			"background dispatches survive styx mcp restarts",
		},
	}
	detail := map[string]string{
		"claude": s.tiers["sonnet"],
		"codex":  s.tiers["gpt-5"],
		"ollama": s.distillModel, // the local brain tier; "" hides the column
	}
	for _, name := range []string{"claude", "codex", "agy", "ollama"} {
		status := "active"
		if _, err := exec.LookPath(name); err != nil {
			status = "missing"
		}
		info.Providers = append(info.Providers, banner.Provider{
			Name: name, Status: status, Detail: detail[name]})
	}
	info.Recent = s.recentThreads(3)
	info.Cwd = tildePath(s.proj().Path)
	info.Branch = gitBranch(s.proj().Path)
	return info
}

// recentThreads lists the newest threads across every bound project.
func (s *replSession) recentThreads(n int) []banner.Session {
	type row struct {
		name string
		at   time.Time
	}
	var rows []row
	for _, bp := range s.bound {
		for _, th := range bp.mgr.Threads.Ages() {
			rows = append(rows, row{name: th.Name, at: th.UpdatedAt})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].at.After(rows[j].at) })
	if len(rows) > n {
		rows = rows[:n]
	}
	var out []banner.Session
	for _, r := range rows {
		out = append(out, banner.Session{Name: r.name, Age: relAge(r.at)})
	}
	return out
}

// relAge renders "2h ago"-style ages; "" for zero times.
func relAge(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// tildePath abbreviates the home dir prefix.
func tildePath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// gitBranch reads .git/HEAD directly (a linked worktree's .git file is
// followed one hop); "" when not on a branch or not a repo.
func gitBranch(dir string) string {
	gitPath := filepath.Join(dir, ".git")
	if fi, err := os.Stat(gitPath); err == nil && !fi.IsDir() {
		b, err := os.ReadFile(gitPath)
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
		gitPath = strings.TrimSpace(line)
	}
	b, err := os.ReadFile(filepath.Join(gitPath, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(b))
	if ref, ok := strings.CutPrefix(head, "ref: refs/heads/"); ok {
		return ref
	}
	return ""
}

// replWidth is the terminal width for banner layout, from $COLUMNS with a
// sane default (the banner clips itself to whatever this returns).
func replWidth() int {
	if c := os.Getenv("COLUMNS"); c != "" {
		if n, err := strconv.Atoi(c); err == nil && n >= 40 {
			return n
		}
	}
	return 100
}
