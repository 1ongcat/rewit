package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"rewit/internal/blackbox"
	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/handoff"
	"rewit/internal/matrix"
	"rewit/internal/replay"
	"rewit/internal/search"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
)

func (s *Server) callTool(ctx context.Context, p toolCallParams) toolResult {
	var args map[string]any
	if len(p.Arguments) > 0 {
		if err := json.Unmarshal(p.Arguments, &args); err != nil {
			return errorResult(fmt.Errorf("invalid arguments: %w", err))
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	ws := s.resolveWS(strArg(args, "workspace"))

	switch p.Name {
	case "rewit_step":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		branch := strArg(args, "branch")
		snapOpts := snapshot.Options{ParentID: headSnapshotID(dagStore, branch)}
		snapInfo, err := snapStore.Create("", snapOpts)
		if err != nil {
			return errorResult(err)
		}
		node, err := dagStore.AppendNode(dag.StepNode{
			Branch:         branch,
			SnapshotID:     snapInfo.ID,
			GitRef:         snapInfo.GitRef,
			ConversationID: strArg(args, "conv_id"),
			SessionID:      strArg(args, "session_id"),
			TraceID:        strArg(args, "trace_id"),
			Note:           strArg(args, "note"),
			Verified:       boolArg(args, "green"),
			Decision:       decisionArg(args),
		})
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(node)

	case "rewit_rewind":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		target := strArg(args, "target")
		if boolArg(args, "last_green") {
			target = dagStore.LastVerifiedID()
			if target == "" {
				return errorResult(fmt.Errorf("no verified/green step found on active timeline"))
			}
		}
		node, err := dagStore.RewindWithDecision(target, decisionArg(args))
		if err != nil {
			return errorResult(err)
		}
		if err := snapStore.Restore(node.SnapshotID, snapshot.Options{}); err != nil {
			return errorResult(err)
		}
		return jsonResult(node)

	case "rewit_fork":
		_, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		fromNode, err := resolveNodeRef(dagStore, strArg(args, "from"))
		if err != nil {
			return errorResult(err)
		}
		forked, err := dagStore.ForkWithDecision(fromNode.ID, strArg(args, "branch"), decisionArg(args))
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(forked)

	case "rewit_diff":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		left, err := resolveNodeRef(dagStore, strArg(args, "left"))
		if err != nil {
			return errorResult(err)
		}
		right, err := resolveNodeRef(dagStore, strArg(args, "right"))
		if err != nil {
			return errorResult(err)
		}
		td, err := diff.CompareNodes(left, right, snapStore, replayStore, diff.CompareOptions{
			WithStructural: boolArg(args, "structural"),
		})
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(td)

	case "rewit_status":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		snaps, err := snapStore.List()
		if err != nil {
			return errorResult(err)
		}
		st := dagStore.Status()
		return jsonResult(map[string]any{
			"active_branch":          st.ActiveBranch,
			"head_id":                st.HeadID,
			"head_snapshot_id":       st.HeadSnapshotID,
			"head_git_ref":           st.HeadGitRef,
			"latest_checkpoint_id":   st.LatestCheckpointID,
			"steps_since_checkpoint": st.StepsSinceCheckpoint,
			"last_green_id":          st.LastGreenID,
			"branches":               st.Branches,
			"snapshots_count":        len(snaps),
			"pinned_lessons_count":   len(truthStore.PinnedClaims()),
		})

	case "rewit_apply":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		targetRef := strArg(args, "target")
		targetNode, err := resolveNodeRef(dagStore, targetRef)
		if err != nil {
			return errorResult(err)
		}
		var baseNode dag.StepNode
		if bRef := strArg(args, "base"); bRef != "" {
			baseNode, err = resolveNodeRef(dagStore, bRef)
			if err != nil {
				return errorResult(err)
			}
		} else {
			baseNode = diff.FindBaseNode(dagStore, targetNode)
		}
		dryRun := boolArg(args, "dry_run")
		noStep := boolArg(args, "no_step")
		report, err := diff.ApplyNodes(diff.ApplyOptions{
			BaseNode:       baseNode,
			TargetNode:     targetNode,
			SnapStore:      snapStore,
			Paths:          strSliceArg(args, "paths"),
			ConflictPolicy: strArg(args, "conflict"),
			DryRun:         dryRun,
		})
		if err != nil {
			return errorResult(err)
		}
		out := map[string]any{"report": report}
		if !dryRun && !noStep && len(report.Applied) > 0 {
			snapInfo, err := snapStore.Create("", snapshot.Options{
				ParentID: headSnapshotID(dagStore, ""),
			})
			if err != nil {
				return errorResult(err)
			}
			note := strArg(args, "note")
			if note == "" {
				note = fmt.Sprintf("apply %s (%d files)", targetRef, len(report.Applied))
			}
			node, err := dagStore.AppendNode(dag.StepNode{
				SnapshotID: snapInfo.ID,
				GitRef:     snapInfo.GitRef,
				Note:       note,
				Decision:   decisionArg(args),
			})
			if err != nil {
				return errorResult(err)
			}
			out["step"] = node
		}
		return jsonResult(out)

	case "rewit_summarize":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		var targetNode dag.StepNode
		if tRef := strArg(args, "target"); tRef != "" {
			targetNode, err = resolveNodeRef(dagStore, tRef)
			if err != nil {
				return errorResult(err)
			}
		} else {
			var ok bool
			targetNode, ok = dagStore.Head()
			if !ok {
				return errorResult(fmt.Errorf("no active head in %s", ws))
			}
		}
		var baseNode dag.StepNode
		if bRef := strArg(args, "base"); bRef != "" {
			baseNode, err = resolveNodeRef(dagStore, bRef)
			if err != nil {
				return errorResult(err)
			}
		} else if cpID := dagStore.LatestCheckpointID(); cpID != "" && cpID != targetNode.ID {
			if n, err := dagStore.Get(cpID); err == nil {
				baseNode = n
			}
		} else if ancestors, err := dagStore.Ancestors(targetNode.ID); err == nil && len(ancestors) > 1 {
			baseNode = ancestors[0]
		}
		summary, err := handoff.BuildSummary(ctx, handoff.SummarizeOptions{
			BaseNode:    baseNode,
			TargetNode:  targetNode,
			DAGStore:    dagStore,
			SnapStore:   snapStore,
			ReplayStore: replayStore,
			TruthStore:  truthStore,
			Title:       strArg(args, "title"),
		})
		if err != nil {
			return errorResult(err)
		}
		switch strings.ToLower(strArg(args, "format")) {
		case "json":
			return jsonResult(summary)
		case "pr", "markdown", "md":
			return textResult(handoff.RenderPRMarkdown(summary))
		default:
			return textResult(handoff.RenderCommitMessage(summary))
		}

	case "rewit_handoff":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		var targetNode dag.StepNode
		if tRef := strArg(args, "target"); tRef != "" {
			targetNode, err = resolveNodeRef(dagStore, tRef)
			if err != nil {
				return errorResult(err)
			}
		} else {
			var ok bool
			targetNode, ok = dagStore.Head()
			if !ok {
				return errorResult(fmt.Errorf("no active head in %s", ws))
			}
		}
		var baseNode dag.StepNode
		if bRef := strArg(args, "base"); bRef != "" {
			baseNode, err = resolveNodeRef(dagStore, bRef)
			if err != nil {
				return errorResult(err)
			}
		} else if targetNode.ParentID != "" {
			baseNode, err = dagStore.Get(targetNode.ParentID)
			if err != nil {
				return errorResult(err)
			}
		}
		pack, err := handoff.Build(ctx, handoff.BuildOptions{
			BaseNode:    baseNode,
			TargetNode:  targetNode,
			DAGStore:    dagStore,
			SnapStore:   snapStore,
			ReplayStore: replayStore,
			TruthStore:  truthStore,
		})
		if err != nil {
			return errorResult(err)
		}
		if strArg(args, "format") == "json" {
			return jsonResult(pack)
		}
		return textResult(handoff.RenderMarkdown(pack))

	case "rewit_try":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		var baseNode dag.StepNode
		if fRef := strArg(args, "from"); fRef != "" {
			baseNode, err = resolveNodeRef(dagStore, fRef)
			if err != nil {
				return errorResult(err)
			}
		} else {
			var ok bool
			baseNode, ok = dagStore.Head()
			if !ok {
				return errorResult(fmt.Errorf("no active head in %s", ws))
			}
		}
		var variants []matrix.Variant
		if rawCases, ok := args["cases"].(map[string]any); ok {
			for k, v := range rawCases {
				if cmdStr, ok := v.(string); ok && cmdStr != "" {
					variants = append(variants, matrix.Variant{Label: k, Command: cmdStr})
				}
			}
		}
		rep, err := matrix.Run(ctx, matrix.Options{
			BaseNode:      baseNode,
			Variants:      variants,
			SnapStore:     snapStore,
			DAGStore:      dagStore,
			ReplayStore:   replayStore,
			TruthStore:    truthStore,
			WarmCache:     boolArg(args, "warm_cache"),
			WarmCacheDirs: strSliceArg(args, "warm_cache_dirs"),
			Promote:       strArg(args, "promote"),
			Cleanup:       true,
			Sandbox: matrix.SandboxOptions{
				CausalTrace: boolArg(args, "causal"),
			},
		})
		if err != nil {
			return errorResult(err)
		}
		return textResult(matrix.RenderMarkdown(rep))

	case "rewit_truth_gc":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		rep, err := truthStore.GC(dagStore, snapStore, truth.GCOptions{
			KeepActiveOnly: boolArg(args, "keep_active_only"),
			DryRun:         boolArg(args, "dry_run"),
		})
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(rep)

	case "rewit_tree":
		_, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		format := dag.TreeFormat(strArg(args, "format"))
		if format == "" {
			format = dag.TreeASCII
		}
		var rootID string
		if !boolArg(args, "all") {
			rootID = dagStore.LatestCheckpointID()
		}
		rendered, err := dagStore.RenderTreeFrom(format, rootID)
		if err != nil {
			return errorResult(err)
		}
		return textResult(rendered)

	case "rewit_checkpoint":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		note := strArg(args, "note")
		if note == "" {
			note = "checkpoint"
		}
		if boolArg(args, "dry_run") {
			infos, err := snapStore.List()
			if err != nil {
				return errorResult(err)
			}
			ids := make([]string, 0, len(infos))
			for _, info := range infos {
				ids = append(ids, info.ID)
			}
			return jsonResult(map[string]any{"dry_run": true, "would_prune": ids})
		}
		snapInfo, err := snapStore.Create("", snapshot.Options{})
		if err != nil {
			return errorResult(err)
		}
		node, err := dagStore.AppendNode(dag.StepNode{
			SnapshotID: snapInfo.ID,
			GitRef:     snapInfo.GitRef,
			Note:       note,
		})
		if err != nil {
			return errorResult(err)
		}
		pruned, err := snapStore.PruneBefore(snapInfo.ID, false)
		if err != nil {
			return errorResult(err)
		}
		archiveRep, err := dagStore.ArchiveBeforeLatestCheckpoint()
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		lessonsPath, lessonsCount, err := truthStore.SyncLessonsFile(ws)
		if err != nil {
			return errorResult(err)
		}
		out := map[string]any{
			"step":             node,
			"snapshot":         snapInfo,
			"pruned":           pruned,
			"archived_entries": archiveRep.ArchivedEntries,
			"archive_files":    archiveRep.ArchiveFiles,
			"lessons_count":    lessonsCount,
		}
		if lessonsCount > 0 {
			out["lessons_path"] = lessonsPath
		}
		return jsonResult(out)

	case "rewit_truth_add":
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		dagStore, err := dag.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		targetStep := strArg(args, "step_id")
		var targetSnap, targetBranch string
		if targetStep == "" {
			if head, ok := dagStore.Head(); ok {
				targetStep = head.ID
				targetSnap = head.SnapshotID
				targetBranch = head.Branch
			}
		} else if n, err := dagStore.Get(targetStep); err == nil {
			targetSnap = n.SnapshotID
			targetBranch = n.Branch
		}
		var evidence []truth.FileEvidence
		if evPaths := strSliceArg(args, "evidence"); len(evPaths) > 0 {
			snapStore, err := snapshot.NewStore(ws)
			if err != nil {
				return errorResult(err)
			}
			evidence, err = truth.CaptureEvidence(snapStore, targetSnap, evPaths)
			if err != nil {
				return errorResult(err)
			}
		}
		claim, err := truthStore.Add(truth.Claim{
			StepID:       targetStep,
			SnapshotID:   targetSnap,
			Branch:       targetBranch,
			Summary:      strArg(args, "summary"),
			Pinned:       boolArg(args, "pin"),
			Tags:         strSliceArg(args, "tags"),
			Evidence:     evidence,
			SupersedesID: strArg(args, "supersedes"),
		})
		if err != nil {
			return errorResult(err)
		}
		if claim.Pinned {
			if _, _, err := truthStore.SyncLessonsFile(ws); err != nil {
				return errorResult(err)
			}
		}
		return jsonResult(claim)

	case "rewit_truth_pin":
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		pinned := true
		if _, hasPinned := args["pinned"]; hasPinned {
			pinned = boolArg(args, "pinned")
		}
		claim, err := truthStore.SetPinned(strArg(args, "id"), pinned)
		if err != nil {
			return errorResult(err)
		}
		if _, _, err := truthStore.SyncLessonsFile(ws); err != nil {
			return errorResult(err)
		}
		return jsonResult(claim)

	case "rewit_truth_lessons":
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		if strArg(args, "format") == "json" {
			return jsonResult(truthStore.PinnedClaims())
		}
		md := truthStore.FormatLessonsMarkdown()
		if md == "" {
			return textResult("(no pinned lessons)\n")
		}
		return textResult(md)

	case "rewit_truth_reconcile":
		snapStore, dagStore, err := openSnapAndDAG(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		rep, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, strArg(args, "head_id"))
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(rep)

	case "rewit_trace":
		transcriptPath := strings.TrimSpace(strArg(args, "transcript_path"))
		geminyPath := strings.TrimSpace(strArg(args, "geminy_events_path"))
		diagnose := boolArg(args, "diagnose")
		blackboxMode := transcriptPath != "" || geminyPath != "" || diagnose

		var nodes []dag.StepNode
		loadSteps := func() error {
			dagStore, err := dag.NewFileStore(ws)
			if err != nil {
				return err
			}
			if sid := strArg(args, "step_id"); sid != "" {
				n, err := dagStore.Get(sid)
				if err != nil {
					return err
				}
				nodes = []dag.StepNode{n}
				return nil
			}
			all := boolArg(args, "all")
			targetBranch := strArg(args, "branch")
			if all {
				targetBranch = ""
			} else if targetBranch == "" {
				_, active := dagStore.Branches()
				targetBranch = active
			}
			nodes, err = dagStore.Log(targetBranch)
			if err != nil {
				return err
			}
			if !all {
				if cpID := dagStore.LatestCheckpointID(); cpID != "" {
					for i, n := range nodes {
						if n.ID == cpID {
							nodes = nodes[i:]
							break
						}
					}
				}
			}
			return nil
		}

		if blackboxMode {
			if _, err := os.Stat(filepath.Join(ws, ".rewit")); err == nil {
				if err := loadSteps(); err != nil {
					return errorResult(err)
				}
			}
		} else {
			if err := loadSteps(); err != nil {
				return errorResult(err)
			}
		}

		resolvedLog := strArg(args, "log_path")
		if resolvedLog == "" {
			resolvedLog = telemetry.DefaultLogPath()
		}
		records, err := telemetry.Load(resolvedLog)
		if err != nil {
			return errorResult(err)
		}

		if blackboxMode {
			resolvedTranscript := transcriptPath
			if resolvedTranscript == "" || resolvedTranscript == "auto" || resolvedTranscript == "latest" {
				convHint := ""
				for i := len(nodes) - 1; i >= 0; i-- {
					if strings.TrimSpace(nodes[i].ConversationID) != "" {
						convHint = strings.TrimSpace(nodes[i].ConversationID)
						break
					}
				}
				if found := blackbox.DiscoverAntigravityTranscript(convHint); found != "" {
					resolvedTranscript = found
				} else if resolvedTranscript == "auto" || resolvedTranscript == "latest" {
					resolvedTranscript = ""
				}
			} else {
				resolvedTranscript = blackbox.ResolveSessionRef(resolvedTranscript)
			}
			tl, err := blackbox.BuildTimeline(blackbox.MergeOptions{
				TranscriptPath:   resolvedTranscript,
				GeminyPath:       geminyPath,
				TelemetryRecords: records,
				Steps:            nodes,
			})
			if err != nil {
				return errorResult(err)
			}
			if diagnose {
				tl.Anomalies = blackbox.Diagnose(tl, blackbox.DefaultDiagnoseOptions())
			}
			return jsonResult(tl)
		}

		matchBranch := true
		if _, has := args["match_git_branch"]; has {
			matchBranch = boolArg(args, "match_git_branch")
		}
		rep := telemetry.CorrelateSteps(nodes, records, telemetry.CorrelateOptions{
			IncludeRecords: boolArg(args, "include_records"),
			MatchGitBranch: matchBranch,
		})
		rep.LogPath = resolvedLog
		return jsonResult(rep)

	case "rewit_session_diff":
		sessionA := blackbox.ResolveSessionRef(strArg(args, "session_a"))
		sessionB := blackbox.ResolveSessionRef(strArg(args, "session_b"))
		if sessionA == "" || sessionB == "" {
			return errorResult(fmt.Errorf("session_a and session_b are required"))
		}
		sd, err := blackbox.CompareSessionFiles(
			sessionA,
			sessionB,
			strings.TrimSpace(strArg(args, "geminy_a")),
			strings.TrimSpace(strArg(args, "geminy_b")),
			blackbox.DefaultDiagnoseOptions(),
		)
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(sd)

	case "rewit_search":
		query := strings.TrimSpace(strArg(args, "query"))
		if query == "" {
			return errorResult(fmt.Errorf("query is required"))
		}
		var kinds []search.Kind
		if rawKinds := strSliceArg(args, "kinds"); len(rawKinds) > 0 {
			parsed, err := search.ParseKinds(strings.Join(rawKinds, ","))
			if err != nil {
				return errorResult(err)
			}
			kinds = parsed
		}
		dagStore, err := dag.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		res, err := search.Search(dagStore, truthStore, search.Options{
			Query:        query,
			Kinds:        kinds,
			Branch:       strArg(args, "branch"),
			IncludeStale: boolArg(args, "include_stale"),
			Limit:        intArg(args, "limit"),
			MinScore:     floatArg(args, "min_score"),
		})
		if err != nil {
			return errorResult(err)
		}
		return jsonResult(res)

	default:
		return errorResult(fmt.Errorf("unknown tool %q", p.Name))
	}
}
