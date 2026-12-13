package guidance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // match paths_test.go convention

	t.Run("seeds default on first load", func(t *testing.T) {
		got, err := Load(t.TempDir())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !strings.Contains(got, "codex") || !strings.Contains(got, "ship") {
			t.Fatalf("seed missing routing/ship content:\n%s", got)
		}
	})

	t.Run("user edits survive", func(t *testing.T) {
		Load(t.TempDir()) // ensure seeded
		p, _ := guidanceFile()
		if err := os.WriteFile(p, []byte("MY RULES"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, _ := Load(t.TempDir())
		if got != "MY RULES" {
			t.Fatalf("must not overwrite user file, got %q", got)
		}
	})

	t.Run("seed defaults substantive work to dispatch", func(t *testing.T) {
		// Regression: a styx-launched session used zero styx tools for a
		// research prompt because the seed read as an optional routing table.
		// The seed must set dispatch as the default over the host's built-in
		// subagents, state the quota/ledger economics, and map research tasks.
		for _, want := range []string{
			"BY DEFAULT",
			"Agent/Task subagents",
			"budget ledger",
			"through dispatch instead",
		} {
			if !strings.Contains(Seed, want) {
				t.Errorf("seed missing %q", want)
			}
		}
	})

	t.Run("seed names the fable tier", func(t *testing.T) {
		if !strings.Contains(Seed, "fable = the most demanding") {
			t.Errorf("seed model-tier line must name fable, got:\n%s", Seed)
		}
	})

	t.Run("per-repo override appended", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, "styx"), 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(repo, "styx", "guidance.md"), []byte("REPO RULES"), 0o644)
		got, _ := Load(repo)
		if !strings.Contains(got, "REPO RULES") || !strings.Contains(got, "## Project guidance") {
			t.Fatalf("override not appended:\n%s", got)
		}
	})
}

func TestSeedForbidsPolling(t *testing.T) {
	for _, want := range []string{"NEVER set a timer or poll", "collect with wait:true", "timeout_s", "background_done", "DONE:"} {
		if !strings.Contains(Seed, want) {
			t.Fatalf("current Seed must teach %q", want)
		}
	}
}

// retiredSeedV8 loads the last retired seed, kept as a fixture so the upgrade
// path is exercised against real shipped bytes rather than only a hash.
func retiredSeedV8(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "seed_v8.md"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeGuidance(t *testing.T, content []byte) string {
	t.Helper()
	p, err := guidanceFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRetiredSeedUpgradesToCurrent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p := writeGuidance(t, retiredSeedV8(t))
	got, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got != Seed {
		t.Fatal("an unmodified retired seed must upgrade to the current Seed")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != Seed {
		t.Fatal("guidance file on disk must be rewritten to the current Seed")
	}
}

func TestEditedRetiredSeedIsLeftAlone(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	edited := append(retiredSeedV8(t), []byte("\n- my own rule\n")...)
	p := writeGuidance(t, edited)
	got, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got != string(edited) {
		t.Fatal("a retired seed with user edits must be returned unchanged")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(edited) {
		t.Fatal("a retired seed with user edits must not be rewritten on disk")
	}
}

func TestRetiredSeedSums(t *testing.T) {
	if len(retiredSeedSums) != 8 {
		t.Fatalf("retiredSeedSums has %d entries, want the 8 seeds shipped before the current one", len(retiredSeedSums))
	}
	for sum := range retiredSeedSums {
		if len(sum) != 64 || strings.ToLower(sum) != sum {
			t.Errorf("retired seed sum %q is not lowercase hex SHA-256", sum)
		}
	}
	if isRetiredSeed([]byte(Seed)) {
		t.Fatal("the current Seed must not be listed as retired (Load would rewrite it on every launch)")
	}
	if !isRetiredSeed(retiredSeedV8(t)) {
		t.Fatal("the v8 fixture must hash to a retired seed")
	}
}

// TestSeedTeachesCurrentSurface pins the parts of the Seed that earlier seeds
// were replaced to add, and that it no longer points the conductor at tools
// and pipelines that were removed.
func TestSeedTeachesCurrentSurface(t *testing.T) {
	for _, want := range []string{
		"background:true", "collect", // async dispatch
		"Gated tools",                                                 // route gate
		"Shipping commits / PRs", "pipeline_run ship", "gh pr create", // ship pathway
		"user-preference", "routing-preference", "retrospective", // saved preferences
	} {
		if !strings.Contains(Seed, want) {
			t.Errorf("current Seed must teach %q", want)
		}
	}
	for _, gone := range []string{
		"get_intel", "refresh_intel", "record_usage", "rate_dispatch",
		"pipeline_run research", "pipeline_run auto", "styx learn",
	} {
		if strings.Contains(Seed, gone) {
			t.Errorf("current Seed still mentions removed %q", gone)
		}
	}
}
