// Package banner renders the styx REPL welcome dashboard: a spaced wordmark
// and tagline over a two-column card layout (providers, quick commands,
// recent threads, tips) with a cwd/branch footer — the launch surface of the
// orchestrator, TTY-styled with a red accent but degrading to plain aligned
// text when piped. Rendering is a pure function of Info + width so frames
// are deterministic and table-testable; callers gather the live data.
package banner

import (
	"fmt"
	"strings"
)

// Info is everything the dashboard shows; empty slices omit their card.
type Info struct {
	Tagline   string
	Providers []Provider
	Commands  []Command
	Recent    []Session
	Tips      []string
	Cwd       string
	Branch    string
}

// Provider is one channel row: name, active/missing, and a detail such as
// the routed model.
type Provider struct{ Name, Status, Detail string }

// Command is one quick-command row (verb or slash command).
type Command struct{ Name, Desc string }

// Session is one recent-thread row.
type Session struct{ Name, Age string }

const (
	accent = "\x1b[31m" // the mock's red
	dim    = "\x1b[2m"
	bold   = "\x1b[1m"
	reset  = "\x1b[0m"

	twoColumnMin = 84 // below this, cards stack
)

// Render paints the dashboard as lines no wider than width. color toggles
// ANSI styling; plain output carries no escapes.
func Render(info Info, width int, color bool) []string {
	if width < 40 {
		width = 40
	}
	st := styler{on: color}
	var out []string
	out = append(out, "")
	out = append(out, "  "+st.wrap(bold, "S T Y X"))
	if info.Tagline != "" {
		out = append(out, "  "+st.wrap(dim, info.Tagline))
	}
	rule := width - 4
	if rule > 60 {
		rule = 60
	}
	half := strings.Repeat("─", (rule-3)/2)
	out = append(out, "  "+st.wrap(dim, half)+" "+st.wrap(accent, "◆")+" "+st.wrap(dim, half))
	out = append(out, "")

	cards := buildCards(info, st)
	if width >= twoColumnMin {
		colW := (width - 6) / 2
		for i := 0; i < len(cards); i += 2 {
			var right []string
			if i+1 < len(cards) {
				right = renderCard(cards[i+1], colW, st)
			}
			left := renderCard(cards[i], colW, st)
			out = append(out, zip(left, right, colW, st)...)
			out = append(out, "")
		}
	} else {
		colW := width - 4
		for _, c := range cards {
			for _, l := range renderCard(c, colW, st) {
				out = append(out, "  "+l)
			}
			out = append(out, "")
		}
	}

	footer := "  " + st.wrap(dim, info.Cwd)
	if info.Branch != "" {
		footer += "  " + st.wrap(accent, "⎇") + " " + info.Branch
	}
	out = append(out, footer)
	return out
}

// card is a titled set of pre-styled rows; plain mirrors rows unstyled so
// widths are computed on visible runes.
type card struct {
	title string
	rows  []string // styled
	plain []string // same rows, no escapes
}

func buildCards(info Info, st styler) []card {
	var cards []card
	if len(info.Providers) > 0 {
		c := card{title: "PROVIDERS"}
		for _, p := range info.Providers {
			plain := fmt.Sprintf("◇ %-8s %-8s %s", p.Name, p.Status, p.Detail)
			styled := st.wrap(accent, "◇") + " " + fmt.Sprintf("%-8s ", p.Name)
			if p.Status == "active" {
				styled += st.wrap(accent, fmt.Sprintf("%-8s", p.Status))
			} else {
				styled += st.wrap(dim, fmt.Sprintf("%-8s", p.Status))
			}
			styled += " " + st.wrap(dim, p.Detail)
			c.rows = append(c.rows, styled)
			c.plain = append(c.plain, plain)
		}
		cards = append(cards, c)
	}
	if len(info.Commands) > 0 {
		c := card{title: "QUICK COMMANDS"}
		for _, q := range info.Commands {
			c.rows = append(c.rows, st.wrap(accent, "▹")+" "+fmt.Sprintf("%-10s ", q.Name)+st.wrap(dim, q.Desc))
			c.plain = append(c.plain, fmt.Sprintf("▹ %-10s %s", q.Name, q.Desc))
		}
		cards = append(cards, c)
	}
	if len(info.Recent) > 0 {
		c := card{title: "RECENT THREADS"}
		for _, r := range info.Recent {
			c.rows = append(c.rows, st.wrap(dim, "[]")+" "+fmt.Sprintf("%-18s ", r.Name)+st.wrap(accent, r.Age))
			c.plain = append(c.plain, fmt.Sprintf("[] %-18s %s", r.Name, r.Age))
		}
		cards = append(cards, c)
	}
	if len(info.Tips) > 0 {
		c := card{title: "TIPS"}
		for _, tip := range info.Tips {
			c.rows = append(c.rows, st.wrap(accent, "◇")+" "+st.wrap(dim, tip))
			c.plain = append(c.plain, "◇ "+tip)
		}
		cards = append(cards, c)
	}
	return cards
}

// renderCard boxes one card at exactly w visible runes per line.
func renderCard(c card, w int, st styler) []string {
	inner := w - 2
	title := " " + c.title + " "
	head := "┌─" + title + strings.Repeat("─", max(0, inner-len([]rune(title))-1)) + "┐"
	out := []string{st.frame(head, title, st.wrap(accent, title))}
	for i, row := range c.rows {
		plain := clip(c.plain[i], inner-2)
		styled := row
		if plain != c.plain[i] { // clipped: fall back to plain content
			styled = plain
		}
		pad := strings.Repeat(" ", max(0, inner-2-len([]rune(plain))))
		out = append(out, st.wrap(dim, "│")+" "+styled+pad+" "+st.wrap(dim, "│"))
	}
	out = append(out, st.wrap(dim, "└"+strings.Repeat("─", inner)+"┘"))
	return out
}

// zip pairs two rendered columns side by side, padding the shorter one.
func zip(left, right []string, colW int, st styler) []string {
	n := len(left)
	if len(right) > n {
		n = len(right)
	}
	blank := strings.Repeat(" ", colW)
	var out []string
	for i := 0; i < n; i++ {
		l, r := blank, ""
		if i < len(left) {
			l = padVisible(left[i], colW)
		}
		if i < len(right) {
			r = right[i]
		}
		out = append(out, "  "+l+"  "+r)
	}
	return out
}

// styler wraps text in ANSI codes when enabled.
type styler struct{ on bool }

func (s styler) wrap(code, text string) string {
	if !s.on || text == "" {
		return text
	}
	return code + text + reset
}

// frame styles a card's header line: dim borders, accent title.
func (s styler) frame(head, title, styledTitle string) string {
	if !s.on {
		return head
	}
	return dim + strings.Replace(head, title, reset+styledTitle+dim, 1) + reset
}

// visibleLen counts runes excluding ANSI escape sequences.
func visibleLen(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case esc:
			if r == 'm' {
				esc = false
			}
		case r == '\x1b':
			esc = true
		default:
			n++
		}
	}
	return n
}

// padVisible right-pads s to w visible runes.
func padVisible(s string, w int) string {
	return s + strings.Repeat(" ", max(0, w-visibleLen(s)))
}

// clip truncates plain text to w runes with an ellipsis.
func clip(s string, w int) string {
	r := []rune(s)
	if len(r) <= w {
		return s
	}
	if w < 1 {
		return ""
	}
	return string(r[:w-1]) + "…"
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
