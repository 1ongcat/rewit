package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"rewit/internal/blackbox"
	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/handoff"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func runDiff(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	structural := fs.Bool("structural", false, "include optional difft structural JSON on modified files")
	causalDiff := fs.Bool("causal", false, "compare recorded runtime causality and report First Divergence")
	sessionDiff := fs.Bool("session", false, "compare two agent session transcripts (Replay Diff + First Trajectory Divergence)")
	geminyA := fs.String("geminy-a", "", "optional geminy --events JSONL for session A (used with -session)")
	geminyB := fs.String("geminy-b", "", "optional geminy --events JSONL for session B (used with -session)")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sessionDiff {
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: rewit diff -session [-geminy-a path] [-geminy-b path] [-json] <session_a|conv_id> <session_b|conv_id|latest>")
		}
		sessA := blackbox.ResolveSessionRef(fs.Arg(0))
		sessB := blackbox.ResolveSessionRef(fs.Arg(1))
		sd, err := blackbox.CompareSessionFiles(sessA, sessB, strings.TrimSpace(*geminyA), strings.TrimSpace(*geminyB), blackbox.DefaultDiagnoseOptions())
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(sd)
		}
		fmt.Fprint(stdout, blackbox.FormatSessionDiffText(sd))
		return nil
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: rewit diff [-C dir] [-structural] [-causal] [-json] <left-step-or-branch> <right-step-or-branch> | rewit diff -session <session_a.jsonl> <session_b.jsonl>")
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
		WithCausal:     *causalDiff,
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
	if td.Trajectory != nil {
		fmt.Fprintf(stdout, "trajectory: exact=%.2f in_order=%.2f any_order=%.2f precision=%.2f recall=%.2f\n",
			td.Trajectory.ExactMatch, td.Trajectory.InOrderMatch, td.Trajectory.AnyOrderMatch,
			td.Trajectory.Precision, td.Trajectory.Recall)
	}
	if td.Causality != nil {
		if td.Causality.FirstDivergence != nil {
			fmt.Fprintf(stdout, "first divergence [%s]: %s\n", td.Causality.FirstDivergence.Kind, td.Causality.FirstDivergence.Summary)
		} else {
			fmt.Fprintf(stdout, "causality: no runtime divergence detected\n")
		}
		for _, d := range td.Causality.EnvDiffs {
			fmt.Fprintf(stdout, "  [env] %s\n", d.Summary)
		}
		for _, d := range td.Causality.FileReadDiffs {
			fmt.Fprintf(stdout, "  [file_read] %s\n", d.Summary)
		}
		for _, d := range td.Causality.SubprocessDiffs {
			fmt.Fprintf(stdout, "  [subprocess] %s\n", d.Summary)
		}
		for _, d := range td.Causality.NetDiffs {
			fmt.Fprintf(stdout, "  [net] %s\n", d.Summary)
		}
	}
	return nil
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
	transferTo := fs.String("transfer-to", "", "target agent ID for EventActions.TransferToAgent")
	transferReason := fs.String("transfer-reason", "", "reason for agent transfer")
	escalate := fs.Bool("escalate", false, "set EventActions.Escalate=true")
	profileScope := fs.String("profile-scope", "", "STRUCTURED_PROFILE scope (APFS xattr store)")
	profileSchema := fs.String("profile-schema", "", "STRUCTURED_PROFILE schema ID")
	var profileSets stringSliceFlag
	fs.Var(&profileSets, "profile-set", "set STRUCTURED_PROFILE field as key=value (repeatable)")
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

	var actions *handoff.EventActions
	if *transferTo != "" || *transferReason != "" || *escalate {
		actions = &handoff.EventActions{
			TransferToAgent: *transferTo,
			TransferReason:  *transferReason,
			Escalate:        *escalate,
		}
	}

	var profile map[string]string
	if *profileScope != "" && *profileSchema != "" {
		pStore, err := handoff.NewStructuredProfileStore(*ws)
		if err != nil {
			return err
		}
		for _, kv := range profileSets {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
				return fmt.Errorf("rewit handoff: invalid -profile-set %q (expected key=value)", kv)
			}
			if err := pStore.SetField(*profileScope, *profileSchema, strings.TrimSpace(parts[0]), parts[1]); err != nil {
				return err
			}
		}
		profile, err = pStore.RetrieveProfile(*profileScope, *profileSchema)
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
		Actions:        actions,
		Profile:        profile,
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
