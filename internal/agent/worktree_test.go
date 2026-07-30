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

// TestGitExternalGitDir: a linked worktree reports its real git dir (the
// main repo's .git — never the parent checkout, which would over-grant); a
// normal repo and a non-repo definitively report nothing to grant.
func TestGitExternalGitDir(t *testing.T) {
	mainDir, wtDir := linkedWorktree(t)
	gitDir, found, definitive := gitExternalGitDir(wtDir)
	if !found || !definitive {
		t.Fatalf("linked worktree: found=%v definitive=%v", found, definitive)
	}
	// git reports the COMMON dir: <main>/.git (the worktree's own metadata
	// lives under it) — the grant is that dir, nothing wider.
	if gitDir != filepath.Join(mainDir, ".git") {
		t.Errorf("gitDir = %q, want %q", gitDir, filepath.Join(mainDir, ".git"))
	}
	if _, found, definitive := gitExternalGitDir(mainDir); found || !definitive {
		t.Error("a normal repo's git dir is inside it — nothing to grant, definitively")
	}
	if _, found, definitive := gitExternalGitDir(t.TempDir()); found || !definitive {
		t.Error("a non-repo has nothing to grant, definitively")
	}
}

// TestGitExternalGitDirSubmodule: a submodule's git dir is the
// superproject's .git/modules/<name> — the grant must be exactly that dir,
// NOT its parent (which would hand the sandbox every submodule's hooks and
// config in the superproject).
func TestGitExternalGitDirSubmodule(t *testing.T) {
	subSrc, _ := linkedWorktree(t) // any repo works as a submodule source
	superDir := filepath.Join(t.TempDir(), "super")
	if err := os.MkdirAll(superDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitHere(t, superDir, "init", "-q")
	gitHere(t, superDir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "sub")
	subDir := filepath.Join(superDir, "sub")
	if r, err := filepath.EvalSymlinks(superDir); err == nil {
		superDir = r
	}

	gitDir, found, definitive := gitExternalGitDir(subDir)
	if !found || !definitive {
		t.Fatalf("submodule: found=%v definitive=%v", found, definitive)
	}
	want := filepath.Join(superDir, ".git", "modules", "sub")
	if gitDir != want {
		t.Errorf("gitDir = %q, want exactly the submodule's git dir %q", gitDir, want)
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
	if !strings.Contains(string(b), "--add-dir "+filepath.Join(mainDir, ".git")) {
		t.Errorf("edit-risk codex args missing --add-dir %s:\n%s", filepath.Join(mainDir, ".git"), b)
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
