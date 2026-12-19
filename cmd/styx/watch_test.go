package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/target"
)

// TestWatchProjectIDMatchesAliasResolution guards the mirror-path contract
// for `styx <alias>`: the conductor is launched in that repo and keys its
// disk mirror on the repo's project ID. `styx watch <alias>` must resolve to
// the identical ID from any directory, or the two processes silently disagree
// on a mirror path. This asserts watchProjectID(args) with an alias arg
// produces exactly the ID target.Resolve gives for that alias.
func TestWatchProjectIDMatchesAliasResolution(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	otherDir := t.TempDir()
	if err := config.SaveProjects([]config.Project{
		{ID: "other-repo-id", Name: "otherRepo", Path: otherDir},
	}); err != nil {
		t.Fatalf("SaveProjects: %v", err)
	}

	// Run from an unrelated cwd: `styx otherRepo` and `styx watch otherRepo`
	// both invoked from cwd X, where X is neither otherRepo's path nor a
	// registered project.
	cwd := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	wantProj, err := target.Resolve(target.Spec{Alias: "otherRepo"})
	if err != nil {
		t.Fatalf("target.Resolve(alias): %v", err)
	}
	if wantProj.ID != "other-repo-id" {
		t.Fatalf("sanity check: resolved ID = %q, want other-repo-id", wantProj.ID)
	}

	gotID, err := watchProjectID([]string{"otherRepo"})
	if err != nil {
		t.Fatalf("watchProjectID: %v", err)
	}

	if gotID != wantProj.ID {
		t.Fatalf("watch/conductor project ID mismatch: watch=%q conductor=%q", gotID, wantProj.ID)
	}
}

// TestWatchProjectIDNoArgsMatchesCwdResolution proves the bare `styx watch`
// case (no positional arg) resolves the same way as the conductor
// (resolveGlobalTarget("") in newConductorDeps): from the project's own
// directory.
func TestWatchProjectIDNoArgsMatchesCwdResolution(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	projDir := t.TempDir()
	if out, err := exec.Command("git", "init", projDir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := config.SaveProjects([]config.Project{
		{ID: "cwd-proj-id", Name: "cwd-proj", Path: projDir},
	}); err != nil {
		t.Fatalf("SaveProjects: %v", err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	wantProj, err := resolveGlobalTarget("")
	if err != nil {
		t.Fatalf("resolveGlobalTarget(\"\"): %v", err)
	}

	gotID, err := watchProjectID(nil)
	if err != nil {
		t.Fatalf("watchProjectID(nil): %v", err)
	}

	if gotID != wantProj.ID {
		t.Fatalf("watch/cwd project ID mismatch: watch=%q cwd=%q", gotID, wantProj.ID)
	}
}

// TestWatchMirrorPathUsesStateDir sanity-checks watchMirrorPath's shape:
// <StateDir>/watch/<projectID>.json, matching the writer side in
// mcp_conductor.go.
func TestWatchMirrorPathUsesStateDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	projDir := t.TempDir()
	if err := config.SaveProjects([]config.Project{
		{ID: "path-proj-id", Name: "path-proj", Path: projDir},
	}); err != nil {
		t.Fatalf("SaveProjects: %v", err)
	}

	got, err := watchMirrorPath([]string{"path-proj"})
	if err != nil {
		t.Fatalf("watchMirrorPath: %v", err)
	}

	want := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "styx", "state", "watch", "path-proj-id.json")
	if got != want {
		t.Fatalf("watchMirrorPath = %q, want %q", got, want)
	}
}
