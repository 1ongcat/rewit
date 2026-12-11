package main

import (
	"bytes"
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
	"rewit/internal/diff"
	"rewit/internal/handoff"
	"rewit/internal/matrix"
	"rewit/internal/mcp"
	"rewit/internal/reconcile"
	"rewit/internal/replay"
	"rewit/internal/setup"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
)

// gitInfo is injected at build time via -ldflags "-X main.gitInfo=<branch>@<sha>[-dirty]".
var gitInfo = "unknown"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	return runWithStdin(args, os.Stdin, stdout, stderr)
}

func runWithStdin(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	case "handoff":
		return runHandoff(args[1:], stdout, stderr)
	case "summarize":
		return runSummarize(args[1:], stdout, stderr)
	case "apply":
		return runApply(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "trace":
		return runTrace(args[1:], stdout, stderr)
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "converge":
		return runConverge(args[1:], stdout, stderr)
	case "watch":
		return runWatch(args[1:], stdout, stderr)
	case "checkpoint":
		return runCheckpoint(args[1:], stdout, stderr)
	case "try":
		return runTry(args[1:], stdout, stderr)
	case "hook":
		return runHook(args[1:], stdin, stdout, stderr)
	case "mcp":
		return runMCP(args[1:], stdin, stdout, stderr)
	case "version", "-V", "--version":
		fmt.Fprintf(stdout, "rewit %s\n", gitInfo)
		return nil
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	default:
		return fmt.Errorf("rewit: unknown subcommand %q (available: snapshot, step, rewind, fork, log, replay, diff, truth, tree, handoff, summarize, apply, status, trace, init, doctor, converge, watch, checkpoint, try, hook, mcp, version)", args[0])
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
	fmt.Fprintln(w, "  handoff     generate a typed state handoff pack for subagent delegation")
	fmt.Fprintln(w, "  checkpoint  create a fresh baseline snapshot and prune older snapshots")
	fmt.Fprintln(w, "  try         run parallel counterfactual experiments on forked APFS worktrees")
	fmt.Fprintln(w, "  truth       manage epistemic claims and run snapshot GC")
	fmt.Fprintln(w, "  trace       correlate causal steps with agy-pcp token/cache telemetry")
	fmt.Fprintln(w, "  init        initialize .rewit store, git hooks, and .agents/hooks.json")
	fmt.Fprintln(w, "  doctor      check APFS clonefile, hooks, companion tools, and telemetry")
	fmt.Fprintln(w, "  converge    run one-shot Level-triggered state convergence and cold tiering")
	fmt.Fprintln(w, "  watch       run Edge (kqueue) + Level + Precise Deadline reconciler loop")
	fmt.Fprintln(w, "  snapshot    manage raw APFS workspace snapshots")
	fmt.Fprintln(w, "  hook        ingest agent lifecycle hook JSON (snapshot + step + tool_io)")
	fmt.Fprintln(w, "  mcp         run pure-Go stdio MCP JSON-RPC 2.0 server")
	fmt.Fprintln(w, "  version     print build version (<branch>@<sha>[-dirty])")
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
	fmt.Fprintln(w, "usage: rewit snapshot <init|create|list|restore|fork|delete|prune|compress|archive> [flags] [args]")
}

func isVerificationCommand(toolName, input string) bool {
	hay := strings.ToLower(toolName + " " + input)
	for _, pat := range []string{
		"go test", "go vet", "staticcheck",
		"just check", "just test",
		"cargo test", "cargo nextest",
		"pytest", "npm test", "bun test", "make test",
	} {
		if strings.Contains(hay, pat) {
			return true
		}
	}
	return false
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseOptions(raw string) snapshot.Options {
	parts := splitCSV(raw)
	if len(parts) == 0 {
		return snapshot.Options{}
	}
	ignore := make(map[string]bool, len(parts))
	for _, name := range parts {
		ignore[name] = true
	}
	return snapshot.Options{Ignore: ignore}
}

type decisionFlags struct {
	choice    *string
	question  *string
	rejected  *string
	rationale *string
	scope     *string
	decidedBy *string
}

func bindDecisionFlags(fs *flag.FlagSet) *decisionFlags {
	return &decisionFlags{
		choice:    fs.String("decision", "", "user decision choice recorded on this causal transition"),
		question:  fs.String("question", "", "optional question/dilemma for the recorded decision"),
		rejected:  fs.String("rejected", "", "comma-separated rejected alternatives for the decision"),
		rationale: fs.String("rationale", "", "optional rationale for the recorded decision"),
		scope:     fs.String("decision-scope", "branch", "decision scope: branch | global"),
		decidedBy: fs.String("decided-by", "user", "decision actor: user | agent"),
	}
}

func (df *decisionFlags) build() *dag.Decision {
	if df == nil || strings.TrimSpace(*df.choice) == "" {
		return nil
	}
	return &dag.Decision{
		Question:  *df.question,
		Choice:    *df.choice,
		Rejected:  splitCSV(*df.rejected),
		Rationale: *df.rationale,
		Scope:     dag.DecisionScope(*df.scope),
		DecidedBy: *df.decidedBy,
	}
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
	green := fs.Bool("green", false, "mark step as verified/green safe-point")
	df := bindDecisionFlags(fs)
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

	snapOpts := parseOptions(*ignoreFlag)
	snapOpts.ParentID = headSnapshotID(dagStore, *branch)
	snapInfo, err := snapStore.Create("", snapOpts)
	if err != nil {
		return err
	}
	node, err := dagStore.AppendNode(dag.StepNode{
		Branch:         *branch,
		SnapshotID:     snapInfo.ID,
		GitRef:         snapInfo.GitRef,
		ConversationID: *convID,
		SessionID:      *sessionID,
		TraceID:        *traceID,
		Note:           *note,
		Verified:       *green,
		Decision:       df.build(),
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
	lastGreen := fs.Bool("last-green", false, "rewind to the most recent verified/green step on the active timeline")
	df := bindDecisionFlags(fs)
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*lastGreen && fs.NArg() < 1 {
		return fmt.Errorf("usage: rewit rewind [-C dir] [-last-green] <step-id>")
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}

	targetID := ""
	if *lastGreen {
		targetID = dagStore.LastVerifiedID()
		if targetID == "" {
			return fmt.Errorf("rewit rewind: no verified/green step found on active timeline")
		}
	} else {
		targetID = fs.Arg(0)
	}

	target, err := dagStore.RewindWithDecision(targetID, df.build())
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
	df := bindDecisionFlags(fs)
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
	forkNode, err := dagStore.ForkWithDecision(fs.Arg(0), fs.Arg(1), df.build())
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
	onlyDecisions := fs.Bool("decisions", false, "list recorded user decisions instead of raw steps")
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

	if *onlyDecisions {
		recs := dagStore.Decisions(targetBranch)
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(recs)
		}
		for _, rec := range recs {
			scope := rec.Decision.Scope
			if scope == "" {
				scope = dag.DecisionScopeBranch
			}
			line := fmt.Sprintf("%s\t[%s]\top=%s\tbranch=%s\tchoice=%q", rec.StepID, scope, rec.Op, rec.Branch, rec.Decision.Choice)
			if len(rec.Decision.Rejected) > 0 {
				line += fmt.Sprintf("\trejected=%q", strings.Join(rec.Decision.Rejected, ","))
			}
			if rec.Decision.Rationale != "" {
				line += fmt.Sprintf("\trationale=%q", rec.Decision.Rationale)
			}
			fmt.Fprintln(stdout, line)
		}
		return nil
	}

	nodes, err := dagStore.Log(targetBranch)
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
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(nodes)
	}
	for _, n := range nodes {
		greenTag := ""
		if n.Verified {
			greenTag = "\t[green]"
		}
		decisionTag := ""
		if n.Decision != nil && !n.Decision.IsEmpty() {
			decisionTag = fmt.Sprintf("\tdecision=%q", n.Decision.Choice)
		}
		if n.GitRef != "" {
			fmt.Fprintf(stdout, "%s\tbranch=%s\tgit=%s\tsnapshot=%s\tparent=%s%s%s\t%s\n", n.ID, n.Branch, n.GitRef, n.SnapshotID, n.ParentID, greenTag, decisionTag, n.Note)
		} else {
			fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\tparent=%s%s%s\t%s\n", n.ID, n.Branch, n.SnapshotID, n.ParentID, greenTag, decisionTag, n.Note)
		}
	}
	return nil
}

type statusResult struct {
	dag.TimelineStatus
	SnapshotsCount     int `json:"snapshots_count"`
	PinnedLessonsCount int `json:"pinned_lessons_count"`
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	snaps, err := snapStore.List()
	if err != nil {
		return err
	}
	res := statusResult{
		TimelineStatus:     dagStore.Status(),
		SnapshotsCount:     len(snaps),
		PinnedLessonsCount: len(truthStore.PinnedClaims()),
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprintf(stdout, "branch=%s\thead=%s\tcheckpoint=%s\tsteps=%d\tbranches=%d\tsnapshots=%d\tlessons=%d",
		res.ActiveBranch,
		res.HeadID,
		res.LatestCheckpointID,
		res.StepsSinceCheckpoint,
		len(res.Branches),
		res.SnapshotsCount,
		res.PinnedLessonsCount,
	)
	if res.LastGreenID != "" {
		fmt.Fprintf(stdout, "\tlast_green=%s", res.LastGreenID)
	}
	fmt.Fprintln(stdout)
	return nil
}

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
	jsonOut := fs.Bool("json", false, "output JSON lines per convergence pass")
	if err := fs.Parse(args); err != nil {
		return err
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
		Debounce: *debounce,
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
		fmt.Fprintln(stdout, "usage: rewit truth <add|list|pin|unpin|lessons|reconcile|gc> [flags]")
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("truth "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	idFlag := fs.String("id", "", "claim ID (for pin/unpin)")
	stepID := fs.String("step", "", "step ID")
	snapID := fs.String("snapshot", "", "snapshot ID")
	summary := fs.String("summary", "", "claim summary")
	supersedes := fs.String("supersedes", "", "older claim ID superseded by this claim")
	statusFilter := fs.String("status", "", "filter claims by status (active|stale|superseded)")
	pin := fs.Bool("pin", false, "pin claim so it persists across commits and rewinds")
	pinnedOnly := fs.Bool("pinned", false, "list only pinned claims")
	tagsFlag := fs.String("tags", "", "comma-separated tags for claim")
	evidenceFlag := fs.String("evidence", "", "comma-separated workspace-relative file paths backing this claim")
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
		var evidence []truth.FileEvidence
		if evPaths := splitCSV(*evidenceFlag); len(evPaths) > 0 {
			snapStore, err := snapshot.NewStore(*ws)
			if err != nil {
				return err
			}
			evidence, err = truth.CaptureEvidence(snapStore, targetSnap, evPaths)
			if err != nil {
				return err
			}
		}
		claim, err := truthStore.Add(truth.Claim{
			StepID:       targetStep,
			SnapshotID:   targetSnap,
			Branch:       targetBranch,
			Summary:      *summary,
			Pinned:       *pin,
			Tags:         splitCSV(*tagsFlag),
			Evidence:     evidence,
			SupersedesID: *supersedes,
		})
		if err != nil {
			return err
		}
		if claim.Pinned {
			if _, _, err := truthStore.SyncLessonsFile(*ws); err != nil {
				return err
			}
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claim)
		}
		pinLabel := ""
		if claim.Pinned {
			pinLabel = "\tpinned=true"
		}
		fmt.Fprintf(stdout, "%s\tstatus=%s\tstep=%s%s\t%s\n", claim.ID, claim.Status, claim.StepID, pinLabel, claim.Summary)
		return nil

	case "pin", "unpin":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" {
			return fmt.Errorf("rewit truth %s: claim ID is required", sub)
		}
		claim, err := truthStore.SetPinned(targetID, sub == "pin")
		if err != nil {
			return err
		}
		if _, _, err := truthStore.SyncLessonsFile(*ws); err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claim)
		}
		fmt.Fprintf(stdout, "%s\tpinned=%v\tstatus=%s\t%s\n", claim.ID, claim.Pinned, claim.Status, claim.Summary)
		return nil

	case "lessons":
		pinned := truthStore.PinnedClaims()
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(pinned)
		}
		fmt.Fprint(stdout, truthStore.FormatLessonsMarkdown())
		return nil

	case "list":
		claims := truthStore.List(truth.ClaimStatus(*statusFilter))
		if *pinnedOnly {
			var filtered []truth.Claim
			for _, c := range claims {
				if c.Pinned {
					filtered = append(filtered, c)
				}
			}
			claims = filtered
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claims)
		}
		for _, c := range claims {
			pinTag := ""
			if c.Pinned {
				pinTag = "[pinned] "
			}
			evTag := ""
			if len(c.Evidence) > 0 {
				paths := make([]string, len(c.Evidence))
				for i, e := range c.Evidence {
					paths[i] = e.Path
				}
				evTag = fmt.Sprintf("\tevidence=%s", strings.Join(paths, ","))
			}
			fmt.Fprintf(stdout, "%s\t[%s]\t%sstep=%s%s\t%s\n", c.ID, c.Status, pinTag, c.StepID, evTag, c.Summary)
		}
		return nil

	case "reconcile":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		snapStore, err := snapshot.NewStore(*ws)
		if err != nil {
			return err
		}
		rep, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, *headID)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rep)
		}
		fmt.Fprintf(stdout, "reconciled head=%s active=%d stale=%d superseded=%d drifted=%d\n",
			rep.HeadID, rep.Active, rep.Stale, rep.Superseded, len(rep.DriftedPaths))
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
	all := fs.Bool("all", false, "render full history instead of starting from latest checkpoint")
	outFile := fs.String("o", "", "optional output file path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	var rootID string
	if !*all {
		rootID = dagStore.LatestCheckpointID()
	}
	rendered, err := dagStore.RenderTreeFrom(dag.TreeFormat(*format), rootID)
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

type hookToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Arguments json.RawMessage `json:"arguments"`
	Args      json.RawMessage `json:"args"`
	Output    json.RawMessage `json:"output"`
	Result    json.RawMessage `json:"result"`
	Response  json.RawMessage `json:"response"`
	ExitCode  *int            `json:"exitCode"`
	ExitSnake *int            `json:"exit_code"`
	IsError   bool            `json:"isError"`
	IsErrSnk  bool            `json:"is_error"`
}

type hookPayload struct {
	CWD            string          `json:"cwd"`
	WorkspacePaths []string        `json:"workspacePaths"`
	WorkspaceSnk   []string        `json:"workspace_paths"`
	ConversationID string          `json:"conversationId"`
	ConversationSn string          `json:"conversation_id"`
	SessionID      string          `json:"sessionId"`
	SessionSnk     string          `json:"session_id"`
	HookEventName  string          `json:"hookEventName"`
	HookEventSnk   string          `json:"hook_event_name"`
	Event          string          `json:"event"`
	ToolCall       *hookToolCall   `json:"toolCall"`
	ToolCallSnk    *hookToolCall   `json:"tool_call"`
	ToolName       string          `json:"toolName"`
	ToolNameSnk    string          `json:"tool_name"`
	ToolUseID      string          `json:"toolUseId"`
	ToolUseIDSnk   string          `json:"tool_use_id"`
	ToolInput      json.RawMessage `json:"toolInput"`
	ToolInputSnk   json.RawMessage `json:"tool_input"`
	ToolOutput     json.RawMessage `json:"toolOutput"`
	ToolOutputSnk  json.RawMessage `json:"tool_output"`
	ToolResp       json.RawMessage `json:"toolResponse"`
	ToolRespSnk    json.RawMessage `json:"tool_response"`
}

type hookResult struct {
	Step   dag.StepNode   `json:"step"`
	ToolIO *replay.ToolIO `json:"tool_io,omitempty"`
}

func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wsFlag := fs.String("C", "", "workspace directory override (defaults to payload cwd/workspacePaths)")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	skipUnchanged := fs.Bool("skip-unchanged", true, "reuse parent snapshot when no files changed")
	keepFlag := fs.Int("keep", 32, "rolling window: keep at most N newest snapshots (0 disables)")
	injectCtx := fs.Bool("inject-context", false, "emit Antigravity hook JSON (injectSteps on SessionStart, {} otherwise)")
	quiet := fs.Bool("quiet", false, "suppress stdout output")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	raw, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("rewit hook: read stdin: %w", err)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}

	var p hookPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("rewit hook: parse payload: %w", err)
	}

	ws := *wsFlag
	if ws == "" {
		ws = firstNonEmpty(p.CWD, firstElem(p.WorkspacePaths), firstElem(p.WorkspaceSnk))
		if ws == "" {
			return nil
		}
		info, statErr := os.Stat(ws)
		if statErr != nil || !info.IsDir() {
			return nil
		}
	}

	convID := firstNonEmpty(p.ConversationID, p.ConversationSn)
	sessionID := firstNonEmpty(p.SessionID, p.SessionSnk)
	eventName := firstNonEmpty(p.HookEventName, p.HookEventSnk, p.Event, "hook")

	tc := p.ToolCall
	if tc == nil {
		tc = p.ToolCallSnk
	}
	var toolID, toolName, toolInput, toolOutput string
	var exitCode int
	if tc != nil {
		toolID = tc.ID
		toolName = tc.Name
		toolInput = firstRawString(tc.Input, tc.Arguments, tc.Args)
		toolOutput = firstRawString(tc.Output, tc.Result, tc.Response)
		if tc.ExitCode != nil {
			exitCode = *tc.ExitCode
		} else if tc.ExitSnake != nil {
			exitCode = *tc.ExitSnake
		} else if tc.IsError || tc.IsErrSnk {
			exitCode = 1
		}
	}
	if toolName == "" {
		toolName = firstNonEmpty(p.ToolName, p.ToolNameSnk)
	}
	if toolID == "" {
		toolID = firstNonEmpty(p.ToolUseID, p.ToolUseIDSnk)
	}
	if toolInput == "" {
		toolInput = firstRawString(p.ToolInput, p.ToolInputSnk)
	}
	if toolOutput == "" {
		toolOutput = firstRawString(p.ToolOutput, p.ToolOutputSnk, p.ToolResp, p.ToolRespSnk)
	}

	note := eventName
	if toolName != "" {
		note = eventName + ":" + toolName
	}

	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		return err
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		return err
	}
	snapOpts := parseOptions(*ignoreFlag)
	snapOpts.ParentID = headSnapshotID(dagStore, *branch)
	snapOpts.SkipIfUnchanged = *skipUnchanged
	snapInfo, err := snapStore.Create("", snapOpts)
	if err != nil {
		return err
	}
	if *keepFlag > 0 && snapInfo.ID != snapOpts.ParentID {
		if _, err := snapStore.PruneKeep(*keepFlag, false); err != nil {
			return err
		}
	}
	verified := toolName != "" && exitCode == 0 && isVerificationCommand(toolName, toolInput)
	verifiedBy := ""
	if verified {
		verifiedBy = toolName
	}
	node, err := dagStore.AppendNode(dag.StepNode{
		Branch:         *branch,
		SnapshotID:     snapInfo.ID,
		GitRef:         snapInfo.GitRef,
		ConversationID: convID,
		SessionID:      sessionID,
		TraceID:        toolID,
		Note:           note,
		Verified:       verified,
		VerifiedBy:     verifiedBy,
	})
	if err != nil {
		return err
	}

	var recorded *replay.ToolIO
	if toolName != "" {
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return err
		}
		rec, err := replayStore.Record(replay.ToolIO{
			StepID:   node.ID,
			ToolName: toolName,
			Input:    toolInput,
			Output:   toolOutput,
			ExitCode: exitCode,
		})
		if err != nil {
			return err
		}
		recorded = &rec
	}

	if *injectCtx {
		if strings.EqualFold(eventName, "SessionStart") {
			if msg := buildSessionStartContext(ws, dagStore); msg != "" {
				return json.NewEncoder(stdout).Encode(map[string]any{
					"injectSteps": []map[string]any{
						{
							"systemMessage": map[string]any{
								"systemMessage": msg,
							},
						},
					},
				})
			}
		}
		fmt.Fprintln(stdout, "{}")
		return nil
	}
	if *quiet {
		return nil
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(hookResult{Step: node, ToolIO: recorded})
	}
	if recorded != nil {
		fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\ttool_io=%s\n", node.ID, node.Branch, node.SnapshotID, recorded.ID)
	} else {
		fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\n", node.ID, node.Branch, node.SnapshotID)
	}
	return nil
}

// buildSessionStartContext renders a concise intra-commit brief (status, active
// user decisions, and pinned cross-commit lessons) for SessionStart injection.
func buildSessionStartContext(ws string, dagStore *dag.FileStore) string {
	st := dagStore.Status()
	decisions := dagStore.Decisions(st.ActiveBranch)

	var pinned []truth.Claim
	if truthStore, err := truth.NewFileStore(ws); err == nil {
		pinned = truthStore.PinnedClaims()
	}

	// Only inject when there is meaningful prior state beyond the brand-new SessionStart step.
	if st.StepsSinceCheckpoint <= 1 && len(decisions) == 0 && len(pinned) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[rewit context] branch=%s steps_since_checkpoint=%d", st.ActiveBranch, st.StepsSinceCheckpoint)
	if st.LastGreenID != "" {
		fmt.Fprintf(&b, " last_green=%s", st.LastGreenID)
	}
	b.WriteByte('\n')

	if len(decisions) > 0 {
		b.WriteString("Active User Decisions:\n")
		limit := len(decisions)
		start := 0
		if limit > 5 {
			start = limit - 5
		}
		for _, rec := range decisions[start:] {
			fmt.Fprintf(&b, "- [%s] %s", rec.Decision.Scope, rec.Decision.Choice)
			if rec.Decision.Rationale != "" {
				fmt.Fprintf(&b, " (%s)", rec.Decision.Rationale)
			}
			b.WriteByte('\n')
		}
	}

	if len(pinned) > 0 {
		b.WriteString("Pinned Cross-Commit Lessons:\n")
		limit := len(pinned)
		start := 0
		if limit > 8 {
			start = limit - 8
		}
		for _, c := range pinned[start:] {
			fmt.Fprintf(&b, "- %s", c.Summary)
			if len(c.Tags) > 0 {
				fmt.Fprintf(&b, " [%s]", strings.Join(c.Tags, ", "))
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

func runHandoff(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("handoff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	baseRef := fs.String("base", "", "base step ID or branch (defaults to target parent)")
	targetRef := fs.String("target", "", "target step ID or branch (defaults to active HEAD)")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	structural := fs.Bool("structural", false, "include optional difft structural JSON on modified files")
	format := fs.String("format", "markdown", "output format: markdown | json")
	jsonOut := fs.Bool("json", false, "output JSON (shorthand for -format json)")
	outFile := fs.String("o", "", "optional output file path")
	if err := fs.Parse(args); err != nil {
		return err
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
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	var targetNode dag.StepNode
	if *targetRef != "" {
		targetNode, err = resolveNodeRef(dagStore, *targetRef)
		if err != nil {
			return err
		}
	} else {
		var ok bool
		targetNode, ok = dagStore.Head()
		if !ok {
			return fmt.Errorf("rewit handoff: no active head in %s", *ws)
		}
	}

	var baseNode dag.StepNode
	if *baseRef != "" {
		baseNode, err = resolveNodeRef(dagStore, *baseRef)
		if err != nil {
			return err
		}
	} else if targetNode.ParentID != "" {
		baseNode, err = dagStore.Get(targetNode.ParentID)
		if err != nil {
			return err
		}
	}

	pack, err := handoff.Build(context.Background(), handoff.BuildOptions{
		BaseNode:       baseNode,
		TargetNode:     targetNode,
		DAGStore:       dagStore,
		SnapStore:      snapStore,
		ReplayStore:    replayStore,
		TruthStore:     truthStore,
		Ignore:         parseOptions(*ignoreFlag).Ignore,
		WithStructural: *structural,
	})
	if err != nil {
		return err
	}

	outFormat := *format
	if *jsonOut {
		outFormat = "json"
	}

	var rendered string
	switch outFormat {
	case "json":
		data, err := json.MarshalIndent(pack, "", "  ")
		if err != nil {
			return fmt.Errorf("rewit handoff: encode json: %w", err)
		}
		rendered = string(data) + "\n"
	case "markdown", "md":
		rendered = handoff.RenderMarkdown(pack)
	default:
		return fmt.Errorf("rewit handoff: unknown format %q (expected markdown or json)", outFormat)
	}

	if *outFile != "" {
		if err := os.WriteFile(*outFile, []byte(rendered), 0o644); err != nil {
			return fmt.Errorf("rewit handoff: write %s: %w", *outFile, err)
		}
		fmt.Fprintf(stdout, "wrote handoff (%s) to %s\n", outFormat, *outFile)
		return nil
	}
	fmt.Fprint(stdout, rendered)
	return nil
}

func runSummarize(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("summarize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	baseRef := fs.String("base", "", "base step ID or branch (defaults to latest checkpoint or root)")
	targetRef := fs.String("target", "", "target step ID or branch (defaults to active HEAD)")
	title := fs.String("title", "", "optional commit subject line override")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	structural := fs.Bool("structural", false, "include optional difft structural JSON on modified files")
	format := fs.String("format", "commit", "output format: commit | pr | markdown | json")
	jsonOut := fs.Bool("json", false, "output JSON (shorthand for -format json)")
	outFile := fs.String("o", "", "optional output file path")
	if err := fs.Parse(args); err != nil {
		return err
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
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	var targetNode dag.StepNode
	if *targetRef != "" {
		n, err := resolveNodeRef(dagStore, *targetRef)
		if err != nil {
			return err
		}
		targetNode = n
	} else {
		head, ok := dagStore.Head()
		if !ok {
			return fmt.Errorf("rewit summarize: no steps recorded yet")
		}
		targetNode = head
	}

	var baseNode dag.StepNode
	if *baseRef != "" {
		n, err := resolveNodeRef(dagStore, *baseRef)
		if err != nil {
			return err
		}
		baseNode = n
	} else if cpID := dagStore.LatestCheckpointID(); cpID != "" && cpID != targetNode.ID {
		if n, err := dagStore.Get(cpID); err == nil {
			baseNode = n
		}
	} else if ancestors, err := dagStore.Ancestors(targetNode.ID); err == nil && len(ancestors) > 1 {
		baseNode = ancestors[0]
	}

	summary, err := handoff.BuildSummary(context.Background(), handoff.SummarizeOptions{
		BaseNode:       baseNode,
		TargetNode:     targetNode,
		DAGStore:       dagStore,
		SnapStore:      snapStore,
		ReplayStore:    replayStore,
		TruthStore:     truthStore,
		Ignore:         parseOptions(*ignoreFlag).Ignore,
		WithStructural: *structural,
		Title:          *title,
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		*format = "json"
	}

	var rendered string
	switch strings.ToLower(*format) {
	case "json":
		data, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			return err
		}
		rendered = string(data) + "\n"
	case "pr", "markdown", "md":
		rendered = handoff.RenderPRMarkdown(summary)
	case "commit":
		rendered = handoff.RenderCommitMessage(summary)
	default:
		return fmt.Errorf("rewit summarize: unknown format %q", *format)
	}

	if *outFile != "" {
		if err := os.WriteFile(*outFile, []byte(rendered), 0o644); err != nil {
			return fmt.Errorf("rewit summarize: write %s: %w", *outFile, err)
		}
		fmt.Fprintf(stdout, "wrote %s summary to %s\n", *format, *outFile)
		return nil
	}
	fmt.Fprint(stdout, rendered)
	return nil
}

type applyResult struct {
	Report diff.ApplyReport `json:"report"`
	Step   *dag.StepNode    `json:"step,omitempty"`
}

func runApply(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	baseRef := fs.String("base", "", "base step ID or branch (defaults to LCA or latest checkpoint)")
	targetRef := fs.String("target", "", "target step ID or branch to apply")
	pathsFlag := fs.String("path", "", "comma-separated relative paths or prefixes to apply")
	conflictPolicy := fs.String("conflict", "markers", "merge conflict policy: markers|fail|ours|theirs")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	note := fs.String("note", "", "optional step note")
	df := bindDecisionFlags(fs)
	noStep := fs.Bool("no-step", false, "do not record a new causal step after applying")
	dryRun := fs.Bool("dry-run", false, "preview net file deltas without modifying workspace")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := *targetRef
	if target == "" && fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	if target == "" {
		return fmt.Errorf("rewit apply: target step or branch is required")
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}

	targetNode, err := resolveNodeRef(dagStore, target)
	if err != nil {
		return err
	}
	var baseNode dag.StepNode
	if *baseRef != "" {
		baseNode, err = resolveNodeRef(dagStore, *baseRef)
		if err != nil {
			return err
		}
	} else {
		baseNode = diff.FindBaseNode(dagStore, targetNode)
	}

	report, err := diff.ApplyNodes(diff.ApplyOptions{
		BaseNode:       baseNode,
		TargetNode:     targetNode,
		SnapStore:      snapStore,
		Paths:          splitCSV(*pathsFlag),
		Ignore:         parseOptions(*ignoreFlag).Ignore,
		ConflictPolicy: *conflictPolicy,
		DryRun:         *dryRun,
	})
	if err != nil {
		return err
	}

	res := applyResult{Report: report}
	if !*dryRun && !*noStep && len(report.Applied) > 0 {
		parentSnap := headSnapshotID(dagStore, "")
		snapInfo, err := snapStore.Create("", snapshot.Options{
			ParentID: parentSnap,
			Ignore:   parseOptions(*ignoreFlag).Ignore,
		})
		if err != nil {
			return err
		}
		stepNote := *note
		if stepNote == "" {
			stepNote = fmt.Sprintf("apply %s (%d files)", target, len(report.Applied))
		}
		node, err := dagStore.AppendNode(dag.StepNode{
			SnapshotID: snapInfo.ID,
			GitRef:     snapInfo.GitRef,
			Note:       stepNote,
			Decision:   df.build(),
		})
		if err != nil {
			return err
		}
		res.Step = &node
	}

	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprintf(stdout, "apply %s..%s\tfiles=%d\tmerged=%d\tconflicts=%d\tdry_run=%v\n",
		report.BaseNodeID, report.TargetNodeID, len(report.Applied), len(report.Merged), len(report.Conflicts), report.DryRun)
	for _, f := range report.Applied {
		fmt.Fprintf(stdout, "  [%s] %s\n", f.Status, f.Path)
	}
	for _, m := range report.Merged {
		fmt.Fprintf(stdout, "  [merged] %s\n", m)
	}
	for _, c := range report.Conflicts {
		fmt.Fprintf(stdout, "  [conflict:%s] %s (%s)\n", c.Resolution, c.Path, c.Reason)
	}
	if res.Step != nil {
		fmt.Fprintf(stdout, "recorded step %s (%s)\n", res.Step.ID, res.Step.Note)
	}
	return nil
}

type checkpointResult struct {
	Step         *dag.StepNode  `json:"step,omitempty"`
	Snapshot     *snapshot.Info `json:"snapshot,omitempty"`
	Pruned       []string       `json:"pruned,omitempty"`
	LessonsCount int            `json:"lessons_count,omitempty"`
	LessonsPath  string         `json:"lessons_path,omitempty"`
	DryRun       bool           `json:"dry_run,omitempty"`
}

func runCheckpoint(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("checkpoint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	note := fs.String("note", "checkpoint", "checkpoint step note")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	dryRun := fs.Bool("dry-run", false, "preview snapshots to prune without modifying state")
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

	if *dryRun {
		infos, err := snapStore.List()
		if err != nil {
			return err
		}
		pruned := make([]string, 0, len(infos))
		for _, info := range infos {
			pruned = append(pruned, info.ID)
		}
		res := checkpointResult{Pruned: pruned, DryRun: true}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(res)
		}
		fmt.Fprintf(stdout, "checkpoint dry_run=true\twould_prune=%d\n", len(pruned))
		return nil
	}

	// Create a fresh self-contained baseline snapshot (ParentID = "") so older
	// snapshots can be deleted immediately without file promotion.
	snapInfo, err := snapStore.Create("", parseOptions(*ignoreFlag))
	if err != nil {
		return err
	}
	node, err := dagStore.AppendNode(dag.StepNode{
		Branch:     *branch,
		SnapshotID: snapInfo.ID,
		GitRef:     snapInfo.GitRef,
		Note:       *note,
	})
	if err != nil {
		return err
	}
	pruned, err := snapStore.PruneBefore(snapInfo.ID, false)
	if err != nil {
		return err
	}

	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}
	lessonsPath, lessonsCount, err := truthStore.SyncLessonsFile(*ws)
	if err != nil {
		return err
	}

	res := checkpointResult{
		Step:         &node,
		Snapshot:     &snapInfo,
		Pruned:       pruned,
		LessonsCount: lessonsCount,
	}
	if lessonsCount > 0 {
		res.LessonsPath = lessonsPath
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprintf(stdout, "%s\tsnapshot=%s\tgit=%s\tpruned=%d\tlessons=%d\n", node.ID, snapInfo.ID, snapInfo.GitRef, len(pruned), lessonsCount)
	return nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ", ") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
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

func headSnapshotID(dagStore *dag.FileStore, branch string) string {
	if dagStore == nil {
		return ""
	}
	if branch == "" {
		if head, ok := dagStore.Head(); ok {
			return head.SnapshotID
		}
		return ""
	}
	branches, _ := dagStore.Branches()
	headID, ok := branches[branch]
	if !ok {
		return ""
	}
	head, err := dagStore.Get(headID)
	if err != nil {
		return ""
	}
	return head.SnapshotID
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstElem(vals []string) string {
	if len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func firstRawString(vals ...json.RawMessage) string {
	for _, raw := range vals {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return compact.String()
		}
		return string(trimmed)
	}
	return ""
}
