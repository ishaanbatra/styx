package chat

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ishaanbatra/styx/internal/agent"
)

func TestContextPct(t *testing.T) {
	tests := []struct {
		name     string
		turnRun  bool // run one fakeagent turn first (meter 100+20 tokens)
		hostInfo func(cli, workdir, sid string) (agent.HostSession, bool)
		wantPct  float64
		wantOK   bool
	}{
		{
			name:   "no session yet",
			wantOK: false,
		},
		{
			name:    "host records win over the meter",
			turnRun: true,
			hostInfo: func(cli, workdir, sid string) (agent.HostSession, bool) {
				if cli != "claude" || sid != "sid-pct" {
					t.Errorf("hostInfo called with cli=%q sid=%q", cli, sid)
				}
				return agent.HostSession{ContextTokens: 80000, ContextWindow: 200000}, true
			},
			wantPct: 40,
			wantOK:  true,
		},
		{
			name:    "meter fallback when records unreadable",
			turnRun: true,
			hostInfo: func(cli, workdir, sid string) (agent.HostSession, bool) {
				return agent.HostSession{}, false
			},
			// fakeagent meter: 100 in + 20 out over the adapter's 1M window
			wantPct: float64(120) / 1000000 * 100,
			wantOK:  true,
		},
		{
			name:    "host tokens with no window use the adapter's",
			turnRun: true,
			hostInfo: func(cli, workdir, sid string) (agent.HostSession, bool) {
				return agent.HostSession{ContextTokens: 500000}, true
			},
			wantPct: 50,
			wantOK:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FAKEAGENT_SESSION", "sid-pct")
			c := newTestConv(t, Options{Store: testStore(t), Host: "claude",
				Adapter:  &agent.ClaudeAdapter{BinPath: fakeBin(t)},
				HostInfo: tt.hostInfo, Timeout: 10 * time.Second})
			if tt.turnRun {
				if _, err := c.Turn(context.Background(), "hi", nil); err != nil {
					t.Fatalf("Turn: %v", err)
				}
			}
			pct, ok := c.ContextPct()
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && math.Abs(pct-tt.wantPct) > 0.001 {
				t.Errorf("pct = %v, want %v", pct, tt.wantPct)
			}
		})
	}
}
