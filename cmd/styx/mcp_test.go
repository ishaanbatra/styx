package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/budget"
	"github.com/ishaanbatra/styx/internal/channel"
	"github.com/ishaanbatra/styx/internal/config"
	"github.com/ishaanbatra/styx/internal/mcpserver"
	"github.com/ishaanbatra/styx/internal/memory"
)

func testTracker(t *testing.T) *budget.Tracker {
	t.Helper()
	tr, err := budget.New(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func TestHandleBudgetStatus_AllChannels(t *testing.T) {
	tr := testTracker(t)
	out, err := handleBudgetStatus(context.Background(), tr, budgetStatusArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 5 {
		t.Fatalf("want 5 channels, got %d", len(out))
	}
}

func TestHandleBudgetStatus_SingleChannel(t *testing.T) {
	tr := testTracker(t)
	out, err := handleBudgetStatus(context.Background(), tr, budgetStatusArgs{Channel: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Channel != "claude" {
		t.Fatalf("want [claude], got %+v", out)
	}
}

func TestBudgetSnapshotFor_StaleOnError(t *testing.T) {
	tr := testTracker(t)
	tr.Close() // closing the tracker forces State() to error
	snap := budgetSnapshotFor(context.Background(), tr, "codex")
	if !snap.Stale {
		t.Fatal("expected Stale=true after tracker closed")
	}
	if snap.Channel != "codex" {
		t.Fatalf("channel = %q, want codex", snap.Channel)
	}
}

func TestHandleChannelHealth_AllAndSingle(t *testing.T) {
	tr := testTracker(t)
	ctx := context.Background()
	for _, kind := range []string{"5xx", "5xx", "killed"} {
		if err := tr.Record(ctx, budget.Event{Channel: "claude", Verb: "plan", Success: false, ErrorKind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := handleChannelHealth(ctx, tr, channelHealthArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(defaultChannelNames) {
		t.Fatalf("got %d channels, want %d", len(all), len(defaultChannelNames))
	}
	var claude *channelHealthResult
	for i := range all {
		if all[i].Channel == "claude" {
			claude = &all[i]
		}
	}
	if claude == nil || !claude.CircuitOpen || claude.FailuresRecent != 3 ||
		claude.ErrorKinds["server"] != 2 || claude.ErrorKinds["killed"] != 1 {
		t.Fatalf("claude health wrong: %+v", claude)
	}

	one, err := handleChannelHealth(ctx, tr, channelHealthArgs{Channel: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || one[0].Channel != "codex" || one[0].CircuitOpen {
		t.Fatalf("single-channel health wrong: %+v", one)
	}
}

// syncBuffer is a concurrency-safe bytes.Buffer. Since Task 1
// (concurrent tools/call), a Serve response can land while the test's input
// writer is still running on another goroutine, so tests that peek at
// output before Serve returns need a safe accessor.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMCPTools_EndToEndChannelHealth(t *testing.T) {
	tr := testTracker(t)
	a := &app{tracker: tr}
	srv := mcpserver.New("styx", "test", mcpTools(a))

	// channel_health's handler runs a real, ctx-aware sqlite query. Since
	// Task 1, tools/call runs on its own goroutine and EOF cancels every
	// in-flight call, so writing the whole script and closing the reader
	// immediately (as a plain strings.Reader would) races the dispatched
	// goroutine and can cancel the query before it starts — a real host's
	// stdin pipe would instead block until it actually disconnects. Model
	// that here with io.Pipe: keep it open until the response is observed,
	// then close it (EOF) to let Serve return.
	pr, pw := io.Pipe()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), pr, out) }()

	go func() {
		for _, line := range []string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"channel_health","arguments":{}}}`,
		} {
			if _, err := io.WriteString(pw, line+"\n"); err != nil {
				return
			}
		}
	}()

	deadline := time.After(5 * time.Second)
	for !strings.Contains(out.String(), `"id":2`) {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for channel_health response")
		case <-time.After(time.Millisecond):
		}
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The tools/call payload is JSON-marshaled and then embedded as a "text"
	// string field, so the outer encoder escapes its quotes (e.g. \"circuit_open\").
	// Match the bare field name, consistent with TestMCPTools_EndToEndRoute's
	// same workaround for tool-call (not tools/list) output.
	s := out.String()
	if !strings.Contains(s, "circuit_open") || !strings.Contains(s, "error_kinds") {
		t.Fatalf("channel_health output missing fields:\n%s", s)
	}
}

func TestResolveProjectStrict_Errors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if _, err := resolveProjectStrict(""); err == nil {
		t.Fatal("empty project accepted; want required-error")
	}
	_, err := resolveProjectStrict("definitely-not-a-registered-project")
	if err == nil || !strings.Contains(err.Error(), "unknown project") {
		t.Fatalf("unknown project err = %v, want 'unknown project'", err)
	}
	var ce *channel.ClassifiedError
	if !errors.As(err, &ce) {
		t.Fatalf("err not classified: %v", err)
	}
}

// fakeEmb returns a fixed vector, or an error to simulate ollama-down.
type fakeEmb struct {
	vec []float32
	err error
}

func (f fakeEmb) Embed(ctx context.Context, text string) ([]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.vec, nil
}

func TestHandleRecall_HitAndOllamaDownLoud(t *testing.T) {
	ctx := context.Background()
	proj := config.Project{ID: "demo", Name: "demo"}
	ps, err := memory.Open(filepath.Join(t.TempDir(), "demo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	gs, err := memory.Open(filepath.Join(t.TempDir(), "global.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer gs.Close()
	if _, err := ps.Add(ctx, memory.Item{Kind: memory.KindDecision, Text: "use codex as implementer", Confidence: 1, Embedding: []float32{1, 0, 0}}); err != nil {
		t.Fatal(err)
	}

	// normal hit: query vector aligned with the stored item.
	ok := fakeEmb{vec: []float32{1, 0, 0}}
	res, err := handleRecall(ctx, proj, ok, ps, gs, recallArgs{Project: "demo", Query: "who implements", K: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Text != "use codex as implementer" {
		t.Fatalf("recall hit wrong: %+v", res.Hits)
	}

	// ollama down: loud classified error, never empty-as-success.
	down := fakeEmb{err: errors.New(`embed call: Post "http://localhost:11434/api/embed": dial tcp: connect: connection refused`)}
	_, err = handleRecall(ctx, proj, down, ps, gs, recallArgs{Project: "demo", Query: "who implements"})
	if err == nil {
		t.Fatal("ollama-down returned nil error (empty-as-success)")
	}
	if !strings.Contains(err.Error(), "recall unavailable") {
		t.Fatalf("recall error not loud: %v", err)
	}
	var ce *channel.ClassifiedError
	if !errors.As(err, &ce) {
		t.Fatalf("recall error not classified: %v", err)
	}
}

func TestHandleRecall_QueryRequired(t *testing.T) {
	ps, _ := memory.Open(filepath.Join(t.TempDir(), "p.db"))
	defer ps.Close()
	gs, _ := memory.Open(filepath.Join(t.TempDir(), "g.db"))
	defer gs.Close()
	_, err := handleRecall(context.Background(), config.Project{Name: "p"}, fakeEmb{vec: []float32{1}}, ps, gs, recallArgs{Project: "p", Query: ""})
	if err == nil {
		t.Fatal("empty query accepted")
	}
}

type preloadRoundTripFunc func(*http.Request) (*http.Response, error)

func (f preloadRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPreloadOllamaModelsPolicy(t *testing.T) {
	tests := []struct {
		name       string
		preload    bool
		keepAlive  string
		wantModels []string
	}{
		{
			name:      "disabled makes no requests",
			preload:   false,
			keepAlive: "5m",
		},
		{
			name:       "enabled warms both models with configured residency",
			preload:    true,
			keepAlive:  "17m",
			wantModels: []string{"brain-model", "embed-model"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests []map[string]any
			client := &http.Client{Transport: preloadRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/generate" {
					t.Errorf("path = %q, want /api/generate", r.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode preload request: %v", err)
				}
				requests = append(requests, body)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			})}

			a := &app{routing: config.Routing{
				Brain:  config.BrainConfig{Model: "brain-model", EmbedModel: "embed-model"},
				Ollama: config.OllamaConfig{KeepAlive: tt.keepAlive, PreloadModels: tt.preload},
			}}
			preloadOllamaModelsAt(a, "http://ollama.test", client)

			if len(requests) != len(tt.wantModels) {
				t.Fatalf("request count = %d, want %d", len(requests), len(tt.wantModels))
			}
			for i, wantModel := range tt.wantModels {
				if requests[i]["model"] != wantModel {
					t.Errorf("request %d model = %v, want %q", i, requests[i]["model"], wantModel)
				}
				if requests[i]["keep_alive"] != tt.keepAlive {
					t.Errorf("request %d keep_alive = %v, want configured %q", i, requests[i]["keep_alive"], tt.keepAlive)
				}
			}
		})
	}
}
