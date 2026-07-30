package agent

// Host-session sensing: the host CLIs keep their own on-disk session records
// (claude: project transcripts under ~/.claude/projects; codex: rollout files
// under ~/.codex/sessions), and those records are the ground truth for what
// model a turn actually used and how full the session's context window
// really is. Styx's own per-turn token sums drift (cumulative usage,
// cache-read inflation), which is how thread_status once reported >2000%
// context — so status surfaces read the host's numbers when available and
// fall back to the meter only when they aren't.

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
)

// HostSession is what a host CLI's own session records report.
type HostSession struct {
	Model         string // the model the CLI actually used ("" if unrecorded)
	ContextTokens int    // current context size as the host measures it
	ContextWindow int    // host-reported window; 0 = unknown (use adapter's)
}

// CodexHostSession reads the rollout file for sessionID under sessionsDir
// (layout: <dir>/YYYY/MM/DD/rollout-<ts>-<session-id>.jsonl). Model comes
// from the last turn_context, context size from the last token_count's
// last_token_usage (input already includes cached reads) plus output, and
// the window from the last task_started event.
func CodexHostSession(sessionsDir, sessionID string) (HostSession, bool) {
	matches, err := filepath.Glob(filepath.Join(sessionsDir, "*", "*", "*", "rollout-*"+sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return HostSession{}, false
	}
	// Multiple matches would mean a session-id collision across days; the
	// lexically last path is the newest (date-ordered layout).
	path := matches[len(matches)-1]

	type rolloutLine struct {
		Type    string `json:"type"`
		Payload struct {
			Type               string `json:"type"`
			Model              string `json:"model"`
			ModelContextWindow int    `json:"model_context_window"`
			Info               struct {
				LastTokenUsage struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"last_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	var hs HostSession
	found := false
	scan := func(line []byte) {
		var l rolloutLine
		if json.Unmarshal(line, &l) != nil {
			return
		}
		switch {
		case l.Type == "turn_context" && l.Payload.Model != "":
			hs.Model = l.Payload.Model
			found = true
		case l.Type == "event_msg" && l.Payload.Type == "task_started" && l.Payload.ModelContextWindow > 0:
			hs.ContextWindow = l.Payload.ModelContextWindow
			found = true
		case l.Type == "event_msg" && l.Payload.Type == "token_count":
			u := l.Payload.Info.LastTokenUsage
			if u.InputTokens > 0 {
				hs.ContextTokens = u.InputTokens + u.OutputTokens
				found = true
			}
		}
	}
	if !scanLines(path, scan) || !found {
		return HostSession{}, false
	}
	return hs, true
}

// ClaudeHostSession reads the project transcript for sessionID under
// projectsDir (layout: <dir>/<munged-workdir>/<session-id>.jsonl, where
// claude munges every non-alphanumeric rune of the resolved working
// directory to '-'). When the munged path misses (symlinks, claude's
// long-path hash suffix), the session id is unique enough to find by
// globbing every project dir. Model and context size come from the last
// assistant message's usage: input + cache creation + cache reads + output
// is the conversation as the model sees it.
func ClaudeHostSession(projectsDir, workdir, sessionID string) (HostSession, bool) {
	if resolved, err := filepath.EvalSymlinks(workdir); err == nil {
		workdir = resolved
	}
	path := filepath.Join(projectsDir, claudeProjectDir(workdir), sessionID+".jsonl")
	if _, err := os.Stat(path); err != nil {
		matches, gerr := filepath.Glob(filepath.Join(projectsDir, "*", sessionID+".jsonl"))
		if gerr != nil || len(matches) == 0 {
			return HostSession{}, false
		}
		path = matches[0]
	}

	type transcriptLine struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens              int `json:"input_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				OutputTokens             int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	var hs HostSession
	found := false
	scan := func(line []byte) {
		var l transcriptLine
		if json.Unmarshal(line, &l) != nil {
			return
		}
		if l.Type != "assistant" {
			return
		}
		u := l.Message.Usage
		total := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens + u.OutputTokens
		if total == 0 {
			return
		}
		hs.ContextTokens = total
		if l.Message.Model != "" {
			hs.Model = l.Message.Model
		}
		found = true
	}
	if !scanLines(path, scan) || !found {
		return HostSession{}, false
	}
	return hs, true
}

// CodexRolloutMessages extracts the conversation's user/assistant text from
// a codex rollout file, in order — the raw material for a local-model
// handoff summary (codex has no headless fork, so chat renders the summary
// over the transcript instead of asking the session). Lines are prefixed
// "user:" / "assistant:".
func CodexRolloutMessages(sessionsDir, sessionID string) ([]string, bool) {
	matches, err := filepath.Glob(filepath.Join(sessionsDir, "*", "*", "*", "rollout-*"+sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return nil, false
	}
	path := matches[len(matches)-1]

	type rolloutLine struct {
		Type    string `json:"type"`
		Payload struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"payload"`
	}
	var msgs []string
	scan := func(line []byte) {
		var l rolloutLine
		if json.Unmarshal(line, &l) != nil || l.Type != "event_msg" || l.Payload.Message == "" {
			return
		}
		switch l.Payload.Type {
		case "user_message":
			msgs = append(msgs, "user: "+l.Payload.Message)
		case "agent_message":
			msgs = append(msgs, "assistant: "+l.Payload.Message)
		}
	}
	if !scanLines(path, scan) || len(msgs) == 0 {
		return nil, false
	}
	return msgs, true
}

// CodexSessionsDir is the production location of codex rollout files.
func CodexSessionsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex", "sessions"), nil
}

// HostSessionFor reads the real host record for one CLI's session, resolving
// the CLIs' actual on-disk locations. Only claude and codex keep session
// records; other CLIs report not-found.
func HostSessionFor(cli, workdir, sessionID string) (HostSession, bool) {
	if sessionID == "" {
		return HostSession{}, false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return HostSession{}, false
	}
	switch cli {
	case "claude":
		return ClaudeHostSession(filepath.Join(home, ".claude", "projects"), workdir, sessionID)
	case "codex":
		return CodexHostSession(filepath.Join(home, ".codex", "sessions"), sessionID)
	}
	return HostSession{}, false
}

// claudeNonAlnum matches every rune claude's project-dir munge replaces.
var claudeNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeProjectDir munges a working directory the way claude names its
// per-project transcript folders: every non-alphanumeric rune becomes '-'.
func claudeProjectDir(workdir string) string {
	return claudeNonAlnum.ReplaceAllString(workdir, "-")
}

// scanLines streams a jsonl file line-by-line through fn. False when the
// file cannot be opened OR the scan aborted early (a line past the buffer
// cap): a partial read must report not-found so callers fall back to the
// meter instead of adopting stale mid-file values as host truth.
func scanLines(path string, fn func([]byte)) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		fn(sc.Bytes())
	}
	return sc.Err() == nil
}
