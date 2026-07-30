package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ishaanbatra/styx/internal/config"
)

// gitHere runs one git command in dir, failing the test on error.
func gitHere(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// linkedWorktree builds a main repo with one linked worktree and returns
// both roots (symlink-resolved, matching what git itself reports).
func linkedWorktree(t *testing.T) (mainDir, wtDir string) {
	t.Helper()
	base := t.TempDir()
	mainDir = filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitHere(t, mainDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(mainDir, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitHere(t, mainDir, "add", "f.txt")
	gitHere(t, mainDir, "commit", "-q", "-m", "init")
	wtDir = filepath.Join(base, "wt")
	gitHere(t, mainDir, "worktree", "add", "-q", wtDir)
	if r, err := filepath.EvalSymlinks(mainDir); err == nil {
		mainDir = r
	}
	if r, err := filepath.EvalSymlinks(wtDir); err == nil {
		wtDir = r
	}
	return mainDir, wtDir
}

// TestGitMainWorktreeRoot: a linked worktree reports the main worktree's
// root (where its real git dir lives); a normal repo and a non-repo report
// nothing to grant.
func TestGitMainWorktreeRoot(t *testing.T) {
	mainDir, wtDir := linkedWorktree(t)
	root, ok := gitMainWorktreeRoot(context.Background(), wtDir)
	if !ok {
		t.Fatal("linked worktree must report a root to grant")
	}
	if root != mainDir {
		t.Errorf("root = %q, want %q", root, mainDir)
	}
	if _, ok := gitMainWorktreeRoot(context.Background(), mainDir); ok {
		t.Error("a normal repo's git dir is inside it — nothing to grant")
	}
	if _, ok := gitMainWorktreeRoot(context.Background(), t.TempDir()); ok {
		t.Error("a non-repo has nothing to grant")
	}
}

// TestManagerCodexWorktreeAutoGrant: an edit-risk codex dispatch from a
// linked worktree auto-grants the main worktree root via --add-dir — without
// it the sandbox blocks the worktree's own .git (which lives in the main
// repo) and commits silently fail. Read-risk dispatches grant nothing.
func TestManagerCodexWorktreeAutoGrant(t *testing.T) {
	mainDir, wtDir := linkedWorktree(t)
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("FAKEAGENT_ARGS_LOG", log)
	t.Setenv("FAKEAGENT_PROTO", "codex")

	ts, err := LoadThreadsFrom(filepath.Join(t.TempDir(), "threads.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{
		Project:   config.Project{Name: "wt", Path: wtDir},
		ProjectID: "proj-wt",
		Threads:   ts,
		Adapters:  map[string]Adapter{"codex": &CodexAdapter{BinPath: fakeBin(t), Window: 200000}},
	}
	if _, err := m.Dispatch(context.Background(), DispatchSpec{CLI: "codex", Message: "edit stuff"}, nil); err != nil {
		t.Fatalf("edit dispatch: %v", err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(b), "--add-dir "+mainDir) {
		t.Errorf("edit-risk codex args missing --add-dir %s:\n%s", mainDir, b)
	}

	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(context.Background(), DispatchSpec{CLI: "codex", Message: "look", ReadOnly: true}, nil); err != nil {
		t.Fatalf("read dispatch: %v", err)
	}
	b, rerr = os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if strings.Contains(string(b), "--add-dir") {
		t.Errorf("read-risk dispatch must not widen the sandbox:\n%s", b)
	}
}
