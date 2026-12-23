package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rewit/internal/dag"
	"rewit/internal/matrix"
	"rewit/internal/mcp"
	"rewit/internal/reconcile"
	"rewit/internal/replay"
	"rewit/internal/search"
	"rewit/internal/setup"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
)

func runTrace(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	stepID := fs.String("step", "", "single step ID to inspect")
	all := fs.Bool("all", false, "include all steps across history (ignore checkpoint boundary)")
	logPath := fs.String("log", "", "path to agy-pcp telemetry.jsonl (defaults to AGY_PCP_TELEMETRY_LOG or ~/.local/state/agy-pcp/telemetry/telemetry.jsonl)")
	matchBranch := fs.Bool("match-git-branch", true, "filter window-matched telemetry records by step git_branch")
	includeRecs := fs.Bool("records", false, "include raw telemetry records in JSON output")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}

	var nodes []dag.StepNode
	if *stepID != "" {
		n, err := dagStore.Get(*stepID)
		if err != nil {
			return err
		}
		nodes = []dag.StepNode{n}
	} else {
		targetBranch := *branch
		if *all {
			targetBranch = ""
		} else if targetBranch == "" {
			_, active := dagStore.Branches()
			targetBranch = active
		}
		nodes, err = dagStore.Log(targetBranch)
		if err != nil {
			return err
		}
		if !*all {
			if cpID := dagStore.LatestCheckpointID(); cpID != "" {
				for i, n := range nodes {
					if n.ID == cpID {
						nodes = nodes[i:]
						break
					}
				}
			}
		}
	}

	resolvedLog := strings.TrimSpace(*logPath)
	if resolvedLog == "" {
		resolvedLog = telemetry.DefaultLogPath()
	}
	records, err := telemetry.Load(resolvedLog)
	if err != nil {
		return err
	}

	rep := telemetry.CorrelateSteps(nodes, records, telemetry.CorrelateOptions{
		IncludeRecords: *includeRecs,
		MatchGitBranch: *matchBranch,
	})
	rep.LogPath = resolvedLog

	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprint(stdout, telemetry.FormatText(rep))
	return nil
}

func runInit(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	gitHooks := fs.Bool("git-hooks", true, "install post-commit and prepare-commit-msg git hooks")
	agentHooks := fs.Bool("agent-hooks", true, "configure .agents/hooks.json for SessionStart/PostToolUse")
	force := fs.Bool("force", false, "overwrite existing rewit hook files/entries")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := setup.Init(setup.InitOptions{
		Workspace:  *ws,
		GitHooks:   *gitHooks,
		AgentHooks: *agentHooks,
		Force:      *force,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprintf(stdout, "initialized rewit in %s\n", rep.Workspace)
	if rep.BaselineStepID != "" {
		fmt.Fprintf(stdout, "  baseline: %s\n", rep.BaselineStepID)
	}
	if rep.GitExcludeAdded {
		fmt.Fprintln(stdout, "  git exclude: added .rewit/")
	}
	for _, h := range rep.InstalledHooks {
		fmt.Fprintf(stdout, "  installed: %s\n", h)
	}
	for _, h := range rep.SkippedHooks {
		fmt.Fprintf(stdout, "  kept:      %s\n", h)
	}
	fmt.Fprintf(stdout, "\nMCP config snippet (mcp_config.json):\n%s\n", rep.MCPSnippet)
	return nil
}

func runDoctor(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := setup.Doctor(*ws)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprint(stdout, setup.FormatDoctorText(rep))
	return nil
}

func runConverge(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("converge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	keep := fs.Int("keep", 0, "rolling window: keep at most N newest snapshots (0 disables)")
	coldAfter := fs.Duration("cold-after", reconcile.DefaultColdAfter, "APFS-compress non-HEAD snapshots older than this duration (0 disables)")
	orphanTTL := fs.Duration("orphan-ttl", reconcile.DefaultOrphanTTL, "clean leftover .rewit/tmp worktrees older than this duration (0 disables)")
	dryRun := fs.Bool("dry-run", false, "preview convergence actions without modifying state")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := reconcile.Converge(context.Background(), reconcile.Options{
		Workspace:     *ws,
		KeepSnapshots: *keep,
		ColdAfter:     *coldAfter,
		OrphanTTL:     *orphanTTL,
		DryRun:        *dryRun,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprintln(stdout, reconcile.FormatReport(rep))
	return nil
}

func runWatch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	debounce := fs.Duration("debounce", reconcile.DefaultDebounce, "debounce duration for coalescing kqueue Edge events")
	keep := fs.Int("keep", 32, "rolling window: keep at most N newest snapshots (0 disables)")
	coldAfter := fs.Duration("cold-after", reconcile.DefaultColdAfter, "APFS-compress non-HEAD snapshots older than this duration (0 disables)")
	orphanTTL := fs.Duration("orphan-ttl", reconcile.DefaultOrphanTTL, "clean leftover .rewit/tmp worktrees older than this duration (0 disables)")
	gateSocket := fs.String("gate-socket", "", "optional aapl_gate.sock path (or \"auto\" to use AAPL_GATE_SOCKET / default temp path)")
	jsonOut := fs.Bool("json", false, "output JSON lines per convergence pass")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedGate := strings.TrimSpace(*gateSocket)
	if resolvedGate == "auto" {
		candidate := reconcile.DefaultGateSocketPath()
		if _, err := os.Stat(candidate); err == nil {
			resolvedGate = candidate
			fmt.Fprintf(stderr, "rewit watch: using aapl_gate socket %s\n", resolvedGate)
		} else {
			fmt.Fprintf(stderr, "rewit watch: %s not found, falling back to local kqueue\n", candidate)
			resolvedGate = ""
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	enc := json.NewEncoder(stdout)
	return reconcile.Watch(ctx, reconcile.WatchOptions{
		Converge: reconcile.Options{
			Workspace:     *ws,
			KeepSnapshots: *keep,
			ColdAfter:     *coldAfter,
			OrphanTTL:     *orphanTTL,
		},
		Debounce:   *debounce,
		GateSocket: resolvedGate,
		OnConverge: func(rep reconcile.Report, err error) {
			if err != nil {
				fmt.Fprintf(stderr, "rewit watch: converge error: %v\n", err)
				return
			}
			if *jsonOut {
				_ = enc.Encode(rep)
				return
			}
			fmt.Fprintf(stdout, "[%s] %s\n", rep.Timestamp.Format(time.RFC3339), reconcile.FormatReport(rep))
		},
	})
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
	inputFlag := fs.String("input", "", "recorded tool input (passive record mode)")
	outputFlag := fs.String("output", "", "recorded tool output (passive record mode)")
	exitFlag := fs.Int("exit", 0, "recorded exit code (passive record mode)")
	passive := fs.Bool("passive", false, "record provided -input/-output without executing a command")
	verifyFlag := fs.Bool("verify", false, "mark -step as verified/green when exit code is 0")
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
		if sub == "record" && len(rest) == 0 && (*passive || *inputFlag != "" || *outputFlag != "") {
			rec, recErr := store.Record(replay.ToolIO{
				StepID:   *stepID,
				ToolName: *toolName,
				Input:    *inputFlag,
				Output:   *outputFlag,
				ExitCode: *exitFlag,
			})
			if recErr != nil {
				return recErr
			}
			if *stepID != "" && rec.ExitCode == 0 && (*verifyFlag || isVerificationCommand(*toolName, rec.Input)) {
				if dagStore, err := dag.NewFileStore(*ws); err == nil {
					_, _ = dagStore.MarkVerified(*stepID, rec.ToolName)
				}
			}
			return printReplayRecord(stdout, rec, *jsonOut)
		}
		if len(rest) == 0 {
			return fmt.Errorf("usage: rewit replay %s [-C dir] [-step id] [-tool name] [-input s -output s -exit 0] -- <command...>", sub)
		}
		mode := replay.ModeRecord
		if sub == "stub" {
			mode = replay.ModeStub
		}
		runner := replay.NewRunner(store, mode, replay.ExecCommand(*ws))
		rec, execErr := runner.Run(context.Background(), *stepID, *toolName, strings.Join(rest, " "), nil)
		if execErr == nil && *stepID != "" && rec.ExitCode == 0 && (*verifyFlag || isVerificationCommand(*toolName, rec.Input)) {
			if dagStore, err := dag.NewFileStore(*ws); err == nil {
				_, _ = dagStore.MarkVerified(*stepID, rec.ToolName)
			}
		}
		if rec.ID != "" {
			if err := printReplayRecord(stdout, rec, *jsonOut); err != nil {
				return err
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

func printReplayRecord(stdout io.Writer, rec replay.ToolIO, jsonOut bool) error {
	if jsonOut {
		return json.NewEncoder(stdout).Encode(rec)
	}
	fmt.Fprintf(stdout, "%s\tstubbed=%v\texit=%d\t%s", rec.ID, rec.Stubbed, rec.ExitCode, rec.Output)
	if !strings.HasSuffix(rec.Output, "\n") {
		fmt.Fprintln(stdout)
	}
	return nil
}

func runTry(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("try", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	fromRef := fs.String("from", "", "base step ID or branch (defaults to active HEAD)")
	promote := fs.String("promote", "", "promote winning variant: auto or <label>")
	cleanup := fs.Bool("cleanup", true, "remove temporary forked worktrees after snapshotting")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	var casesFlag stringSliceFlag
	fs.Var(&casesFlag, "case", "named variant in label=command format (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var variants []matrix.Variant
	for _, raw := range casesFlag {
		parts := strings.SplitN(raw, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return fmt.Errorf("rewit try: invalid -case %q (expected label=command)", raw)
		}
		variants = append(variants, matrix.Variant{
			Label:   strings.TrimSpace(parts[0]),
			Command: strings.TrimSpace(parts[1]),
		})
	}
	for _, cmdStr := range fs.Args() {
		variants = append(variants, matrix.Variant{
			Label:   fmt.Sprintf("try-%d", len(variants)+1),
			Command: cmdStr,
		})
	}
	if len(variants) == 0 {
		return fmt.Errorf("usage: rewit try [-C dir] [-from ref] [-promote auto|label] [-case label=cmd] [-json] -- <cmd1> <cmd2>")
	}

	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	replayStore, err := replay.NewFileStore(*ws)
	if err != nil {
		return err
	}
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	var baseNode dag.StepNode
	if *fromRef != "" {
		baseNode, err = resolveNodeRef(dagStore, *fromRef)
		if err != nil {
			return err
		}
	} else {
		var ok bool
		baseNode, ok = dagStore.Head()
		if !ok {
			return fmt.Errorf("rewit try: no active head in %s (run `rewit step` first)", *ws)
		}
	}

	rep, err := matrix.Run(context.Background(), matrix.Options{
		BaseNode:    baseNode,
		Variants:    variants,
		SnapStore:   snapStore,
		DAGStore:    dagStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
		Ignore:      parseOptions(*ignoreFlag).Ignore,
		Promote:     *promote,
		Cleanup:     *cleanup,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprint(stdout, matrix.RenderMarkdown(rep))
	return nil
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "default workspace directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv := &mcp.Server{
		WorkspaceRoot: *ws,
		Version:       gitInfo,
	}
	return srv.Serve(context.Background(), stdin, stdout)
}

func runSearch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	kindFlag := fs.String("kind", "", "comma-separated record kinds to search (step,decision,claim,lesson,all)")
	branch := fs.String("branch", "", "filter search to a specific branch")
	includeStale := fs.Bool("include-stale", false, "include stale and superseded claims/lessons")
	limit := fs.Int("limit", 10, "maximum number of results to return")
	minScore := fs.Float64("min-score", 0, "minimum fused score threshold")
	queryFlag := fs.String("q", "", "search query (alternative to positional args)")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	query := strings.TrimSpace(*queryFlag)
	if query == "" {
		query = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	if query == "" {
		return fmt.Errorf("usage: rewit search [-C dir] [-kind step,decision,claim,lesson] [-branch name] [-include-stale] [-limit 10] [-json] <query>")
	}

	kinds, err := search.ParseKinds(*kindFlag)
	if err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	res, err := search.Search(dagStore, truthStore, search.Options{
		Query:        query,
		Kinds:        kinds,
		Branch:       *branch,
		IncludeStale: *includeStale,
		Limit:        *limit,
		MinScore:     *minScore,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprint(stdout, search.FormatText(res))
	return nil
}
