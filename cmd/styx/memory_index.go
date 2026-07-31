package main

// Best-effort memory indexing of freshly written pipeline artifacts
// (research briefs, ultraFerdDebug reports), used by the conductor's
// pipeline tasks. Failures never block the pipeline that produced the
// artifact.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ishaanbatra/styx/internal/memory"
)

// indexNewestBrief stores the freshest research brief in memory (best-effort).
func indexNewestBrief(ctx context.Context, mem *memory.Store, emb memory.Embedder, dir string) {
	indexNewestArtifact(ctx, mem, emb, dir, "", "pipeline/research:")
}

// indexNewestReport stores the freshest ultraFerdDebug report in memory.
func indexNewestReport(ctx context.Context, mem *memory.Store, emb memory.Embedder, dir string) {
	indexNewestArtifact(ctx, mem, emb, dir, "-report.md", "pipeline/debug:")
}

func indexNewestArtifact(ctx context.Context, mem *memory.Store, emb memory.Embedder, dir, suffix, sourcePrefix string) {
	if mem == nil || emb == nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	var newest os.DirEntry
	var newestTime time.Time
	for _, e := range entries {
		if suffix != "" && !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		if info.ModTime().After(newestTime) {
			newest, newestTime = e, info.ModTime()
		}
	}
	if newest == nil {
		return
	}
	b, err := os.ReadFile(filepath.Join(dir, newest.Name()))
	if err != nil {
		return
	}
	text := string(b)
	if len(text) > 4000 {
		text = text[:4000]
	}
	vec, err := emb.Embed(ctx, text)
	if err != nil {
		return
	}
	_, _ = mem.Add(ctx, memory.Item{
		Kind: memory.KindBrief, Text: text, Source: sourcePrefix + newest.Name(), Embedding: vec,
	})
}
