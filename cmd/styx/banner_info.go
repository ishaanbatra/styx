package main

// Welcome-dashboard data gathering (internal/banner renders it), shared by
// both interactive front doors: the conductor launch (`styx`, launch.go) and
// the classic REPL (`styx repl`). Everything here is cheap and local:
// binaries on PATH, the routing table, thread stores read from disk, and
// .git/HEAD read directly — no subprocesses, no network, so the banner never
// slows launch.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/banner"
	"github.com/ishaanbatra/styx/internal/project"
)

// dashboardInfo assembles the surface-independent dashboard data: provider
// presence and routed models, tips, and the cwd ⎇ branch footer. Callers add
// their surface's command card and recent threads. brainModel is the local
// Ollama brain/summarizer model ([brain] in routing.toml) — the only model a
// styx process itself runs; claude/codex details come from the tier table.
func dashboardInfo(tiers map[string]string, brainModel, projPath string) banner.Info {
	info := banner.Info{
		Tagline: "route work across claude / codex / agy / ollama",
		Tips: []string{
			"routing lives in ~/.config/styx/routing.toml — edit freely",
			"styx auto --resume continues an interrupted pipeline",
			"background dispatches survive styx mcp restarts",
		},
	}
	detail := map[string]string{
		"claude": tiers["sonnet"],
		"codex":  tiers["gpt-5"],
		"ollama": brainModel, // "" hides the column
	}
	for _, name := range []string{"claude", "codex", "agy", "ollama"} {
		status := "active"
		if _, err := exec.LookPath(name); err != nil {
			status = "missing"
		}
		info.Providers = append(info.Providers, banner.Provider{
			Name: name, Status: status, Detail: detail[name]})
	}
	info.Cwd = tildePath(projPath)
	info.Branch = gitBranch(projPath)
	return info
}

// bannerInfo assembles the live dashboard data for a classic REPL session.
func (s *replSession) bannerInfo() banner.Info {
	info := dashboardInfo(s.tiers, s.brainModel, s.proj().Path)
	info.Commands = []banner.Command{
		{Name: "research", Desc: "converged research brief"},
		{Name: "auto", Desc: "full 7-stage pipeline"},
		{Name: "/watch", Desc: "live agent board"},
		{Name: "/budget", Desc: "channel usage windows"},
		{Name: "/why", Desc: "last routing decision"},
	}
	info.Recent = s.recentThreads(3)
	return info
}

// launchBannerInfo assembles the dashboard for the conductor launch: the
// command card shows the MCP toolbelt the host session drives, and recent
// threads are read from each bound project's store on disk (no Manager —
// the conductor host owns thread lifecycles after launch).
func launchBannerInfo(tiers map[string]string, brainModel string, projs []project.Project) banner.Info {
	info := dashboardInfo(tiers, brainModel, projs[0].Path)
	info.Commands = []banner.Command{
		{Name: "dispatch", Desc: "background agent thread"},
		{Name: "dispatch_parallel", Desc: "fan out across channels"},
		{Name: "collect", Desc: "await background results"},
		{Name: "budget_status", Desc: "channel usage windows"},
		{Name: "recall", Desc: "project memory search"},
	}
	info.Recent = storedThreadAges(projs, 3)
	return info
}

// storedThreadAges reads bound projects' thread stores straight from disk.
// Best-effort: unregistered projects (no ID) and unreadable stores
// contribute nothing.
func storedThreadAges(projs []project.Project, n int) []banner.Session {
	var ages []agent.ThreadAge
	for _, p := range projs {
		if p.ID == "" {
			continue
		}
		ts, err := agent.LoadThreads(p.ID)
		if err != nil {
			continue
		}
		ages = append(ages, ts.Ages()...)
	}
	return newestSessions(ages, n)
}

// recentThreads lists the newest threads across every bound project.
func (s *replSession) recentThreads(n int) []banner.Session {
	var ages []agent.ThreadAge
	for _, bp := range s.bound {
		ages = append(ages, bp.mgr.Threads.Ages()...)
	}
	return newestSessions(ages, n)
}

// newestSessions sorts thread ages newest-first and renders the top n.
func newestSessions(ages []agent.ThreadAge, n int) []banner.Session {
	sort.Slice(ages, func(i, j int) bool { return ages[i].UpdatedAt.After(ages[j].UpdatedAt) })
	if len(ages) > n {
		ages = ages[:n]
	}
	var out []banner.Session
	for _, a := range ages {
		out = append(out, banner.Session{Name: a.Name, Age: relAge(a.UpdatedAt)})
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

// bannerWidth is the terminal width for banner layout, from $COLUMNS with a
// sane default (the banner clips itself to whatever this returns).
func bannerWidth() int {
	if c := os.Getenv("COLUMNS"); c != "" {
		if n, err := strconv.Atoi(c); err == nil && n >= 40 {
			return n
		}
	}
	return 100
}
