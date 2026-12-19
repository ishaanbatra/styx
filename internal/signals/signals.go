// Package signals classifies a request into routing tags consumed by the
// router's rule evaluator. Pure function; no I/O.
package signals

import (
	"strings"

	"github.com/ishaanbatra/styx/internal/config"
)

var complexKeywords = []string{
	"architecture", "refactor", "migrate", "redesign", "rewrite",
}

// Signal name constants. Keeping the emitted strings here (rather than inline
// literals) lets the capability-floor map in floor.go reference the same values.
const (
	SigComplex  = "complex"
	SigClerical = "clerical"
)

// Extract turns (verb, args, project) into a deduplicated, sorted set of signals.
func Extract(verb string, args []string, proj config.Project) []string {
	set := map[string]struct{}{}
	add := func(s string) { set[s] = struct{}{} }
	joined := strings.ToLower(strings.Join(args, " "))

	if proj.Language != "" {
		add("lang:" + proj.Language)
	}

	switch verb {
	case "pr.title", "pr.body":
		add(SigClerical)
	}

	for _, kw := range complexKeywords {
		if strings.Contains(joined, kw) {
			add(SigComplex)
			break
		}
	}

	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	return out
}
