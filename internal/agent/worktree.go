package agent

// Git-worktree sandbox pre-flight. Codex's workspace-write sandbox scopes
// writes to the working directory — but a linked git worktree's real git dir
// lives in the MAIN repo's .git/worktrees/<name>, outside that scope, so
// commits from a worktree-rooted project silently fail. The manager detects
// the layout deterministically before dispatch and widens the sandbox with
// --add-dir for the main worktree root, narrating the grant.

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// gitMainWorktreeRoot reports the main worktree's root when dir is a linked
// git worktree — i.e. its git-common-dir resolves outside dir. ok=false for
// normal repos (git dir inside), non-repos, and any git failure: the grant
// is a best-effort widening, never a blocker.
func gitMainWorktreeRoot(ctx context.Context, dir string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return "", false
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return "", false
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common = filepath.Clean(common)
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absDir, common)
	if err != nil {
		return "", false
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false // git dir is inside the project: a normal repo
	}
	return filepath.Dir(common), true // <main>/.git → <main>
}

// codexSandboxRoots resolves (once per Manager) the extra roots an edit-risk
// codex dispatch needs so its sandbox covers the project's real git dir.
func (m *Manager) codexSandboxRoots(ctx context.Context) []string {
	m.wtOnce.Do(func() {
		if root, ok := gitMainWorktreeRoot(ctx, m.Project.Path); ok {
			m.wtRoots = []string{root}
			if m.Logf != nil {
				m.Logf("codex sandbox: project is a linked git worktree — granting write access to the main worktree %s (its git dir lives there)", root)
			}
		}
	})
	return m.wtRoots
}
