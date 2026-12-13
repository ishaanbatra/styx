package main

import "fmt"

const helpText = `styx — multi-model dev orchestration

USAGE
  styx [--quiet|--verbose] [--host claude|codex] <verb> [args]
  styx [--quiet|--verbose] [--host claude|codex]

GLOBAL FLAGS
  --quiet      Suppress progress narration (only final results print)
  --verbose    Show extra detail (prompt sizes, model names) during long ops
  --host       Override [conductor] host for this launch (claude or codex)

VERBS
  styx [repo...]            Launch the configured conductor host with the styx MCP
                             toolbelt, bound to named repos if given (first = focus)
  launch [repo...]          Same as above, explicit verb form
  resume [sessionID]        Resume a conductor host session (most recent for
                             the cwd if no ID),
                             rewiring the styx toolbelt + guidance
  budget                    Per-channel usage summary
  learn [--scorecard|--dry-run|--list|--forget <id>]
                            Digest dispatch outcomes + retrospectives into
                            learned preferences (local ollama; reversible)
  doctor [--fix]            Preflight CLIs, capability cards, ollama models
  project ls|add|rm|rename  Manage project registry
  migrate-secrets           One-time: move env-var secrets to macOS Keychain
  graphify <p> [--force]    Build/refresh the graphify knowledge graph (needs graphify CLI)
  graphify ls               List graph freshness per registered project
  ship [--base <branch>] [--no-pr] [--no-push] [goal...]
                            Publish the current branch's committed work as a
                            validated PR (or stop after push/commit)
  update                    Update styx to the latest verified release
  help                      Show this menu
  version                   Print the styx version

CONFIG
  ~/.config/styx/routing.toml      budgets, models, conductor settings (you edit)
  ~/.config/styx/guidance.md       conductor guidance (you edit)
  ~/.config/styx/projects.toml     registry (auto-managed)
  ~/.config/styx/state/usage.db    usage log

SECRETS
  Stored in macOS Keychain under service "styx". Migrate from env vars with:
    styx migrate-secrets
`

func printHelp() {
	fmt.Print(helpText)
}
