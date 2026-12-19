package memory

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

func TestStoreAddAndAll(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	id, err := s.Add(ctx, Item{
		Kind:      KindDecision,
		Text:      "use sqlite for memory",
		Source:    "thread/claude",
		Embedding: []float32{0.1, -0.5, 0.25},
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if id <= 0 {
		t.Errorf("Add returned id %d, want > 0", id)
	}

	items, err := s.All(ctx)
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("All returned %d items, want 1", len(items))
	}
	got := items[0]
	if got.Kind != KindDecision || got.Text != "use sqlite for memory" || got.Source != "thread/claude" {
		t.Errorf("round-trip mismatch: %+v", got)
	}
	want := []float32{0.1, -0.5, 0.25}
	if len(got.Embedding) != len(want) {
		t.Fatalf("embedding len %d, want %d", len(got.Embedding), len(want))
	}
	for i := range want {
		if math.Abs(float64(got.Embedding[i]-want[i])) > 1e-6 {
			t.Errorf("embedding[%d] = %v, want %v", i, got.Embedding[i], want[i])
		}
	}
	if got.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}
}

func TestVecEncodeDecodeRoundTrip(t *testing.T) {
	in := []float32{1.5, -2.25, 0, 3.14159}
	out := decodeVec(encodeVec(in))
	if len(out) != len(in) {
		t.Fatalf("len %d, want %d", len(out), len(in))
	}
	for i := range in {
		if in[i] != out[i] {
			t.Errorf("[%d] = %v, want %v", i, out[i], in[i])
		}
	}
}

func TestStoreProvenanceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.Add(ctx, Item{
		Kind: KindRoutingPreference, Text: "codex for reviews",
		Project: "styx", Scope: "reviews", Confidence: 0.6, Embedding: []float32{0.1},
	}); err != nil {
		t.Fatal(err)
	}
	items, err := s.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items", len(items))
	}
	it := items[0]
	if it.Project != "styx" || it.Scope != "reviews" || it.Confidence != 0.6 {
		t.Errorf("provenance round-trip = %+v", it)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "mem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTopByKindRanksByConfidenceAndRecency(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	// Same kind, different confidence: higher confidence wins at equal age.
	lo, err := s.Add(ctx, Item{Kind: KindUserPreference, Text: "low", Confidence: 0.3, Embedding: []float32{1}})
	if err != nil {
		t.Fatal(err)
	}
	hi, err := s.Add(ctx, Item{Kind: KindUserPreference, Text: "high", Confidence: 0.9, Embedding: []float32{1}})
	if err != nil {
		t.Fatal(err)
	}
	// A different kind never leaks in.
	if _, err := s.Add(ctx, Item{Kind: KindRoutingPreference, Text: "other kind", Confidence: 1, Embedding: []float32{1}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TopByKind(ctx, KindUserPreference, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != hi || got[1].ID != lo {
		t.Fatalf("want [high low], got %+v", got)
	}
	// k truncates.
	one, _ := s.TopByKind(ctx, KindUserPreference, 1)
	if len(one) != 1 || one[0].Text != "high" {
		t.Fatalf("k=1 must keep the best, got %+v", one)
	}
}

func TestDelete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id, err := s.Add(ctx, Item{Kind: KindRoutingPreference, Text: "codex implements", Embedding: []float32{1}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	items, err := s.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("deleted item must be gone, got %+v", items)
	}
	if err := s.Delete(ctx, 999); err == nil {
		t.Fatal("deleting an unknown id must error (prefs forget must not lie)")
	}
}
