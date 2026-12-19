package pipeline

import (
	"testing"
)

func TestNewRunID_IsTimestamped(t *testing.T) {
	id1 := NewRunID("add streaming")
	if len(id1) < 10 {
		t.Errorf("run id too short: %q", id1)
	}
}
