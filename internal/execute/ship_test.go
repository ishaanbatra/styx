package execute

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ishaanbatra/styx/internal/attribution"
)

func TestShip_PushOnly(t *testing.T) {
	// Fake git so 'push' succeeds without touching a real remote.
	gitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(gitDir, "git"), []byte("#!/bin/sh\necho ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", gitDir+":"+os.Getenv("PATH"))
	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(),
		Branch:      "feat/x",
		NoPR:        true,
		NoPush:      false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pushed {
		t.Error("expected Pushed=true")
	}
	if res.PRURL != "" {
		t.Errorf("expected no PR URL, got %q", res.PRURL)
	}
}

func TestShip_NoPushSkipsPushAndPR(t *testing.T) {
	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(),
		Branch:      "feat/y",
		NoPush:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed {
		t.Error("expected Pushed=false with NoPush=true")
	}
}

func TestPRBody(t *testing.T) {
	tests := []struct {
		name string
		opts ShipOptions
		want string
	}{
		{
			name: "default body gets goal plus footer",
			opts: ShipOptions{Goal: "add attribution"},
			want: "Goal: add attribution\n\n" + attribution.PRFooter,
		},
		{
			name: "custom body keeps content, gains footer",
			opts: ShipOptions{PRBody: "Custom summary.\n"},
			want: "Custom summary.\n\n" + attribution.PRFooter,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := prBody(tt.opts); got != tt.want {
				t.Errorf("prBody() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPRCreateArgsBaseBranch(t *testing.T) {
	tests := []struct {
		name string
		base string
		want string
	}{
		{name: "default base omitted"},
		{name: "explicit base included", base: "feature/parent", want: "feature/parent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := prCreateArgs(ShipOptions{BaseBranch: tt.base, PRBody: "Body"}, "Title")
			baseIndex := -1
			for i, arg := range args {
				if arg == "--base" {
					baseIndex = i
					break
				}
			}
			if tt.want == "" {
				if baseIndex >= 0 {
					t.Fatalf("prCreateArgs() unexpectedly included base: %v", args)
				}
				return
			}
			if baseIndex < 0 || baseIndex+1 >= len(args) || args[baseIndex+1] != tt.want {
				t.Fatalf("prCreateArgs() = %v, want --base %s", args, tt.want)
			}
		})
	}
}

func TestShipCreatesExplicitDraftAndAppliesLabels(t *testing.T) {
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "gh.log")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gh := `#!/bin/sh
echo "$@" >> "$STYX_GH_LOG"
if [ "$1 $2" = "pr create" ]; then
  echo "https://github.com/acme/repo/pull/7"
  exit 0
fi
if [ "$1 $2" = "pr edit" ]; then
  exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("STYX_GH_LOG", logPath)

	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(), Branch: "styx/change", Goal: "ignored",
		PRTitle: "Intentional title", PRBody: "Structured body", Draft: true,
		Labels: []string{"bug", "tests"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL != "https://github.com/acme/repo/pull/7" || len(res.MetadataErrors) != 0 {
		t.Fatalf("result = %+v", res)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(log)
	for _, want := range []string{
		"pr create --title Intentional title --body Structured body", "--draft",
		"pr edit https://github.com/acme/repo/pull/7 --add-label bug --add-label tests",
		attribution.PRFooter,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("gh calls missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--fill") {
		t.Errorf("gh create must not use --fill:\n%s", got)
	}
}

func TestShipSurfacesPRCreateAndRecoveryFailure(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gh := `#!/bin/sh
if [ "$1 $2" = "pr create" ]; then
  echo "GitHub is unavailable" >&2
  exit 1
fi
if [ "$1 $2" = "pr view" ]; then
  echo "recovery lookup failed" >&2
  exit 2
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(), Branch: "styx/outage", PRTitle: "Title", PRBody: "Body",
	})
	if err != nil {
		t.Fatalf("Ship() error = %v, want graceful success", err)
	}
	if !res.Pushed {
		t.Fatalf("Ship() result = %+v, want Pushed=true", res)
	}
	if res.PRURL != "" {
		t.Fatalf("Ship() PRURL = %q, want empty", res.PRURL)
	}
	if len(res.MetadataErrors) != 1 {
		t.Fatalf("Ship() MetadataErrors = %v, want one create failure", res.MetadataErrors)
	}
	for _, want := range []string{"gh pr create", "GitHub is unavailable", "recovery gh pr view"} {
		if !strings.Contains(res.MetadataErrors[0], want) {
			t.Errorf("Ship() metadata error = %q, want substring %q", res.MetadataErrors[0], want)
		}
	}
}

func TestShipRecoversExistingPRWithoutCreateMetadataError(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gh := `#!/bin/sh
if [ "$1 $2" = "pr create" ]; then
  echo "a pull request already exists" >&2
  exit 1
fi
if [ "$1 $2" = "pr view" ]; then
  echo "https://github.com/acme/repo/pull/9"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(), Branch: "styx/resumed", PRTitle: "Title", PRBody: "Body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL != "https://github.com/acme/repo/pull/9" {
		t.Fatalf("Ship() result = %+v, want recovered PR URL", res)
	}
	if len(res.MetadataErrors) != 0 {
		t.Fatalf("Ship() MetadataErrors = %v, want silent create recovery", res.MetadataErrors)
	}
}

func TestShipRecoversExistingURLAndKeepsItOnLabelFailure(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gh := `#!/bin/sh
if [ "$1 $2" = "pr create" ]; then
  echo "a pull request already exists" >&2
  exit 1
fi
if [ "$1 $2" = "pr view" ]; then
  echo "https://github.com/acme/repo/pull/9"
  exit 0
fi
if [ "$1 $2" = "pr edit" ]; then
  echo "label unavailable" >&2
  exit 2
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	res, err := Ship(context.Background(), ShipOptions{
		ProjectPath: t.TempDir(), Branch: "styx/resumed", PRTitle: "Title",
		PRBody: "Body", Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL != "https://github.com/acme/repo/pull/9" {
		t.Fatalf("recovered PR URL lost: %+v", res)
	}
	if len(res.MetadataErrors) != 1 || !strings.Contains(res.MetadataErrors[0], "label unavailable") {
		t.Fatalf("label failure not surfaced: %+v", res)
	}
}
