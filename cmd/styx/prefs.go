package main

// styx prefs — inspect and prune the preferences the conductor has saved.
// routing-preference and user-preference memories in the global store are
// folded into the conductor's guidance at every launch (launch.go), so a
// stale or wrong one keeps steering sessions until it is removed here.

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ishaanbatra/styx/internal/memory"
	"github.com/ishaanbatra/styx/internal/paths"
)

const prefsUsage = "usage: styx prefs [ls] | styx prefs forget <id>"

func cmdPrefs(args []string) error {
	ctx := context.Background()
	sub := "ls"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "ls":
		if len(args) > 1 {
			return fmt.Errorf("prefs ls takes no arguments (%s)", prefsUsage)
		}
		store, err := openGlobalMemory()
		if err != nil {
			return err
		}
		defer store.Close()
		out, err := prefsList(ctx, store)
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	case "forget":
		if len(args) != 2 {
			return fmt.Errorf("prefs forget needs one memory id (styx prefs ls shows ids)")
		}
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return fmt.Errorf("prefs forget: bad id %q: %w", args[1], err)
		}
		store, err := openGlobalMemory()
		if err != nil {
			return err
		}
		defer store.Close()
		out, err := prefsForget(ctx, store, id)
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	default:
		return fmt.Errorf("unknown prefs subcommand %q (%s)", sub, prefsUsage)
	}
}

// openGlobalMemory opens ~/.config/styx/state/memory/global.db — the store
// launch guidance injection reads preferences from.
func openGlobalMemory() (*memory.Store, error) {
	memDir, err := paths.MemoryDir()
	if err != nil {
		return nil, err
	}
	if err := paths.EnsureDir(memDir); err != nil {
		return nil, err
	}
	return memory.Open(filepath.Join(memDir, "global.db"))
}

// prefsList renders the saved routing and user preferences with ids and
// provenance so `prefs forget` has addressable targets.
func prefsList(ctx context.Context, store *memory.Store) (string, error) {
	var b strings.Builder
	total := 0
	for _, kind := range []memory.Kind{memory.KindRoutingPreference, memory.KindUserPreference} {
		items, err := store.TopByKind(ctx, kind, 100)
		if err != nil {
			return "", fmt.Errorf("list %s memories: %w", kind, err)
		}
		if len(items) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s:\n", kind)
		for _, it := range items {
			fmt.Fprintf(&b, "  [%d] %s (source %s, %s, conf %.2f)\n",
				it.ID, it.Text, it.Source, it.CreatedAt.Format("2006-01-02"), it.Confidence)
		}
		total += len(items)
	}
	if total == 0 {
		return "no saved preferences yet — the conductor saves them with memory_save\n", nil
	}
	return b.String(), nil
}

// prefsForget hard-deletes one memory by id.
func prefsForget(ctx context.Context, store *memory.Store, id int64) (string, error) {
	if err := store.Delete(ctx, id); err != nil {
		return "", err
	}
	return fmt.Sprintf("forgot memory %d\n", id), nil
}
