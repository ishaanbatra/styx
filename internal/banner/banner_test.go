package banner

import (
	"strings"
	"testing"
)

func testInfo() Info {
	return Info{
		Tagline: "route work across claude / codex / agy / ollama",
		Providers: []Provider{
			{Name: "claude", Status: "active", Detail: "sonnet-4-6"},
			{Name: "codex", Status: "active", Detail: "gpt-5"},
			{Name: "agy", Status: "missing", Detail: ""},
			{Name: "ollama", Status: "active", Detail: "qwen2.5-coder:7b"},
		},
		Commands: []Command{
			{Name: "research", Desc: "deep research brief"},
			{Name: "auto", Desc: "full 7-stage pipeline"},
			{Name: "/watch", Desc: "live agent board"},
		},
		Recent: []Session{
			{Name: "codex", Age: "2h ago"},
			{Name: "refactor-auth", Age: "1d ago"},
		},
		Tips:   []string{"use /why after a turn to see the routing decision"},
		Cwd:    "~/projects/acme-app",
		Branch: "main",
	}
}

// TestRenderWideTwoColumns: at a wide width the cards pair into two columns
// — a line holding one card's border holds its neighbor's too.
func TestRenderWideTwoColumns(t *testing.T) {
	lines := Render(testInfo(), 100, false)
	out := strings.Join(lines, "\n")
	for _, want := range []string{"S T Y X", "route work across", "PROVIDERS", "QUICK COMMANDS",
		"RECENT THREADS", "TIPS", "claude", "sonnet-4-6", "missing", "/watch",
		"~/projects/acme-app", "main"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	paired := false
	for _, l := range lines {
		if strings.Contains(l, "PROVIDERS") && strings.Contains(l, "QUICK COMMANDS") {
			paired = true
		}
	}
	if !paired {
		t.Error("wide render must pair PROVIDERS and QUICK COMMANDS on one line")
	}
	for _, l := range lines {
		if n := len([]rune(l)); n > 100 {
			t.Errorf("line exceeds width (%d): %q", n, l)
		}
	}
}

// TestRenderNarrowStacks: below the two-column threshold the cards stack —
// no line carries two card headers.
func TestRenderNarrowStacks(t *testing.T) {
	lines := Render(testInfo(), 60, false)
	for _, l := range lines {
		if strings.Contains(l, "PROVIDERS") && strings.Contains(l, "QUICK COMMANDS") {
			t.Errorf("narrow render must stack cards, got %q", l)
		}
		if n := len([]rune(l)); n > 60 {
			t.Errorf("line exceeds width (%d): %q", n, l)
		}
	}
}

// TestRenderColorModes: color mode carries ANSI escapes; plain mode carries
// none (piped output stays clean).
func TestRenderColorModes(t *testing.T) {
	plain := strings.Join(Render(testInfo(), 100, false), "\n")
	if strings.Contains(plain, "\x1b[") {
		t.Error("plain render must not contain ANSI escapes")
	}
	color := strings.Join(Render(testInfo(), 100, true), "\n")
	if !strings.Contains(color, "\x1b[") {
		t.Error("color render must style its accents")
	}
}

// TestRenderOmitsEmptyCards: cards with no rows disappear rather than
// rendering empty boxes.
func TestRenderOmitsEmptyCards(t *testing.T) {
	info := testInfo()
	info.Recent = nil
	out := strings.Join(Render(info, 100, false), "\n")
	if strings.Contains(out, "RECENT THREADS") {
		t.Error("empty recent card must be omitted")
	}
}
