package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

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
			if rec.Decision.Intent != "" {
				line += fmt.Sprintf("\tintent=%q", rec.Decision.Intent)
			}
			if len(rec.Decision.Rejected) > 0 {
				line += fmt.Sprintf("\trejected=%q", strings.Join(rec.Decision.Rejected, ","))
			}
			if rec.Decision.Rationale != "" {
				line += fmt.Sprintf("\trationale=%q", rec.Decision.Rationale)
			}
			if len(rec.Decision.Opinions) > 0 {
				line += fmt.Sprintf("\topinions=%d", len(rec.Decision.Opinions))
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
		seqTag := ""
		if n.Seq > 0 {
			seqTag = fmt.Sprintf("\t#%d", n.Seq)
		}
		agentTag := ""
		if n.AgentStepIdx != nil {
			agentTag = fmt.Sprintf("\tagent_step=%d", *n.AgentStepIdx)
		}
		greenTag := ""
		if n.Verified {
			greenTag = "\t[green]"
		}
		decisionTag := ""
		if n.Decision != nil && !n.Decision.IsEmpty() {
			decisionTag = fmt.Sprintf("\tdecision=%q", n.Decision.Choice)
		}
		if n.GitRef != "" {
			fmt.Fprintf(stdout, "%s%s%s\tbranch=%s\tgit=%s\tsnapshot=%s\tparent=%s%s%s\t%s\n", n.ID, seqTag, agentTag, n.Branch, n.GitRef, n.SnapshotID, n.ParentID, greenTag, decisionTag, n.Note)
		} else {
			fmt.Fprintf(stdout, "%s%s%s\tbranch=%s\tsnapshot=%s\tparent=%s%s%s\t%s\n", n.ID, seqTag, agentTag, n.Branch, n.SnapshotID, n.ParentID, greenTag, decisionTag, n.Note)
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
	fmt.Fprintf(stdout, "branch=%s\thead=%s", res.ActiveBranch, res.HeadID)
	if res.HeadSeq > 0 {
		fmt.Fprintf(stdout, "\tstep=#%d", res.HeadSeq)
	}
	if res.HeadAgentStepIdx != nil {
		fmt.Fprintf(stdout, "\tagent_step=%d", *res.HeadAgentStepIdx)
	}
	fmt.Fprintf(stdout, "\tcheckpoint=%s\tsteps=%d\tbranches=%d\tsnapshots=%d\tlessons=%d",
		res.LatestCheckpointID,
		res.StepsSinceCheckpoint,
		len(res.Branches),
		res.SnapshotsCount,
		res.PinnedLessonsCount,
	)
	if res.LastGreenID != "" {
		if res.LastGreenSeq > 0 {
			fmt.Fprintf(stdout, "\tlast_green=%s(#%d)", res.LastGreenID, res.LastGreenSeq)
		} else {
			fmt.Fprintf(stdout, "\tlast_green=%s", res.LastGreenID)
		}
	}
	fmt.Fprintln(stdout)
	return nil
}

func runTree(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tree", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	format := fs.String("format", "ascii", "tree format: ascii | mermaid")
	all := fs.Bool("all", false, "render full history instead of starting from latest checkpoint")
	lineageRef := fs.String("lineage", "", "query bounded causal lineage subgraph starting from step ID or branch")
	maxHops := fs.Int("max-hops", 0, "max BFS hops for -lineage subgraph (0 = unbounded)")
	maxNodes := fs.Int("max-nodes", dag.DefaultMaxLineageNodes, "hard node cap for -lineage subgraph")
	branchScope := fs.String("branch-scope", "", "filter nodes by dot-separated branch scope (e.g. main.try_a)")
	includeChildren := fs.Bool("include-children", true, "include nested dot-separated child branches in -branch-scope")
	jsonOut := fs.Bool("json", false, "output JSON (for -lineage or -branch-scope)")
	outFile := fs.String("o", "", "optional output file path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}

	if *lineageRef != "" || *maxHops > 0 {
		startID := *lineageRef
		if startID == "" {
			if head, ok := dagStore.Head(); ok {
				startID = head.ID
			}
		} else if n, err := resolveNodeRef(dagStore, startID); err == nil {
			startID = n.ID
		}
		if startID == "" {
			return fmt.Errorf("rewit tree: no start node for lineage query")
		}
		sub, err := dagStore.QueryLineageSubgraph(startID, *maxHops, *maxNodes)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(sub)
		}
		fmt.Fprintf(stdout, "lineage root=%s hops=%d nodes=%d edges=%d\n", sub.RootID, sub.HopsWalked, len(sub.Nodes), len(sub.Edges))
		for _, n := range sub.Nodes {
			fmt.Fprintf(stdout, "  %s\tbranch=%s\tartifact=%s\texec=%s\t%s\n", n.ID, n.Branch, n.ArtifactState, n.ExecutionState, n.Note)
		}
		for _, e := range sub.Edges {
			fmt.Fprintf(stdout, "  %s -[%s]-> %s\n", e.ExecutionID, e.Type, e.ArtifactID)
		}
		return nil
	}

	if *branchScope != "" {
		nodes := dagStore.NodesInBranchScope(*branchScope, *includeChildren)
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(nodes)
		}
		parent := dag.ParentBranch(*branchScope)
		fmt.Fprintf(stdout, "branch_scope=%s parent=%q include_children=%v count=%d\n", *branchScope, parent, *includeChildren, len(nodes))
		for _, n := range nodes {
			fmt.Fprintf(stdout, "  %s\tbranch=%s\tsnapshot=%s\t%s\n", n.ID, n.Branch, n.SnapshotID, n.Note)
		}
		return nil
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

type checkpointResult struct {
	Step            *dag.StepNode  `json:"step,omitempty"`
	Snapshot        *snapshot.Info `json:"snapshot,omitempty"`
	Pruned          []string       `json:"pruned,omitempty"`
	ArchivedEntries int            `json:"archived_entries,omitempty"`
	ArchiveFiles    []string       `json:"archive_files,omitempty"`
	LessonsCount    int            `json:"lessons_count,omitempty"`
	LessonsPath     string         `json:"lessons_path,omitempty"`
	DryRun          bool           `json:"dry_run,omitempty"`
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
	archiveRep, err := dagStore.ArchiveBeforeLatestCheckpoint()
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
		Step:            &node,
		Snapshot:        &snapInfo,
		Pruned:          pruned,
		ArchivedEntries: archiveRep.ArchivedEntries,
		ArchiveFiles:    archiveRep.ArchiveFiles,
		LessonsCount:    lessonsCount,
	}
	if lessonsCount > 0 {
		res.LessonsPath = lessonsPath
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprintf(stdout, "%s\tsnapshot=%s\tgit=%s\tpruned=%d\tarchived=%d\tlessons=%d\n", node.ID, snapInfo.ID, snapInfo.GitRef, len(pruned), archiveRep.ArchivedEntries, lessonsCount)
	return nil
}
