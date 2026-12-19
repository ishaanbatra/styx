// Package pipeline holds the run record shared by ship and PR drafting: the
// State a publication reads its goal, branch, and test/review stage outcomes
// from, plus run-id minting for usage attribution. The staged `styx auto`
// runner that once produced these records is gone; ship builds a State
// directly and PR drafting renders whatever stage evidence it carries.
package pipeline

import (
	"regexp"
	"strings"
	"time"
)

// Status values for a run.
const (
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusPaused    = "paused"
	StatusFailed    = "failed"
)

// Stage status values.
const (
	StagePending   = "pending"
	StageRunning   = "running"
	StageCompleted = "completed"
	StageFailed    = "failed"
	StageSkipped   = "skipped"
)

// StateVersion is the current state.json schema version. Old files (no version
// key) load as version 0 and are normalized on read; the field is additive.
const StateVersion = 1

// State is one run's record: what was asked, on which branch, and how each
// stage ended.
type State struct {
	RunID        string    `json:"run_id"`
	Version      int       `json:"version,omitempty"`
	Goal         string    `json:"goal"`
	StartedAt    time.Time `json:"started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Status       string    `json:"status"`
	CurrentStage int       `json:"current_stage"`
	Branch       string    `json:"branch"`
	Stages       []Stage   `json:"stages"`
	Failures     []string  `json:"failures,omitempty"`
}

// Stage tracks one step of the pipeline.
type Stage struct {
	ID            int       `json:"id"`
	Name          string    `json:"name"`
	Status        string    `json:"status"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	EndedAt       time.Time `json:"ended_at,omitempty"`
	Artifact      string    `json:"artifact,omitempty"`
	Commits       []string  `json:"commits,omitempty"`
	Attempts      int       `json:"attempts,omitempty"`
	SkippedReason string    `json:"skipped_reason,omitempty"`
}

// NewRunID returns a fresh run id: YYYYMMDD-HHMMSS-<goal-slug>.
func NewRunID(goal string) string {
	stamp := time.Now().UTC().Format("20060102-150405")
	return stamp + "-" + slug(goal)
}

// NewState returns an empty State with the standard 7-stage scaffold.
func NewState(runID, goal string) *State {
	return &State{
		RunID:     runID,
		Version:   StateVersion,
		Goal:      goal,
		StartedAt: time.Now().UTC(),
		Status:    StatusRunning,
		Branch:    "styx/" + runID,
		Stages: []Stage{
			{ID: 1, Name: "research", Status: StagePending},
			{ID: 2, Name: "intel", Status: StagePending},
			{ID: 3, Name: "plan", Status: StagePending},
			{ID: 4, Name: "execute", Status: StagePending},
			{ID: 5, Name: "test", Status: StagePending},
			{ID: 6, Name: "review", Status: StagePending},
			{ID: 7, Name: "ship", Status: StagePending},
		},
		CurrentStage: 1,
	}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = strings.ToLower(s)
	s = slugRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		s = "run"
	}
	return s
}
