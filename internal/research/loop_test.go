package research

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ishaanbatra/styx/internal/progress"
)

// fakeChan emits canned responses for each call.
type fakeChan struct {
	responses []string
	prompts   []string
	calls     int
}

func (f *fakeChan) Send(ctx context.Context, prompt string) (string, error) {
	f.prompts = append(f.prompts, prompt)
	if f.calls >= len(f.responses) {
		return "", errors.New("ran out of canned responses")
	}
	r := f.responses[f.calls]
	f.calls++
	return r, nil
}

func longDraft(label string) string {
	return "# " + label + "\n\n" + strings.Repeat("This sentence contains supported research detail. ", 8)
}

func TestLoop_ConvergesWithResidualImportants(t *testing.T) {
	drafter := &fakeChan{responses: []string{longDraft("draft 1")}}
	critic := &fakeChan{responses: []string{
		`{"blocking":[],"important":["could compare another real alternative"],"nits":["small typo"]}`,
	}}
	b, err := Loop(context.Background(), "what is X?", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "converged" {
		t.Errorf("Status = %q, want converged", b.Status)
	}
	if len(b.Drafts) != 1 {
		t.Errorf("Drafts = %d, want 1", len(b.Drafts))
	}
	if drafter.calls != 1 {
		t.Errorf("drafter calls = %d, want 1", drafter.calls)
	}
	if critic.calls != 1 {
		t.Errorf("critic calls = %d, want 1", critic.calls)
	}
}

func TestLoop_ConvergesAfterRevise(t *testing.T) {
	drafter := &fakeChan{responses: []string{longDraft("draft 1"), longDraft("draft 2 revised")}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["a","b"],"important":["c"],"nits":[]}`,
		`{"blocking":[],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "converged" {
		t.Errorf("Status = %q, want converged", b.Status)
	}
	if len(b.Drafts) != 2 {
		t.Errorf("Drafts = %d, want 2", len(b.Drafts))
	}
}

func TestLoop_ConvergesOnPlateau(t *testing.T) {
	drafter := &fakeChan{responses: []string{
		longDraft("d1"), longDraft("d2"), longDraft("d3"), longDraft("d4"),
	}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["A is wrong - because A - RESOLVED BY: fix A","B is wrong - because B - RESOLVED BY: fix B","C is wrong - because C - RESOLVED BY: fix C"],"important":[],"nits":[]}`,
		`{"blocking":["A is wrong - because A - RESOLVED BY: correct A","B is wrong - because B - RESOLVED BY: correct B"],"important":[],"nits":[]}`,
		`{"blocking":["A is wrong - because A - RESOLVED BY: delete A","B is wrong - because B - RESOLVED BY: delete B"],"important":[],"nits":[]}`,
		`{"blocking":["A is wrong - because A - RESOLVED BY: replace A","B is wrong - because B - RESOLVED BY: replace B"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "converged" {
		t.Errorf("Status = %q, want converged", b.Status)
	}
	if len(b.Critiques) != 4 {
		t.Errorf("Critiques = %d, want 4", len(b.Critiques))
	}
	if !strings.Contains(b.Note, "plateau") {
		t.Errorf("Note = %q, want plateau detail", b.Note)
	}
	if drafter.calls != 4 {
		t.Errorf("drafter calls = %d, want 4", drafter.calls)
	}
}

func TestLoop_PlateauNeedsIdenticalFindings(t *testing.T) {
	drafter := &fakeChan{responses: []string{
		longDraft("d1"), longDraft("d2"), longDraft("d3"),
		longDraft("d4"), longDraft("d5"), longDraft("d6"),
	}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["a","b"],"important":[],"nits":[]}`,
		`{"blocking":["a","c"],"important":[],"nits":[]}`,
		`{"blocking":["a","d"],"important":[],"nits":[]}`,
		`{"blocking":["a","e"],"important":[],"nits":[]}`,
		`{"blocking":["a","f"],"important":[],"nits":[]}`,
		`{"blocking":["a","g"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "max_rounds_exhausted" {
		t.Errorf("Status = %q, want max_rounds_exhausted", b.Status)
	}
}

func TestLoop_RisingBlockingRunsToCap(t *testing.T) {
	drafter := &fakeChan{responses: []string{
		longDraft("d1"), longDraft("d2"), longDraft("d3"),
		longDraft("d4"), longDraft("d5"), longDraft("d6"),
	}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["a"],"important":[],"nits":[]}`,
		`{"blocking":["a","b"],"important":[],"nits":[]}`,
		`{"blocking":["a","b","c"],"important":[],"nits":[]}`,
		`{"blocking":["a","b","c","d"],"important":[],"nits":[]}`,
		`{"blocking":["a","b","c","d","e"],"important":[],"nits":[]}`,
		`{"blocking":["a","b","c","d","e","f"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "max_rounds_exhausted" {
		t.Errorf("Status = %q, want max_rounds_exhausted", b.Status)
	}
	if b.Final != 0 {
		t.Errorf("Final = %d, want 0", b.Final)
	}
}

func TestLoop_NoReviseAfterFinalRound(t *testing.T) {
	drafter := &fakeChan{responses: []string{
		longDraft("d1"), longDraft("d2"), longDraft("d3"),
		longDraft("d4"), longDraft("d5"), longDraft("d6"),
	}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["a"],"important":[],"nits":[]}`,
		`{"blocking":["b"],"important":[],"nits":[]}`,
		`{"blocking":["c"],"important":[],"nits":[]}`,
		`{"blocking":["d"],"important":[],"nits":[]}`,
		`{"blocking":["e"],"important":[],"nits":[]}`,
		`{"blocking":["f"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Drafts) != MaxRounds || len(b.Critiques) != MaxRounds {
		t.Errorf("Drafts/Critiques = %d/%d, want %d/%d", len(b.Drafts), len(b.Critiques), MaxRounds, MaxRounds)
	}
	if drafter.calls != MaxRounds {
		t.Errorf("drafter calls = %d, want %d", drafter.calls, MaxRounds)
	}
}

func TestLoop_BestDraftWins(t *testing.T) {
	drafter := &fakeChan{responses: []string{
		longDraft("draft one"), longDraft("draft two is best"), longDraft("draft three"),
		longDraft("draft four"), longDraft("draft five"), longDraft("draft six"),
	}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["a","b","c","d","e"],"important":[],"nits":[]}`,
		`{"blocking":["f"],"important":[],"nits":[]}`,
		`{"blocking":["g","h","i"],"important":[],"nits":[]}`,
		`{"blocking":["j","k","l","m"],"important":[],"nits":[]}`,
		`{"blocking":["n","o","p","q","r"],"important":[],"nits":[]}`,
		`{"blocking":["s","t","u","v","w","x"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Final != 1 {
		t.Fatalf("Final = %d, want 1", b.Final)
	}
	out := RenderBrief(b)
	if !strings.Contains(out, "draft two is best") {
		t.Errorf("rendered brief does not contain selected draft:\n%s", out)
	}
	if !strings.Contains(out, "Selected round 2's draft (1 blocking) over round 6's (6 blocking)") {
		t.Errorf("rendered brief does not explain selection:\n%s", out)
	}
}

func TestLoop_BlankReviseRetriesOnce(t *testing.T) {
	drafter := &fakeChan{responses: []string{longDraft("d1"), "", longDraft("d2")}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["wrong fact"],"important":[],"nits":[]}`,
		`{"blocking":[],"important":[],"nits":[]}`,
	}}
	var buf bytes.Buffer
	b, err := Loop(context.Background(), "q", drafter, critic, progress.New(&buf, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Drafts) != 2 || !strings.Contains(b.Drafts[1], "d2") {
		t.Errorf("Drafts = %#v, want usable retry as draft 2", b.Drafts)
	}
	if !strings.Contains(buf.String(), "retrying once") {
		t.Errorf("progress missing retry narration:\n%s", buf.String())
	}
}

func TestLoop_BlankReviseTwiceEndsEarly(t *testing.T) {
	drafter := &fakeChan{responses: []string{longDraft("d1"), "", "   "}}
	critic := &fakeChan{responses: []string{`{"blocking":["wrong fact"],"important":[],"nits":[]}`}}
	var buf bytes.Buffer
	b, err := Loop(context.Background(), "q", drafter, critic, progress.New(&buf, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "max_rounds_exhausted" || len(b.Drafts) != 1 {
		t.Errorf("Status/Drafts = %q/%d, want max_rounds_exhausted/1", b.Status, len(b.Drafts))
	}
	if !strings.Contains(b.Note, "empty draft") {
		t.Errorf("Note = %q, want empty draft detail", b.Note)
	}
	if !strings.Contains(buf.String(), "no usable draft twice") {
		t.Errorf("progress missing terminal blank narration:\n%s", buf.String())
	}
}

func TestLoop_CollapsedReviseTreatedAsBlank(t *testing.T) {
	initial := "initial " + strings.Repeat("a", 3000)
	metaEssay := strings.Repeat("meta", 37) + "xx"
	good := "revised " + strings.Repeat("b", 2900)
	drafter := &fakeChan{responses: []string{initial, metaEssay, good}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["wrong fact"],"important":[],"nits":[]}`,
		`{"blocking":[],"important":[],"nits":[]}`,
	}}
	var buf bytes.Buffer
	b, err := Loop(context.Background(), "q", drafter, critic, progress.New(&buf, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Drafts) != 2 || b.Drafts[1] != good {
		t.Errorf("Drafts did not retain the usable retry")
	}
	for _, draft := range b.Drafts {
		if draft == metaEssay {
			t.Error("collapsed meta-essay entered Drafts")
		}
	}
	if !strings.Contains(buf.String(), "retrying once") {
		t.Errorf("progress missing retry narration:\n%s", buf.String())
	}
}

func TestLoop_BlankInitialDraft(t *testing.T) {
	tests := []struct {
		name      string
		responses []string
		wantErr   bool
	}{
		{name: "retry succeeds", responses: []string{"", longDraft("d1")}},
		{name: "retry is also blank", responses: []string{"", ""}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drafter := &fakeChan{responses: tt.responses}
			critic := &fakeChan{responses: []string{`{"blocking":[],"important":[],"nits":[]}`}}
			b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "initial draft") {
					t.Fatalf("error = %v, want initial draft error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b.Status != "converged" || drafter.calls != 2 {
				t.Errorf("Status/calls = %q/%d, want converged/2", b.Status, drafter.calls)
			}
		})
	}
}

func TestLoop_OscillationStillDetected(t *testing.T) {
	a := longDraft("A")
	bDraft := longDraft("B")
	drafter := &fakeChan{responses: []string{a, bDraft, a}}
	critic := &fakeChan{responses: []string{
		`{"blocking":["x"],"important":[],"nits":[]}`,
		`{"blocking":["y"],"important":[],"nits":[]}`,
		`{"blocking":["z"],"important":[],"nits":[]}`,
	}}
	b, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "oscillating" {
		t.Errorf("Status = %q, want oscillating; drafts=%v", b.Status, b.Drafts)
	}
}

func TestCritiquePrompt(t *testing.T) {
	drafter := &fakeChan{responses: []string{longDraft("d1"), longDraft("d2")}}
	firstFinding := "the draft says X - X is wrong - RESOLVED BY: say Y"
	critic := &fakeChan{responses: []string{
		`{"blocking":["` + firstFinding + `"],"important":[],"nits":[]}`,
		`{"blocking":[],"important":[],"nits":[]}`,
	}}
	if _, err := Loop(context.Background(), "q", drafter, critic, progress.Quiet()); err != nil {
		t.Fatal(err)
	}
	if len(critic.prompts) != 2 {
		t.Fatalf("critic prompts = %d, want 2", len(critic.prompts))
	}
	t.Run("round one has no previous critique", func(t *testing.T) {
		if strings.Contains(critic.prompts[0], "YOUR PREVIOUS CRITIQUE") {
			t.Errorf("round-one prompt unexpectedly contains previous critique header")
		}
		for _, want := range []string{"benchmarks", "acceptance criteria"} {
			if !strings.Contains(critic.prompts[0], want) {
				t.Errorf("round-one prompt missing %q", want)
			}
		}
	})
	t.Run("round two carries critique and repeat rules", func(t *testing.T) {
		for _, want := range []string{"YOUR PREVIOUS CRITIQUE", firstFinding, "Rules for repeat findings"} {
			if !strings.Contains(critic.prompts[1], want) {
				t.Errorf("round-two prompt missing %q", want)
			}
		}
	})
}

func TestRevisePrompt_ForbidsHedgingAndEmptyOutput(t *testing.T) {
	out := revisePrompt(longDraft("draft"), Critique{Blocking: []string{"wrong fact"}})
	for _, want := range []string{"Hedging is not a fix", "pending verification", "standalone document", "empty response"} {
		if !strings.Contains(out, want) {
			t.Errorf("revise prompt missing %q", want)
		}
	}
}

func TestDraftPrompt_ForbidsInventedIdentifiers(t *testing.T) {
	out := draftPrompt("query")
	for _, want := range []string{"Do not invent identifiers", "model names", "commit hashes", "pending verification"} {
		if !strings.Contains(out, want) {
			t.Errorf("draft prompt missing %q", want)
		}
	}
}

func TestRenderBrief_Dissent(t *testing.T) {
	t.Run("unresolved blocking", func(t *testing.T) {
		out := RenderBrief(&Brief{
			Drafts:    []string{"selected draft"},
			Critiques: []Critique{{Blocking: []string{"the unresolved fact"}}},
		})
		for _, want := range []string{"Unresolved Objections", "the unresolved fact"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered brief missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("zero blocking has no dissent sections", func(t *testing.T) {
		out := RenderBrief(&Brief{Drafts: []string{"draft"}, Critiques: []Critique{{}}})
		for _, unwanted := range []string{"Unresolved Objections", "Unresolved Concerns"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("rendered brief unexpectedly contains %q:\n%s", unwanted, out)
			}
		}
	})

	t.Run("out of range final falls back to last", func(t *testing.T) {
		out := RenderBrief(&Brief{
			Final:     99,
			Drafts:    []string{"first draft", "last draft"},
			Critiques: []Critique{{Blocking: []string{"first"}}, {Blocking: []string{"last"}}},
		})
		if !strings.Contains(out, "last draft") || strings.Contains(out, "first draft\n\n---") {
			t.Errorf("out-of-range Final did not render last draft:\n%s", out)
		}
	})

	t.Run("selection line only for non-last final", func(t *testing.T) {
		for _, tt := range []struct {
			name  string
			final int
			want  bool
		}{
			{name: "selected earlier draft", final: 0, want: true},
			{name: "selected last draft", final: 1, want: false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				out := RenderBrief(&Brief{
					Final:     tt.final,
					Drafts:    []string{"first draft", "last draft"},
					Critiques: []Critique{{Blocking: []string{"a"}}, {Blocking: []string{"b", "c"}}},
				})
				if got := strings.Contains(out, "_Selected round"); got != tt.want {
					t.Errorf("selection line present = %v, want %v:\n%s", got, tt.want, out)
				}
			})
		}
	})
}

func TestExtractURLs(t *testing.T) {
	body := `Source: https://example.com/foo and also https://example.org/bar.
Visit http://nope.test/baz too.
Duplicate https://example.com/foo should not appear twice.`
	got := ExtractURLs(body)
	if len(got) != 3 {
		t.Errorf("want 3 unique URLs, got %d: %v", len(got), got)
	}
}

func TestChaseSources_SummarizesEachURL(t *testing.T) {
	// fakeSummarizer returns a deterministic summary per URL.
	fake := func(ctx context.Context, url string) (string, error) {
		return "summary of " + url, nil
	}
	urls := []string{"https://a.test", "https://b.test"}
	got, err := ChaseSources(context.Background(), urls, fake, progress.Quiet())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d sources, want 2", len(got))
	}
	if got[0].URL != "https://a.test" || !strings.Contains(got[0].Summary, "summary of") {
		t.Errorf("source 0 unexpected: %+v", got[0])
	}
}

func TestChaseSources_NarratesPerURL(t *testing.T) {
	// stub summarizer: returns error for URLs containing "bad", summary otherwise.
	stub := func(ctx context.Context, url string) (string, error) {
		if strings.Contains(url, "bad") {
			return "", errors.New("connection refused")
		}
		return "summary of " + url + " (123 chars)", nil
	}

	var buf bytes.Buffer
	prog := progress.New(&buf, false, false)

	urls := []string{"https://good.test/page", "https://bad.test/page", "https://also-good.test/page"}
	got, err := ChaseSources(context.Background(), urls, stub, prog)
	if err != nil {
		t.Fatal(err)
	}

	// Verify returned sources are correct.
	if len(got) != 3 {
		t.Fatalf("got %d sources, want 3", len(got))
	}
	if !strings.Contains(got[1].Summary, "(failed to summarize:") {
		t.Errorf("bad URL source should have failure summary, got %q", got[1].Summary)
	}
	if !strings.Contains(got[0].Summary, "summary of") {
		t.Errorf("good URL source[0] should have summary, got %q", got[0].Summary)
	}
	if !strings.Contains(got[2].Summary, "summary of") {
		t.Errorf("good URL source[2] should have summary, got %q", got[2].Summary)
	}

	out := buf.String()

	// Progress buffer should contain a "[1/" line (per-URL stage).
	if !strings.Contains(out, "[1/") {
		t.Errorf("expected '[1/' in progress output, got:\n%s", out)
	}
	// Should mention the failed URL.
	if !strings.Contains(out, "bad.test") {
		t.Errorf("expected bad URL to appear in progress output, got:\n%s", out)
	}
	// Should contain the final summary stage.
	if !strings.Contains(out, "Source chase complete") {
		t.Errorf("expected 'Source chase complete' in progress output, got:\n%s", out)
	}
	// Should report 2 succeeded, 1 failed.
	if !strings.Contains(out, "2 succeeded") {
		t.Errorf("expected '2 succeeded' in progress output, got:\n%s", out)
	}
	if !strings.Contains(out, "1 failed") {
		t.Errorf("expected '1 failed' in progress output, got:\n%s", out)
	}
}

func TestAgySummarizer_FetchFailureDoesNotInvokeAgy(t *testing.T) {
	// .invalid is an RFC 2606 reserved TLD: DNS resolution deterministically
	// fails, so curl fails without any real network dependency — while
	// hostBlocked still allows the URL (public-looking https host), so this
	// exercises the genuine curl-failure branch, not the SSRF short-circuit.
	const fixture = "https://curl-must-fail.invalid/page"
	if hostBlocked(fixture) {
		t.Fatalf("fixture %q must pass hostBlocked so the test reaches curl", fixture)
	}
	called := 0
	stubAgy := &fakeChan{responses: []string{"agy would have hallucinated this"}}
	wrappedAgy := &countingChannel{inner: stubAgy, count: &called}
	summarize := AgySummarizer(wrappedAgy)
	got, err := summarize(context.Background(), fixture)
	if err != nil {
		// Either error or graceful-degrade string is fine; just don't hallucinate.
	}
	if called != 0 {
		t.Errorf("agy.Send must not be invoked when curl fails; got %d calls. Returned: %q", called, got)
	}
	if !strings.Contains(strings.ToLower(got), "fetch failed") && err == nil {
		t.Errorf("expected 'fetch failed' marker or non-nil err, got %q", got)
	}
}

func TestAgySummarizer_BlockedHostSkipsWithoutFetch(t *testing.T) {
	// Loopback host: the hostBlocked SSRF guard must short-circuit before
	// curl runs, returning the "skipped" marker and never invoking agy.Send.
	called := 0
	stubAgy := &fakeChan{responses: []string{"agy would have hallucinated this"}}
	wrappedAgy := &countingChannel{inner: stubAgy, count: &called}
	summarize := AgySummarizer(wrappedAgy)
	got, err := summarize(context.Background(), "http://127.0.0.1:1/styx-blocked-host-test")
	if err != nil {
		t.Fatalf("blocked host should degrade gracefully, got err: %v", err)
	}
	if called != 0 {
		t.Errorf("agy.Send must not be invoked for a blocked host; got %d calls. Returned: %q", called, got)
	}
	if !strings.HasPrefix(got, "skipped ") || !strings.Contains(got, "private/non-http host") {
		t.Errorf("expected 'skipped <url>: private/non-http host' marker, got %q", got)
	}
}

func TestCurlFetch_RefusesRedirects(t *testing.T) {
	// hostBlocked only vets the initial URL, so a page that 302s to a
	// private/loopback/link-local host (e.g. the AWS metadata service or a
	// local ollama) must not be silently followed. Both servers here are
	// loopback, so we call curlFetch directly rather than going through
	// AgySummarizer/hostBlocked (which would short-circuit the loopback
	// entry URL before curl ever ran).
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.Write([]byte("should never be fetched"))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	body, err := curlFetch(context.Background(), redirector.URL)
	if err == nil {
		t.Fatalf("expected curlFetch to fail when the server responds with a redirect, got body %q", body)
	}
	if targetHit {
		t.Errorf("curl followed the redirect to the target server; a redirect must never be followed since hostBlocked only vets the initial URL")
	}
}

func TestLoop_EmitsRoundProgress(t *testing.T) {
	// drafter: initial draft then a revised draft.
	drafter := &fakeChan{responses: []string{longDraft("draft 1"), longDraft("draft 2 revised")}}
	// critic: first round has findings (forces a revise), second converges.
	critic := &fakeChan{responses: []string{
		`{"blocking":["missing context"],"important":["weak evidence"],"nits":[]}`,
		`{"blocking":[],"important":[],"nits":[]}`,
	}}

	var buf bytes.Buffer
	prog := progress.New(&buf, false, false)
	b, err := Loop(context.Background(), "test query", drafter, critic, prog)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "converged" {
		t.Errorf("Status = %q, want converged", b.Status)
	}

	out := buf.String()
	if !strings.Contains(out, "drafting initial response") {
		t.Errorf("expected 'drafting initial response' in progress output, got:\n%s", out)
	}
	if !strings.Contains(out, "critiquing draft") {
		t.Errorf("expected 'critiquing draft' in progress output, got:\n%s", out)
	}
}

// countingChannel wraps a Channel and counts how many Send calls it gets.
type countingChannel struct {
	inner Channel
	count *int
}

func (c *countingChannel) Send(ctx context.Context, prompt string) (string, error) {
	*c.count++
	return c.inner.Send(ctx, prompt)
}
