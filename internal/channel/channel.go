// Package channel defines the abstraction every model provider implements
// so the router can treat them interchangeably.
package channel

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Channel is the provider abstraction (Claude, Codex, Antigravity, Ollama, MLX).
type Channel interface {
	Name() string
	Send(ctx context.Context, req Request) (Response, error)
	BudgetState(ctx context.Context) (Budget, error)
}

// Request is a single outbound call.
type Request struct {
	Model       string       // provider-specific identifier ("sonnet-4-6", "qwen2.5-coder:14b")
	Effort      string       // optional reasoning-effort, pass-through to the channel CLI
	System      string       // optional system prompt
	Prompt      string       // user prompt
	Attachments []Attachment // file contents to inline-include
	Interactive bool         // if true, exec interactively (build verb); response will be empty
	WorkingDir  string       // execute relative to this dir (used for interactive verbs)
	ExtraRoots  []string     // additional repo roots, attached via the CLI's --add-dir (cross-repo work)
	Write       bool         // if true, the channel may autonomously edit files / run commands (implement verb)
}

// Attachment is a file the channel should consider as context.
type Attachment struct {
	Path string
	Mime string // e.g. "text/markdown"; optional
}

// Response is the channel's reply.
type Response struct {
	Text         string
	EstTokensIn  int
	EstTokensOut int
}

// Budget is the channel's current spend posture.
type Budget struct {
	UsedPct       float64
	LimitHit      bool
	CooldownUntil time.Time
}

// ErrorKind classifies a Send error for telemetry. Channels SHOULD wrap their
// errors so the router can call ErrorKind(err) to label them.
type ErrorKindLabel string

const (
	ErrKindTimeout     ErrorKindLabel = "timeout"
	ErrKindKilled      ErrorKindLabel = "killed"
	ErrKindMemPressure ErrorKindLabel = "mem-pressure"
	ErrKindRateLimit   ErrorKindLabel = "429"
	ErrKindServer      ErrorKindLabel = "5xx"
	ErrKindOther       ErrorKindLabel = "other"
)

var standalone429 = regexp.MustCompile(`(^|[^[:alnum:]_])429($|[^[:alnum:]_])`)

// ClassifiedError lets channels emit a structured error kind.
type ClassifiedError struct {
	Kind ErrorKindLabel
	Err  error
}

func (c *ClassifiedError) Error() string { return c.Err.Error() }
func (c *ClassifiedError) Unwrap() error { return c.Err }

// ClassifyExecError classifies a subprocess failure from cliName. A process
// killed after its context expires is a timeout; a signal kill while the
// context is still live came from outside styx and is reported as killed.
func ClassifyExecError(ctx context.Context, err error, cliName string) error {
	if errors.Is(err, exec.ErrNotFound) {
		message := fmt.Sprintf("%s CLI not found on PATH", cliName)
		if cliName == "agy" {
			message += " (install: curl -fsSL https://antigravity.google/cli/install.sh | bash)"
		}
		return &ClassifiedError{Kind: ErrKindOther, Err: fmt.Errorf("%s: %w", message, err)}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ctx.Err() != nil {
			// No kill signals on Windows: a dead context is the timeout
			// signature there (exec.CommandContext killed the child).
			return &ClassifiedError{Kind: ErrKindTimeout, Err: fmt.Errorf("%w (context: %v)", err, ctx.Err())}
		}
		if KilledBySignal(ee) {
			return &ClassifiedError{Kind: ErrKindKilled, Err: err}
		}
		stderr := strings.TrimSpace(string(ee.Stderr))
		exitErr := fmt.Errorf("%s exited %d: %s", cliName, ee.ExitCode(), stderr)
		if looksRateLimited(stderr) {
			return &ClassifiedError{Kind: ErrKindRateLimit, Err: exitErr}
		}
		return &ClassifiedError{Kind: ErrKindOther, Err: exitErr}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &ClassifiedError{Kind: ErrKindTimeout, Err: err}
	}
	return &ClassifiedError{Kind: ErrKindOther, Err: err}
}

// looksRateLimited is a best-effort matcher pending capture of real CLI stderr
// from each provider.
func looksRateLimited(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, phrase := range []string{
		"rate limit",
		"rate-limit",
		"too many requests",
		"quota exceeded",
		"usage limit",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return standalone429.MatchString(lower)
}
