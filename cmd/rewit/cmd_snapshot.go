package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"rewit/internal/snapshot"
)

func runSnapshot(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printSnapshotUsage(stdout)
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("snapshot "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	parentFlag := fs.String("parent", "", "parent snapshot ID for incremental delta snapshot")
	beforeFlag := fs.String("before", "", "prune snapshots older than this snapshot ID (defaults to latest)")
	keepFlag := fs.Int("keep", -1, "keep at most N newest snapshots when pruning (0+)")
	dryRun := fs.Bool("dry-run", false, "preview snapshots to prune without deleting")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	store, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	opts := parseOptions(*ignoreFlag)
	opts.ParentID = *parentFlag
	rest := fs.Args()

	switch sub {
	case "init":
		if err := store.Init(); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "initialized snapshot store at %s\n", store.SnapshotsDir)
		return nil

	case "create":
		var id string
		if len(rest) > 0 {
			id = rest[0]
		}
		info, err := store.Create(id, opts)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(info)
		}
		fmt.Fprintf(stdout, "%s\t%s\n", info.ID, info.Path)
		return nil

	case "list":
		infos, err := store.List()
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(infos)
		}
		for _, info := range infos {
			if info.GitRef != "" {
				fmt.Fprintf(stdout, "%s\t%s\tgit=%s\t%s\n", info.ID, info.CreatedAt.Format("2006-01-02T15:04:05Z07:00"), info.GitRef, info.Path)
			} else {
				fmt.Fprintf(stdout, "%s\t%s\t%s\n", info.ID, info.CreatedAt.Format("2006-01-02T15:04:05Z07:00"), info.Path)
			}
		}
		return nil

	case "restore":
		if len(rest) < 1 {
			return fmt.Errorf("usage: rewit snapshot restore [-C dir] <id>")
		}
		if err := store.Restore(rest[0], opts); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "restored workspace from %s\n", rest[0])
		return nil

	case "fork":
		if len(rest) < 2 {
			return fmt.Errorf("usage: rewit snapshot fork [-C dir] <id> <dst>")
		}
		if err := store.Fork(rest[0], rest[1], opts); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "forked %s -> %s\n", rest[0], rest[1])
		return nil

	case "delete":
		if len(rest) < 1 {
			return fmt.Errorf("usage: rewit snapshot delete [-C dir] <id>")
		}
		if err := store.Delete(rest[0]); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deleted %s\n", rest[0])
		return nil

	case "compress":
		if len(rest) < 1 {
			return fmt.Errorf("usage: rewit snapshot compress [-C dir] <id>")
		}
		if err := store.Compress(rest[0]); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "compressed %s (APFS UF_COMPRESSED)\n", rest[0])
		return nil

	case "archive":
		if len(rest) < 2 {
			return fmt.Errorf("usage: rewit snapshot archive [-C dir] <id> <dst.aar>")
		}
		if err := store.Archive(rest[0], rest[1]); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "archived %s -> %s\n", rest[0], rest[1])
		return nil

	case "space":
		stats, err := store.SpaceStats()
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(stats)
		}
		fmt.Fprintf(stdout, "files=%d logical=%d allocated=%d unique_physical=%d shared_cow=%d\n",
			stats.Files, stats.LogicalBytes, stats.AllocatedBytes, stats.UniquePhysicalBytes, stats.SharedCOWBytes)
		return nil

	case "prune":
		if *keepFlag >= 0 {
			pruned, err := store.PruneKeep(*keepFlag, *dryRun)
			if err != nil {
				return err
			}
			if *jsonOut {
				return json.NewEncoder(stdout).Encode(map[string]any{
					"keep":    *keepFlag,
					"pruned":  pruned,
					"dry_run": *dryRun,
				})
			}
			fmt.Fprintf(stdout, "pruned=%d\tkeep=%d\tdry_run=%v\n", len(pruned), *keepFlag, *dryRun)
			return nil
		}
		target := *beforeFlag
		if target == "" && len(rest) > 0 {
			target = rest[0]
		}
		if target == "" {
			infos, err := store.List()
			if err != nil {
				return err
			}
			if len(infos) == 0 {
				if *jsonOut {
					return json.NewEncoder(stdout).Encode([]string{})
				}
				fmt.Fprintln(stdout, "pruned=0")
				return nil
			}
			target = infos[len(infos)-1].ID
		}
		pruned, err := store.PruneBefore(target, *dryRun)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"before":  target,
				"pruned":  pruned,
				"dry_run": *dryRun,
			})
		}
		fmt.Fprintf(stdout, "pruned=%d\tbefore=%s\tdry_run=%v\n", len(pruned), target, *dryRun)
		return nil

	default:
		printSnapshotUsage(stderr)
		return fmt.Errorf("rewit snapshot: unknown action %q", sub)
	}
}

func printSnapshotUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: rewit snapshot <init|create|list|restore|fork|delete|prune|compress|archive|space> [flags] [args]")
}
