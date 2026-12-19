package main

// cliCard records what `styx doctor` expects of one dispatchable CLI's
// surface, so a CLI update that drops a flag styx relies on is caught at
// preflight instead of mid-dispatch.
type cliCard struct {
	Bin           string   // binary to probe on PATH
	ExpectedFlags []string // doctor checks --help contains each of these; a non-dashed entry (e.g. "exec") is a subcommand and later flags are also matched against `bin sub --help`
	ResumeProbe   string   // substring of --help proving session-resume support; "" = none
}

// cliCards is the curated capability set, one per subprocess channel. Ollama
// has no binary surface here: doctor probes it over HTTP.
var cliCards = []cliCard{
	{
		Bin:           "claude",
		ExpectedFlags: []string{"--resume", "--output-format", "--model", "--add-dir", "--dangerously-skip-permissions"},
		ResumeProbe:   "--resume",
	},
	{
		Bin:           "codex",
		ExpectedFlags: []string{"exec", "--model", "--add-dir", "--json"},
		ResumeProbe:   "resume",
	},
	{
		Bin:           "agy",
		ExpectedFlags: []string{"-p", "--add-dir"},
		// agy has --continue/--conversation <id> but never surfaces conversation IDs in --print output (google-antigravity/antigravity-cli#7) — headless resume stays impossible; styx-maintained summaries remain correct until that lands.
		ResumeProbe: "", // no known resume support; doctor reports degraded mode
	},
}
