package agent

// Git sandbox pre-flight. Codex's workspace-write sandbox scopes writes to
// the working directory — but some git layouts keep the repo's REAL git dir
// outside it: a linked worktree's lives in the main repo's
// .git/worktrees/<name>, a submodule's in the superproject's
// .git/modules/<name>, and --separate-git-dir puts it anywhere. Commits
// from such a project silently fail inside the sandbox. The manager detects
// the layout deterministically before dispatch and widens the sandbox with
// --add-dir for exactly the external git dir — never its parent, which for
// a submodule would be the superproject's entire modules tree.

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// gitExternalGitDir reports the repo's git-common-dir when it resolves
// OUTSIDE dir — the write grant an edit-risk sandboxed dispatch needs.
// found=false with definitive=true means a normal repo or not a repo at
// all (cacheable); definitive=false means the probe itself failed
// (timeout, git missing) and should be retried rather than latched.
func gitExternalGitDir(dir string) (gitDir string, found, definitive bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ctx.Err() == nil {
			return "", false, true // git answered: not a repo
		}
		return "", false, false // probe failure (timeout, git absent): retry later
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return "", false, true
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common = filepath.Clean(common)
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false, false
	}
	rel, err := filepath.Rel(absDir, common)
	if err != nil {
		return "", false, false
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false, true // git dir is inside the project: a normal repo
	}
	return common, true, true
}

// codexSandboxRoots resolves the extra roots an edit-risk codex dispatch
// needs so its sandbox covers the project's real git dir. Definitive
// answers (external dir found / normal repo) are cached for the Manager's
// lifetime; probe failures are narrated and retried on the next dispatch —
// a transient git hiccup must not silently cost the grant forever.
func (m *Manager) codexSandboxRoots() []string {
	m.wtMu.Lock()
	defer m.wtMu.Unlock()
	if m.wtResolved {
		return m.wtRoots
	}
	gitDir, found, definitive := gitExternalGitDir(m.Project.Path)
	if !definitive {
		if m.Logf != nil {
			m.Logf("codex sandbox: git layout probe failed for %s — retrying on the next dispatch", m.Project.Path)
		}
		return nil
	}
	m.wtResolved = true
	if found {
		m.wtRoots = []string{gitDir}
		if m.Logf != nil {
			m.Logf("codex sandbox: this project's git dir lives outside it — granting write access to %s (commits would silently fail without it)", gitDir)
		}
	}
	return m.wtRoots
}
