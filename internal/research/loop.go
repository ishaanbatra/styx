package research

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/progress"
)

// MaxRounds caps the convergence loop. After this many critic passes, status is max_rounds_exhausted.
const MaxRounds = 6

// Channel is the narrow interface the loop needs.
// Production wires through internal/channel via thin adapters; tests use fakeChan.
type Channel interface {
	Send(ctx context.Context, prompt string) (string, error)
}

// Brief is the persistent output of a research run.
type Brief struct {
	Query          string     `json:"query"`
	Status         string     `json:"status"` // converged | oscillating | max_rounds_exhausted
	Final          int        `json:"final"`  // index into Drafts of the selected deliverable
	Note           string     `json:"note,omitempty"`
	Drafts         []string   `json:"drafts"`
	Critiques      []Critique `json:"critiques"`
	DrafterChannel string     `json:"drafter_channel"`
	CriticChannel  string     `json:"critic_channel"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        time.Time  `json:"ended_at"`
	Sources        []Source   `json:"sources,omitempty"` // populated by --deep
}

// Source is a citation-chase result attached to a brief.
type Source struct {
	URL     string `json:"url"`
	Summary string `json:"summary"`
}

// Loop runs the convergence loop. drafter produces drafts; critic produces critiques.
// prog receives narration of each round; pass nil or progress.Quiet() for silence.
//
// Stop conditions (in order):
//  1. critic.Converged() (no blocking findings) -> "converged"
//  2. critic repeats the same blocking findings for stallRounds -> "converged"
//  3. draft[N] hash equals draft[N-2] hash after N >= 3 -> "oscillating"
//  4. MaxRounds critic passes reached -> "max_rounds_exhausted"
func Loop(ctx context.Context, query string, drafter, critic Channel, prog *progress.Tracker) (*Brief, error) {
	if prog == nil {
		prog = progress.Quiet()
	}
	b := &Brief{
		Query:     query,
		StartedAt: time.Now().UTC(),
	}
	// Initial draft.
	stDraft := prog.Stage(fmt.Sprintf("Round 1/%d: drafting initial response", MaxRounds))
	d0, err := drafter.Send(ctx, draftPrompt(query))
	if err != nil {
		stDraft.Fail(err)
		return nil, fmt.Errorf("initial draft: %w", err)
	}
	if why, bad := blankDraft(d0, ""); bad {
		stDraft.Info("drafter returned no usable initial draft (%s) - retrying once", why)
		d0, err = drafter.Send(ctx, draftPrompt(query))
		if err != nil {
			stDraft.Fail(err)
			return nil, fmt.Errorf("initial draft retry: %w", err)
		}
		if why, bad = blankDraft(d0, ""); bad {
			err := fmt.Errorf("drafter returned no usable initial draft twice (%s)", why)
			stDraft.Fail(err)
			return nil, err
		}
		stDraft.Info("retry produced a usable initial draft")
	}
	stDraft.Done("done")
	b.Drafts = append(b.Drafts, d0)

	for round := 1; round <= MaxRounds; round++ {
		currentDraft := b.Drafts[len(b.Drafts)-1]

		stCrit := prog.Stage(fmt.Sprintf("Round %d/%d: critiquing draft", round, MaxRounds))
		critRaw, err := critic.Send(ctx, critiquePrompt(currentDraft, prevCritique(b.Critiques)))
		if err != nil {
			stCrit.Fail(err)
			return nil, fmt.Errorf("round %d critique: %w", round, err)
		}
		c, err := Parse(critRaw)
		if errors.Is(err, ErrDegraded) {
			stCrit.Info("critique parse degraded: %v (raw text treated as one IMPORTANT finding)", err)
		} else if err != nil {
			// Preserve the loop's existing fail-safe behavior for any future
			// parse errors: report them and continue with the returned critique.
			stCrit.Info("critique parse error: %v", err)
		}
		b.Critiques = append(b.Critiques, c)

		critSummary := fmt.Sprintf("%d BLOCKING, %d IMPORTANT, %d NITs", len(c.Blocking), len(c.Important), len(c.Nits))
		if c.Converged() {
			stCrit.Done("%s -> converged", critSummary)
			return finish(b, "converged", "")
		}
		if stalled(b.Critiques) {
			stCrit.Done("%s -> converged (critic restated the same %d blocking finding(s) for %d rounds)",
				critSummary, len(c.Blocking), stallRounds)
			return finish(b, "converged",
				fmt.Sprintf("plateau: the same %d blocking finding(s) survived %d rounds unchanged", len(c.Blocking), stallRounds))
		}

		// Oscillation check: if the next revise would match draft[round-2] from
		// two rounds back, we're cycling. We check by comparing the latest draft
		// hash to the one two back BEFORE generating the next draft.
		// (Equivalent to checking after generation; this saves a model call.)
		if len(b.Drafts) >= 3 {
			if hash(b.Drafts[len(b.Drafts)-1]) == hash(b.Drafts[len(b.Drafts)-3]) {
				stCrit.Done("%s -> oscillating", critSummary)
				return finish(b, "oscillating", "")
			}
		}

		if round == MaxRounds {
			stCrit.Done("%s -> round cap reached", critSummary)
			break
		}
		stCrit.Done("%s", critSummary)

		newDraft, err := reviseOnce(ctx, drafter, prog, round, currentDraft, c)
		if err != nil {
			return nil, err
		}
		if newDraft == "" {
			return finish(b, "max_rounds_exhausted",
				fmt.Sprintf("ended early at round %d: drafter returned an empty draft twice", round))
		}
		b.Drafts = append(b.Drafts, newDraft)
	}
	return finish(b, "max_rounds_exhausted", "")
}

// finish sets Status/Note, selects the best draft, and stamps EndedAt.
func finish(b *Brief, status, note string) (*Brief, error) {
	b.Status, b.Note = status, note
	b.Final = bestDraft(b)
	b.EndedAt = time.Now().UTC()
	return b, nil
}

// bestDraft picks the graded draft with the fewest blocking findings; ties go to
// the fewest important findings, then to the later draft (more revision applied).
// Only drafts that a critic actually scored are eligible - an ungraded draft is
// exactly the failure this guards against.
func bestDraft(b *Brief) int {
	best := 0
	for i := 1; i < len(b.Critiques) && i < len(b.Drafts); i++ {
		bi, ci := b.Critiques[i], b.Critiques[best]
		switch {
		case len(bi.Blocking) < len(ci.Blocking):
		case len(bi.Blocking) > len(ci.Blocking):
			continue
		case len(bi.Important) > len(ci.Important):
			continue
		}
		best = i
	}
	return best
}

const (
	minDraftChars = 200 // below this a "draft" is a refusal or a meta-note, not research
	collapseRatio = 0.4 // a revise that loses >60% of the prior draft is degenerate
)

// blankDraft reports output that cannot be a real revision. prior == "" disables
// the collapse check (used for the initial draft, which has nothing to compare to).
func blankDraft(out, prior string) (string, bool) {
	t := strings.TrimSpace(out)
	if t == "" {
		return "empty response", true
	}
	if len(t) < minDraftChars {
		return fmt.Sprintf("%d chars", len(t)), true
	}
	if prior != "" && float64(len(t)) < collapseRatio*float64(len(strings.TrimSpace(prior))) {
		return fmt.Sprintf("collapsed from %d to %d chars", len(prior), len(t)), true
	}
	return "", false
}

func reviseOnce(ctx context.Context, drafter Channel, prog *progress.Tracker, round int, prior string, c Critique) (string, error) {
	stRevise := prog.Stage(fmt.Sprintf("Round %d/%d: revising draft", round, MaxRounds))
	out, err := drafter.Send(ctx, revisePrompt(prior, c))
	if err != nil {
		stRevise.Fail(err)
		return "", fmt.Errorf("round %d revise: %w", round, err)
	}
	if why, bad := blankDraft(out, prior); bad {
		stRevise.Info("drafter returned no usable draft (%s) - retrying once", why)
		out, err = drafter.Send(ctx, revisePrompt(prior, c))
		if err != nil {
			stRevise.Fail(err)
			return "", fmt.Errorf("round %d revise retry: %w", round, err)
		}
		if why, bad = blankDraft(out, prior); bad {
			stRevise.Fail(fmt.Errorf("drafter returned no usable draft twice (%s); keeping round %d draft and ending", why, round))
			return "", nil
		}
		stRevise.Info("retry produced a usable draft")
	}
	stRevise.Done("done")
	return out, nil
}

// RenderBrief produces the markdown that gets written under <project>/<research-dir>/.
func RenderBrief(b *Brief) string {
	var w strings.Builder
	fmt.Fprintf(&w, "# Research Brief\n\n")
	fmt.Fprintf(&w, "**Query:** %s\n", b.Query)
	fmt.Fprintf(&w, "**Date:** %s\n", b.StartedAt.Format("2006-01-02 15:04 UTC"))
	fmt.Fprintf(&w, "**Status:** %s (after %d rounds)\n", b.Status, len(b.Critiques))
	if b.Note != "" {
		fmt.Fprintf(&w, "**Ended:** %s\n", b.Note)
	}
	fmt.Fprintf(&w, "**Channels:** drafter=%s, critic=%s\n\n", b.DrafterChannel, b.CriticChannel)
	w.WriteString("---\n\n## Final Synthesis\n\n")
	final := b.Final
	if final < 0 || final >= len(b.Drafts) {
		final = len(b.Drafts) - 1
	}
	if len(b.Drafts) > 0 {
		if final != len(b.Drafts)-1 {
			selectedBlocking, lastBlocking := 0, 0
			if final < len(b.Critiques) {
				selectedBlocking = len(b.Critiques[final].Blocking)
			}
			if len(b.Drafts)-1 < len(b.Critiques) {
				lastBlocking = len(b.Critiques[len(b.Drafts)-1].Blocking)
			}
			fmt.Fprintf(&w, "_Selected round %d's draft (%d blocking) over round %d's (%d blocking)._\n\n",
				final+1, selectedBlocking, len(b.Drafts), lastBlocking)
		}
		w.WriteString(b.Drafts[final])
	}
	w.WriteString("\n\n---\n\n## Convergence Trace\n\n")
	w.WriteString("| Round | Blocking | Important | Nits |\n|---|---|---|---|\n")
	for i, c := range b.Critiques {
		row := fmt.Sprintf("%d", i+1)
		if i == final {
			row += " ← selected"
		}
		fmt.Fprintf(&w, "| %s | %d | %d | %d |\n", row, len(c.Blocking), len(c.Important), len(c.Nits))
	}
	if final >= 0 && final < len(b.Critiques) {
		selected := b.Critiques[final]
		if len(selected.Blocking) > 0 {
			w.WriteString("\n## Unresolved Objections (critic dissent, not addressed)\n\n")
			for _, f := range selected.Blocking {
				fmt.Fprintf(&w, "- %s\n", f)
			}
		}
		if len(selected.Important) > 0 {
			w.WriteString("\n## Unresolved Concerns (non-blocking)\n\n")
			for _, f := range selected.Important {
				fmt.Fprintf(&w, "- %s\n", f)
			}
		}
		if len(selected.Nits) > 0 {
			w.WriteString("\n## Remaining Nits (non-blocking)\n\n")
			for _, n := range selected.Nits {
				fmt.Fprintf(&w, "- %s\n", n)
			}
		}
	}
	if len(b.Sources) > 0 {
		w.WriteString("\n## Sources\n\n")
		for _, s := range b.Sources {
			fmt.Fprintf(&w, "- **%s**\n  %s\n\n", s.URL, s.Summary)
		}
	}
	return w.String()
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func draftPrompt(query string) string {
	return "You are a senior technical researcher. Investigate the following thoroughly. " +
		"Cover: current best practices, common pitfalls, recommended libraries/approaches, " +
		"real-world tradeoffs, and concrete code patterns where applicable. Be specific and " +
		"cite reasoning, not just assertions.\n\n" +
		"Do not invent identifiers. Version numbers, model names, commit hashes, benchmark " +
		"figures, API names, and dates are either things you actually know or things you " +
		"leave out - a named-but-wrong identifier is worse than a general statement. Never " +
		"emit placeholders or \"pending verification\" text; write what you can support and " +
		"stop there.\n\nQuery: " + query
}

func critiquePrompt(draft string, prev *Critique) string {
	var w strings.Builder
	w.WriteString(`You are fact-checking a research draft. Return your findings as JSON:
{
  "blocking": ["finding 1", "finding 2"],
  "important": ["finding 1"],
  "nits": ["finding 1"]
}

Every finding must be falsifiable against the draft itself. Write each one as:
"<what the draft claims or omits> - <why it is wrong or missing> - RESOLVED BY: <the specific fact, correction, or sentence that closes it>".
If you cannot name in one sentence what would resolve it, it is not a finding. Drop it.

BLOCKING:  a stated fact that is wrong; a name, version, number, identifier, or
           hash that does not exist or cannot be checked; an internal
           contradiction; a missing fact without which the recommendation is unsound.
IMPORTANT: weak or unattributed evidence; a real alternative the draft never
           considers; an edge case that changes the scope of the recommendation.
NIT:       wording, ordering, formatting, minor omissions.

OUT OF CONTRACT - never return these, at any severity:
- demands to run experiments, benchmarks, measurements, load tests, or profiling
- demands for statistical thresholds, acceptance criteria, confidence intervals, or sample sizes
- demands for "more rigor", "more citations", or "more caveats" in general
- complaints about the draft's format, length, or the research method itself
The author cannot execute code or measure anything. A finding they cannot fix by
writing a correct sentence is out of contract: leave it out.

Hedging is not a fix. If the draft answers an objection with "pending
verification" or "unconfirmed", the underlying claim is still wrong: restate the
finding against the claim, not against the hedge.

Return at most 5 BLOCKING findings, most severe first. Fewer is better; an empty
blocking list is the correct answer for a factually sound draft.
`)
	if prev != nil {
		w.WriteString("\n--- YOUR PREVIOUS CRITIQUE (the draft below is the revision answering it) ---\n")
		writeFindings(&w, *prev)
		w.WriteString(`
Rules for repeat findings:
- If the revision fixed it, do not list it again.
- Re-raise a previous finding ONLY if you can quote the still-wrong text from the
  new draft. Restate it with that quote included.
- Do not raise a NEW blocking finding about material that was already present and
  unobjected-to last round, unless the revision introduced an error into it. Your
  earlier pass was the time to object to it.
`)
	}
	w.WriteString("\nBe specific. Return ONLY the JSON object, no surrounding text.\n\n--- DRAFT ---\n")
	w.WriteString(draft)
	return w.String()
}

func prevCritique(cs []Critique) *Critique {
	if len(cs) == 0 {
		return nil
	}
	return &cs[len(cs)-1]
}

func writeFindings(w *strings.Builder, c Critique) {
	w.WriteString("BLOCKING:\n")
	for _, f := range c.Blocking {
		fmt.Fprintf(w, "- %s\n", f)
	}
	w.WriteString("\nIMPORTANT:\n")
	for _, f := range c.Important {
		fmt.Fprintf(w, "- %s\n", f)
	}
}

func revisePrompt(draft string, c Critique) string {
	var critJSON strings.Builder
	writeFindings(&critJSON, c)
	return "Revise the draft below. Fix every BLOCKING finding, and every IMPORTANT finding " +
		"that changes the substance. Keep everything that is already correct: the revision " +
		"must be at least as complete as what you were given.\n\n" +
		"Hedging is not a fix. Correcting or deleting a wrong claim resolves a finding; " +
		"labelling it \"unverified\" or \"pending verification\" does not.\n\n" +
		"If a finding is out of contract - it demands benchmarks, measurements, or " +
		"statistical criteria you cannot produce - leave the draft's substance alone rather " +
		"than padding it with caveats.\n\n" +
		"Return the complete revised draft as a standalone document. Do not return a " +
		"summary of your changes, a note about the draft, a request for the draft, or an " +
		"empty response: the full text is the only acceptable output.\n\n--- CRITIQUE ---\n" + critJSON.String() +
		"\n--- DRAFT ---\n" + draft
}
