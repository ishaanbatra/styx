package main

// `styx chat` — the host-sticky conversational front door (Architecture A):
// the user talks to styx, internal/chat drives one persistent claude/codex
// session underneath via headless resume turns, and styx narrates handoffs,
// denials, and host switches. This file is only the terminal frontend; all
// engine behavior lives in internal/chat so the planned GUI can reuse it.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/ishaanbatra/styx/internal/agent"
	"github.com/ishaanbatra/styx/internal/banner"
	"github.com/ishaanbatra/styx/internal/channel"
	"github.com/ishaanbatra/styx/internal/chat"
	"github.com/ishaanbatra/styx/internal/paths"
	"github.com/ishaanbatra/styx/internal/project"
	"github.com/ishaanbatra/styx/internal/target"
)

// hostOnlyCommands maps claude's interactive-only built-in slash commands to
// what styx chat does instead. Custom slash commands are NOT here on
// purpose: they work as plain `-p` prompt text (verified) and pass through.
var hostOnlyCommands = map[string]string{
	"/compact":     "", // "" = styx's own handoff replaces it
	"/config":      "interactive-only in the host CLI",
	"/permissions": "styx mediates: denied claude tools prompt allow once/always/deny; codex writes via /grant writes",
	"/login":       "run `claude` or `codex login` in another terminal",
	"/logout":      "run the host CLI directly",
	"/model":       "set [chat] host/model in routing.toml (identical settings keep the prompt cache warm)",
	"/clear":       "chat conversations are persistent; /switch or delete the thread to start over",
}

func cmdChat(a *app, args ...string) error {
	p, err := resolveChatTarget(args)
	if err != nil {
		return err
	}
	store, err := agent.LoadThreads(chatStoreKey(p))
	if err != nil {
		return fmt.Errorf("open chat threads: %w", err)
	}

	host := a.routing.Chat.Host
	if host == "" {
		host = a.routing.Conductor.Host
	}
	prof, err := loadChatProfile(chatStoreKey(p))
	if err != nil {
		return err
	}
	limits := agentLimits(a.routing)
	och := rawChannel(a.channels["ollama"])
	conv, err := chat.New(chat.Options{
		WorkDir:      p.Path,
		Store:        store,
		Host:         host,
		HandoffPct:   a.routing.Chat.HandoffThresholdPct,
		Timeout:      limits[host].Timeout,
		Stall:        limits[host].Stall,
		SettingsPath: prof.Path(),
		Summarize: func(ctx context.Context, text string) (string, error) {
			resp, serr := och.Send(ctx, channel.Request{Model: a.routing.Brain.Model, Prompt: text})
			return resp.Text, serr
		},
	})
	if err != nil {
		return err
	}

	if isatty.IsTerminal(os.Stdout.Fd()) {
		info := dashboardInfo(a.routing.Tiers, a.routing.Brain.Model, p.Path)
		info.Commands = []banner.Command{
			{Name: "just talk", Desc: "one persistent " + conv.Host() + " session"},
			{Name: "/switch", Desc: "move host, state carries"},
			{Name: "/handoff", Desc: "fresh session, seeded"},
			{Name: "/budget", Desc: "channel usage windows"},
			{Name: "/threads", Desc: "conversation state"},
		}
		info.Recent = storedThreadAges([]project.Project{p}, 3)
		for _, line := range banner.Render(info, bannerWidth(), true) {
			fmt.Println(line)
		}
		fmt.Println()
	}
	fmt.Printf("styx chat — %s on %s · /switch /grant /budget /handoff /threads /quit\n", p.Name, conv.Host())

	in := bufio.NewReader(os.Stdin)
	for {
		fmt.Print("chat› ")
		line, rerr := in.ReadString('\n')
		if rerr != nil {
			fmt.Println()
			return nil
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if quit := chatSlash(a, conv, prof, in, line); quit {
			return nil
		}
	}
}

// chatSlash handles one input line; returns true to quit. Non-command lines
// run a turn.
func chatSlash(a *app, conv *chat.Conversation, prof *chat.Profile, in *bufio.Reader, line string) bool {
	fields := strings.Fields(line)
	switch fields[0] {
	case "/quit", "/exit":
		return true
	case "/switch":
		if len(fields) < 2 {
			fmt.Println("usage: /switch <claude|codex>")
			return false
		}
		runInterruptible(func(ctx context.Context) {
			if err := conv.Switch(ctx, fields[1]); err != nil {
				fmt.Fprintf(os.Stderr, "✗ %v\n", err)
				return
			}
			logStatus("switched to %s — state carried via handoff summary", fields[1])
		})
		return false
	case "/handoff":
		runInterruptible(func(ctx context.Context) {
			if err := conv.Handoff(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "✗ %v\n", err)
				return
			}
			logStatus("handed off — next message starts a fresh %s session, seeded", conv.Host())
		})
		return false
	case "/budget":
		if err := cmdBudget(nil); err != nil {
			fmt.Fprintf(os.Stderr, "✗ %v\n", err)
		}
		return false
	case "/grant":
		if len(fields) < 2 || fields[1] != "writes" {
			fmt.Println("usage: /grant writes  (widens the codex sandbox to workspace-write for this session)")
			return false
		}
		if err := conv.GrantWrites(); err != nil {
			fmt.Fprintf(os.Stderr, "✗ %v\n", err)
			return false
		}
		logStatus("codex sandbox widened to workspace-write for this chat session (not persisted)")
		return false
	case "/threads":
		printChatStatus(conv)
		return false
	case "/rc":
		if !a.routing.Chat.RCEnabled {
			fmt.Println("◆ /rc relay is gated off ([chat] rc_enabled in routing.toml) until the phone-attachment test passes")
			return false
		}
		runInterruptible(func(ctx context.Context) { runRCRelay(ctx, conv) })
		return false
	}
	if strings.HasPrefix(fields[0], "/") {
		if note, known := hostOnlyCommands[fields[0]]; known {
			if note == "" { // /compact -> styx's own handoff
				return chatSlash(a, conv, prof, in, "/handoff")
			}
			fmt.Printf("◆ %s is not available in styx chat — %s\n", fields[0], note)
			return false
		}
		// Unknown slash commands are custom host commands: verified to work
		// as plain prompt text; fall through.
	}
	runInterruptible(func(ctx context.Context) { chatTurn(ctx, conv, prof, in, line) })
	return false
}

// chatTurn runs one turn with streamed rendering, mediates any permission
// denials (allow once / always / deny, then retry on the same session),
// and performs the invisible threshold handoff.
func chatTurn(ctx context.Context, conv *chat.Conversation, prof *chat.Profile, in *bufio.Reader, msg string) {
	res, err := conv.Turn(ctx, msg, printChatEvent)
	// A retry re-sends the same message on the same session: the transcript
	// already holds the denied attempt, so the model continues rather than
	// restarting. Bounded — new denials can only prompt maxMediationRounds
	// times before the remainder is narrated as denied.
	for rounds := 0; err == nil && len(res.Denials) > 0 && rounds < maxMediationRounds; rounds++ {
		reverts, granted := mediateDenials(conv, prof, in, res.Denials)
		if !granted {
			break
		}
		logStatus("retrying with granted permissions")
		res, err = conv.Turn(ctx, msg, printChatEvent)
		for _, revert := range reverts {
			if rerr := revert(); rerr != nil {
				logStatus("revert once-grant: %v", rerr)
			}
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "✗ interrupted")
		} else {
			fmt.Fprintf(os.Stderr, "✗ %v\n", err)
		}
		return
	}
	for _, d := range res.Denials {
		logStatus("%s wanted to run %s — denied", conv.Host(), d)
	}
	if pct, need := conv.NeedsHandoff(); need {
		if herr := conv.Handoff(ctx); herr != nil {
			logStatus("context %.0f%% but handoff failed: %v", pct, herr)
			return
		}
		logStatus("context %.0f%% — handed off to a fresh %s session", pct, conv.Host())
	}
}

// maxMediationRounds bounds grant->retry cycles per user message; denials
// still standing afterwards are narrated, not re-prompted.
const maxMediationRounds = 3

// mediateDenials prompts allow once / always / deny for each denied tool
// call and applies grants to the profile. Returns the once-grant reverts
// (run after the retry) and whether anything was granted.
func mediateDenials(conv *chat.Conversation, prof *chat.Profile, in *bufio.Reader, denials []agent.Denial) (reverts []func() error, granted bool) {
	for _, d := range denials {
		fmt.Printf("⚠ %s wants to run %s — allow once / always / deny? [o/a/D]: ", conv.Host(), d)
		line, err := in.ReadString('\n')
		if err != nil {
			return reverts, granted // EOF: leave remaining denials denied
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a", "always":
			if err := prof.AllowAlways(d.Rule()); err != nil {
				fmt.Fprintf(os.Stderr, "✗ %v\n", err)
				continue
			}
			granted = true
		case "o", "once":
			revert, err := prof.AllowOnce(d.Rule())
			if err != nil {
				fmt.Fprintf(os.Stderr, "✗ %v\n", err)
				continue
			}
			reverts = append(reverts, revert)
			granted = true
		}
	}
	return reverts, granted
}

// loadChatProfile opens the conversation's claude permission profile under
// the styx state dir, keyed like the thread store.
func loadChatProfile(key string) (*chat.Profile, error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	return chat.LoadProfile(filepath.Join(stateDir, "chat", key+".settings.json"))
}

// printChatEvent renders one streamed event. Final result text already
// streamed as EventText on both hosts; EventResult prints nothing.
func printChatEvent(e agent.Event) {
	switch e.Type {
	case agent.EventText:
		fmt.Println(e.Text)
	case agent.EventTool:
		if e.Text != "" {
			fmt.Printf("· %s: %s\n", e.Tool, e.Text)
		} else {
			fmt.Printf("· %s\n", e.Tool)
		}
	}
}

func printChatStatus(conv *chat.Conversation) {
	line := fmt.Sprintf("→ chat on %s", conv.Host())
	if sid := conv.SessionID(); sid != "" {
		line += " · session " + sid
	} else {
		line += " · no live session (starts on next message)"
	}
	if pct, ok := conv.ContextPct(); ok {
		line += fmt.Sprintf(" · context %.0f%%", pct)
	}
	fmt.Println(line)
}

// runInterruptible scopes one action to a Ctrl-C-cancelable context, so an
// interrupt kills the in-flight turn, not the chat.
func runInterruptible(fn func(ctx context.Context)) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fn(ctx)
}

// resolveChatTarget mirrors the launch path: explicit repo alias first,
// cwd-anchored resolution otherwise, and — like the conductor — a plain
// directory outside any git repo still chats (codex gets
// --skip-git-repo-check; claude never cared).
func resolveChatTarget(args []string) (project.Project, error) {
	if len(args) > 0 {
		return target.Resolve(target.Spec{Alias: args[0]})
	}
	p, err := resolveGlobalTarget("")
	if err == nil {
		return p, nil
	}
	if errors.Is(err, project.ErrNotInGitRepo) && globalProjectAlias == "" && globalDirArg == "" {
		cwd, werr := os.Getwd()
		if werr != nil {
			return project.Project{}, fmt.Errorf("getwd: %w", werr)
		}
		logStatus("not a git repo — chatting in plain directory %s", cwd)
		return project.Project{Name: filepath.Base(cwd), Path: cwd}, nil
	}
	return project.Project{}, err
}

var chatKeyNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// chatStoreKey keys the thread store: the registry ID when the project has
// one, a path slug for plain directories (stable across sessions in the
// same directory).
func chatStoreKey(p project.Project) string {
	if p.ID != "" {
		return p.ID
	}
	return "dir-" + strings.Trim(chatKeyNonAlnum.ReplaceAllString(p.Path, "-"), "-")
}

// runRCRelay promotes the live session to a Remote Control server (flagged
// behind [chat] rc_enabled). The child owns the terminal; the turn loop
// resumes when it exits — then a threshold check runs, since the phone may
// have driven the session hot.
func runRCRelay(ctx context.Context, conv *chat.Conversation) {
	logStatus("promoting session to remote control — exit it to return to chat")
	if err := chat.RCRelay(ctx, conv); err != nil {
		fmt.Fprintf(os.Stderr, "✗ rc relay: %v\n", err)
		return
	}
	if pct, need := conv.NeedsHandoff(); need {
		if err := conv.Handoff(ctx); err != nil {
			logStatus("context %.0f%% but handoff failed: %v", pct, err)
			return
		}
		logStatus("context %.0f%% after remote drive — handed off; run /rc again to re-attach the phone", pct)
	}
}
