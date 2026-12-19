package signals

import (
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ishaanbatra/styx/internal/config"
)

func TestExtract(t *testing.T) {
	cases := []struct {
		name string
		verb string
		args []string
		proj config.Project
		want []string
	}{
		{
			name: "pr-title-clerical",
			verb: "pr.title",
			args: []string{"fix a typo in the readme"},
			proj: config.Project{Language: "python"},
			want: []string{"clerical", "lang:python"},
		},
		{
			name: "unknown-verb-language-only",
			verb: "other",
			args: nil,
			proj: config.Project{Language: "typescript"},
			want: []string{"lang:typescript"},
		},
		{
			name: "complex-keyword-any-verb",
			verb: "other",
			args: []string{"Refactor the auth middleware"},
			proj: config.Project{},
			want: []string{"complex"},
		},
		{
			name: "complex-pr-drafting-raises-floor",
			verb: "pr.body",
			args: []string{"refactor the auth middleware"},
			proj: config.Project{Language: "go"},
			want: []string{"clerical", "complex", "lang:go"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Extract(c.verb, c.args, c.proj)
			sort.Strings(got)
			sort.Strings(c.want)
			if diff := cmp.Diff(c.want, got); diff != "" {
				t.Errorf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
