package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printRootUsage(stdout)
		return nil
	}

	switch args[0] {
	case "snapshot":
		return runSnapshot(args[1:], stdout, stderr)
	case "step":
		return runStep(args[1:], stdout, stderr)
	case "rewind":
		return runRewind(args[1:], stdout, stderr)
	case "fork":
		return runFork(args[1:], stdout, stderr)
	case "log":
		return runLog(args[1:], stdout, stderr)
	case "replay":
		return runReplay(args[1:], stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "truth":
		return runTruth(args[1:], stdout, stderr)
	case "tree":
		return runTree(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	default:
		return fmt.Errorf("rewit: unknown subcommand %q (available: snapshot, step, rewind, fork, log, replay, diff, truth, tree)", args[0])
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, "rewit: causal epistemic runtime")
	fmt.Fprintln(w, "usage: rewit <command> [args]")
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  step        capture APFS snapshot and append a causal DAG node")
	fmt.Fprintln(w, "  rewind      rewind timeline head and restore workspace from snapshot")
	fmt.Fprintln(w, "  fork        fork a new branch from a historical step")
	fmt.Fprintln(w, "  log         inspect causal timeline nodes")
	fmt.Fprintln(w, "  tree        render causal DAG as ASCII tree or Mermaid diagram")
	fmt.Fprintln(w, "  replay      record or stub-replay tool I/O")
	fmt.Fprintln(w, "  diff        compare parallel branches or step snapshots")
	fmt.Fprintln(w, "  truth       manage epistemic claims and run snapshot GC")
	fmt.Fprintln(w, "  snapshot    manage raw APFS workspace snapshots")
}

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
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	store, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	opts := parseOptions(*ignoreFlag)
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
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", info.ID, info.CreatedAt.Format("2006-01-02T15:04:05Z07:00"), info.Path)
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

	default:
		printSnapshotUsage(stderr)
		return fmt.Errorf("rewit snapshot: unknown action %q", sub)
	}
}

func printSnapshotUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: rewit snapshot <init|create|list|restore|fork|delete|compress|archive> [flags] [args]")
}

func parseOptions(raw string) snapshot.Options {
	if strings.TrimSpace(raw) == "" {
		return snapshot.Options{}
	}
	ignore := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name != "" {
			ignore[name] = true
		}
	}
	return snapshot.Options{Ignore: ignore}
}

func runStep(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("step", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	convID := fs.String("conv", "", "conversation ID")
	sessionID := fs.String("session", "", "session ID")
	traceID := fs.String("trace", "", "trace ID")
	note := fs.String("note", "", "step note")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}

	snapInfo, err := snapStore.Create("", parseOptions(*ignoreFlag))
	if err != nil {
		return err
	}
	node, err := dagStore.AppendNode(dag.StepNode{
		Branch:         *branch,
		SnapshotID:     snapInfo.ID,
		ConversationID: *convID,
		SessionID:      *sessionID,
		TraceID:        *traceID,
		Note:           *note,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(node)
	}
	fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\n", node.ID, node.Branch, node.SnapshotID)
	return nil
}

func runRewind(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rewind", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: rewit rewind [-C dir] <step-id>")
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}

	target, err := dagStore.Rewind(fs.Arg(0))
	if err != nil {
		return err
	}
	if err := snapStore.Restore(target.SnapshotID, parseOptions(*ignoreFlag)); err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(target)
	}
	fmt.Fprintf(stdout, "rewound to %s (branch=%s, snapshot=%s)\n", target.ID, target.Branch, target.SnapshotID)
	return nil
}

func runFork(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	forkDir := fs.String("dir", "", "optional APFS clone destination directory for parallel worktree")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: rewit fork [-C dir] [-dir worktree] <from-step-id> <new-branch>")
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	forkNode, err := dagStore.Fork(fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	if *forkDir != "" {
		snapStore, err := snapshot.NewStore(*ws)
		if err != nil {
			return err
		}
		if err := snapStore.Fork(forkNode.SnapshotID, *forkDir, parseOptions(*ignoreFlag)); err != nil {
			return err
		}
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(forkNode)
	}
	fmt.Fprintf(stdout, "%s\tbranch=%s\tparent=%s\tsnapshot=%s\n", forkNode.ID, forkNode.Branch, forkNode.ParentID, forkNode.SnapshotID)
	return nil
}

func runLog(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	all := fs.Bool("all", false, "list all nodes across branches in append order")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	targetBranch := *branch
	if *all {
		targetBranch = ""
	} else if targetBranch == "" {
		_, active := dagStore.Branches()
		targetBranch = active
	}

	nodes, err := dagStore.Log(targetBranch)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(nodes)
	}
	for _, n := range nodes {
		fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\tparent=%s\t%s\n", n.ID, n.Branch, n.SnapshotID, n.ParentID, n.Note)
	}
	return nil
}

func runReplay(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stdout, "usage: rewit replay <record|stub|list> [flags] [-- command...]")
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("replay "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	stepID := fs.String("step", "", "step ID")
	toolName := fs.String("tool", "shell", "tool name")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	store, err := replay.NewFileStore(*ws)
	if err != nil {
		return err
	}
	rest := fs.Args()

	switch sub {
	case "record", "stub":
		if len(rest) == 0 {
			return fmt.Errorf("usage: rewit replay %s [-C dir] [-step id] [-tool name] -- <command...>", sub)
		}
		mode := replay.ModeRecord
		if sub == "stub" {
			mode = replay.ModeStub
		}
		runner := replay.NewRunner(store, mode, replay.ExecCommand(*ws))
		rec, execErr := runner.Run(context.Background(), *stepID, *toolName, strings.Join(rest, " "), nil)
		if rec.ID != "" {
			if *jsonOut {
				if err := json.NewEncoder(stdout).Encode(rec); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(stdout, "%s\tstubbed=%v\texit=%d\t%s", rec.ID, rec.Stubbed, rec.ExitCode, rec.Output)
				if !strings.HasSuffix(rec.Output, "\n") {
					fmt.Fprintln(stdout)
				}
			}
		}
		return execErr

	case "list":
		var entries []replay.ToolIO
		if *stepID != "" {
			entries = store.ListByStep(*stepID)
		} else {
			entries = store.ListAll()
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(entries)
		}
		for _, e := range entries {
			fmt.Fprintf(stdout, "%s\tstep=%s\ttool=%s\texit=%d\tinput=%q\n", e.ID, e.StepID, e.ToolName, e.ExitCode, e.Input)
		}
		return nil

	default:
		return fmt.Errorf("rewit replay: unknown action %q", sub)
	}
}

func runDiff(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	structural := fs.Bool("structural", false, "include optional difft structural JSON on modified files")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: rewit diff [-C dir] [-structural] [-json] <left-step-or-branch> <right-step-or-branch>")
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	replayStore, err := replay.NewFileStore(*ws)
	if err != nil {
		return err
	}

	leftNode, err := resolveNodeRef(dagStore, fs.Arg(0))
	if err != nil {
		return err
	}
	rightNode, err := resolveNodeRef(dagStore, fs.Arg(1))
	if err != nil {
		return err
	}

	opts := diff.CompareOptions{
		Ignore:         parseOptions(*ignoreFlag).Ignore,
		WithStructural: *structural,
	}
	td, err := diff.CompareNodes(leftNode, rightNode, snapStore, replayStore, opts)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(td)
	}

	fmt.Fprintf(stdout, "diff %s (%s) -> %s (%s)\n", td.LeftNodeID, td.LeftBranch, td.RightNodeID, td.RightBranch)
	for _, f := range td.Files {
		fmt.Fprintf(stdout, "  [%s] %s (delta=%dB)\n", f.Status, f.Path, f.SizeDelta)
	}
	for _, tc := range td.ToolChanges {
		fmt.Fprintf(stdout, "  [tool:%s] %s (%d -> %d)\n", tc.Status, tc.ToolName, tc.LeftExitCode, tc.RightExitCode)
	}
	fmt.Fprintf(stdout, "summary: +%d ~%d -%d files, %d tool deltas, %d failed tools\n",
		td.Summary.Added, td.Summary.Modified, td.Summary.Deleted, td.Summary.ToolDeltas, td.Summary.FailedTools)
	return nil
}

func resolveNodeRef(store *dag.FileStore, ref string) (dag.StepNode, error) {
	branches, _ := store.Branches()
	if headID, ok := branches[ref]; ok {
		return store.Get(headID)
	}
	return store.Get(ref)
}

func runTruth(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stdout, "usage: rewit truth <add|list|reconcile|gc> [flags]")
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("truth "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	stepID := fs.String("step", "", "step ID")
	snapID := fs.String("snapshot", "", "snapshot ID")
	summary := fs.String("summary", "", "claim summary")
	supersedes := fs.String("supersedes", "", "older claim ID superseded by this claim")
	statusFilter := fs.String("status", "", "filter claims by status (active|stale|superseded)")
	headID := fs.String("head", "", "head step ID for reconcile")
	activeOnly := fs.Bool("active-only", false, "GC snapshots unreachable from active branch")
	dryRun := fs.Bool("dry-run", false, "report GC candidates without deleting")
	archiveDir := fs.String("archive-dir", "", "optional directory to archive .aar snapshots before GC deletion")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	switch sub {
	case "add":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		targetStep := *stepID
		targetSnap := *snapID
		var targetBranch string
		if targetStep == "" {
			if head, ok := dagStore.Head(); ok {
				targetStep = head.ID
				if targetSnap == "" {
					targetSnap = head.SnapshotID
				}
				targetBranch = head.Branch
			}
		} else if n, err := dagStore.Get(targetStep); err == nil {
			if targetSnap == "" {
				targetSnap = n.SnapshotID
			}
			targetBranch = n.Branch
		}
		claim, err := truthStore.Add(truth.Claim{
			StepID:       targetStep,
			SnapshotID:   targetSnap,
			Branch:       targetBranch,
			Summary:      *summary,
			SupersedesID: *supersedes,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claim)
		}
		fmt.Fprintf(stdout, "%s\tstatus=%s\tstep=%s\t%s\n", claim.ID, claim.Status, claim.StepID, claim.Summary)
		return nil

	case "list":
		claims := truthStore.List(truth.ClaimStatus(*statusFilter))
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claims)
		}
		for _, c := range claims {
			fmt.Fprintf(stdout, "%s\t[%s]\tstep=%s\t%s\n", c.ID, c.Status, c.StepID, c.Summary)
		}
		return nil

	case "reconcile":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		rep, err := truthStore.Reconcile(dagStore, *headID)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rep)
		}
		fmt.Fprintf(stdout, "reconciled head=%s active=%d stale=%d superseded=%d\n",
			rep.HeadID, rep.Active, rep.Stale, rep.Superseded)
		return nil

	case "gc":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		snapStore, err := snapshot.NewStore(*ws)
		if err != nil {
			return err
		}
		rep, err := truthStore.GC(dagStore, snapStore, truth.GCOptions{
			KeepActiveOnly: *activeOnly,
			DryRun:         *dryRun,
			ArchiveDir:     *archiveDir,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rep)
		}
		fmt.Fprintf(stdout, "gc reachable=%d collected=%d archived=%d dry_run=%v\n",
			len(rep.Reachable), len(rep.Collected), len(rep.Archived), rep.DryRun)
		return nil

	default:
		return fmt.Errorf("rewit truth: unknown action %q", sub)
	}
}

func runTree(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tree", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	format := fs.String("format", "ascii", "tree format: ascii | mermaid")
	outFile := fs.String("o", "", "optional output file path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	rendered, err := dagStore.RenderTree(dag.TreeFormat(*format))
	if err != nil {
		return err
	}
	if *outFile != "" {
		if err := os.WriteFile(*outFile, []byte(rendered), 0o644); err != nil {
			return fmt.Errorf("rewit tree: write %s: %w", *outFile, err)
		}
		fmt.Fprintf(stdout, "wrote %s tree to %s\n", *format, *outFile)
		return nil
	}
	fmt.Fprint(stdout, rendered)
	return nil
}
