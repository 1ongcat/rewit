// Package mcp exposes rewit's causal runtime operations as a pure-Go stdio
// Model Context Protocol (MCP) JSON-RPC 2.0 server.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/handoff"
	"rewit/internal/matrix"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
)

const protocolVersion = "2024-11-05"

// Server handles MCP JSON-RPC 2.0 requests over stdio.
type Server struct {
	WorkspaceRoot string
	Version       string
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from in and writes responses to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 10*1024*1024)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if err := enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: fmt.Sprintf("parse error: %v", err)},
			}); err != nil {
				return err
			}
			continue
		}

		// Notifications have no ID and expect no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := s.handleRequest(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		ver := s.Version
		if ver == "" {
			ver = "unknown"
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "rewit",
					"version": ver,
				},
			},
		}

	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
		}

	case "tools/call":
		var p toolCallParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
			}
		}
		res := s.callTool(ctx, p)
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) resolveWS(ws string) string {
	if strings.TrimSpace(ws) != "" {
		return ws
	}
	if strings.TrimSpace(s.WorkspaceRoot) != "" {
		return s.WorkspaceRoot
	}
	return "."
}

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
			BaseNode:    baseNode,
			Variants:    variants,
			SnapStore:   snapStore,
			DAGStore:    dagStore,
			ReplayStore: replayStore,
			TruthStore:  truthStore,
			Promote:     strArg(args, "promote"),
			Cleanup:     true,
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
		truthStore, err := truth.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		lessonsPath, lessonsCount, err := truthStore.SyncLessonsFile(ws)
		if err != nil {
			return errorResult(err)
		}
		out := map[string]any{
			"step":          node,
			"snapshot":      snapInfo,
			"pruned":        pruned,
			"lessons_count": lessonsCount,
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
		dagStore, err := dag.NewFileStore(ws)
		if err != nil {
			return errorResult(err)
		}
		var nodes []dag.StepNode
		if sid := strArg(args, "step_id"); sid != "" {
			n, err := dagStore.Get(sid)
			if err != nil {
				return errorResult(err)
			}
			nodes = []dag.StepNode{n}
		} else {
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
				return errorResult(err)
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
		}
		resolvedLog := strArg(args, "log_path")
		if resolvedLog == "" {
			resolvedLog = telemetry.DefaultLogPath()
		}
		records, err := telemetry.Load(resolvedLog)
		if err != nil {
			return errorResult(err)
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

	default:
		return errorResult(fmt.Errorf("unknown tool %q", p.Name))
	}
}

func openSnapAndDAG(ws string) (*snapshot.Store, *dag.FileStore, error) {
	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		return nil, nil, err
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		return nil, nil, err
	}
	return snapStore, dagStore, nil
}

func headSnapshotID(dagStore *dag.FileStore, branch string) string {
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

func resolveNodeRef(dagStore *dag.FileStore, ref string) (dag.StepNode, error) {
	if node, err := dagStore.Get(ref); err == nil {
		return node, nil
	}
	branches, _ := dagStore.Branches()
	if headID, ok := branches[ref]; ok {
		return dagStore.Get(headID)
	}
	return dag.StepNode{}, fmt.Errorf("unknown step or branch %q", ref)
}

func strArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

func boolArg(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

func strSliceArg(args map[string]any, key string) []string {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		var out []string
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func decisionArg(args map[string]any) *dag.Decision {
	raw, ok := args["decision"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return &dag.Decision{
			Question:  strArg(args, "question"),
			Choice:    v,
			Rejected:  strSliceArg(args, "rejected"),
			Rationale: strArg(args, "rationale"),
			Scope:     dag.DecisionScope(strArg(args, "decision_scope")),
			DecidedBy: strArg(args, "decided_by"),
		}
	case map[string]any:
		choice := strArg(v, "choice")
		if strings.TrimSpace(choice) == "" {
			return nil
		}
		return &dag.Decision{
			Question:  strArg(v, "question"),
			Choice:    choice,
			Rejected:  strSliceArg(v, "rejected"),
			Rationale: strArg(v, "rationale"),
			Scope:     dag.DecisionScope(strArg(v, "scope")),
			DecidedBy: strArg(v, "decided_by"),
		}
	default:
		return nil
	}
}

func textResult(text string) toolResult {
	return toolResult{Content: []toolContent{{Type: "text", Text: text}}}
}

func jsonResult(v any) toolResult {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errorResult(err)
	}
	return textResult(string(data))
}

func errorResult(err error) toolResult {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

func toolDefinitions() []toolDef {
	wsProp := map[string]any{"type": "string", "description": "Workspace directory (defaults to server root)"}
	decisionProp := map[string]any{
		"description": "Optional user decision (string shorthand for choice, or object {question, choice, rejected, rationale, scope, decided_by})",
		"oneOf": []map[string]any{
			{"type": "string"},
			{
				"type": "object",
				"properties": map[string]any{
					"question":   map[string]any{"type": "string"},
					"choice":     map[string]any{"type": "string"},
					"rejected":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"rationale":  map[string]any{"type": "string"},
					"scope":      map[string]any{"type": "string", "enum": []string{"branch", "global"}},
					"decided_by": map[string]any{"type": "string"},
				},
			},
		},
	}
	return []toolDef{
		{
			Name:        "rewit_step",
			Description: "Capture an incremental APFS COW snapshot and append a causal DAG node.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":  wsProp,
					"branch":     map[string]any{"type": "string"},
					"note":       map[string]any{"type": "string"},
					"conv_id":    map[string]any{"type": "string"},
					"session_id": map[string]any{"type": "string"},
					"trace_id":   map[string]any{"type": "string"},
					"green":      map[string]any{"type": "boolean"},
					"decision":   decisionProp,
				},
			},
		},
		{
			Name:        "rewit_rewind",
			Description: "Rewind active timeline head to target step ID (or last_green safe-point) and restore workspace from its snapshot.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":  wsProp,
					"target":     map[string]any{"type": "string", "description": "Step ID to rewind to"},
					"last_green": map[string]any{"type": "boolean", "description": "Rewind to most recent verified/green step"},
					"decision":   decisionProp,
				},
			},
		},
		{
			Name:        "rewit_fork",
			Description: "Fork a new causal branch from a historical step or branch.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"from", "branch"},
				"properties": map[string]any{
					"workspace": wsProp,
					"from":      map[string]any{"type": "string"},
					"branch":    map[string]any{"type": "string"},
					"decision":  decisionProp,
				},
			},
		},
		{
			Name:        "rewit_diff",
			Description: "Compare two timeline steps or branches (files, optional difft, and tool I/O).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"left", "right"},
				"properties": map[string]any{
					"workspace":  wsProp,
					"left":       map[string]any{"type": "string"},
					"right":      map[string]any{"type": "string"},
					"structural": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_handoff",
			Description: "Build a typed state handoff pack (file deltas, AST symbol deltas, failed tools, active claims).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"base":      map[string]any{"type": "string"},
					"target":    map[string]any{"type": "string"},
					"format":    map[string]any{"type": "string", "enum": []string{"markdown", "json"}},
				},
			},
		},
		{
			Name:        "rewit_try",
			Description: "Run parallel counterfactual experiments on isolated APFS COW forked worktrees.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"cases"},
				"properties": map[string]any{
					"workspace": wsProp,
					"from":      map[string]any{"type": "string"},
					"cases":     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					"promote":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_truth_gc",
			Description: "Run reachability garbage collection on unreachable snapshots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":        wsProp,
					"keep_active_only": map[string]any{"type": "boolean"},
					"dry_run":          map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_tree",
			Description: "Render the causal DAG as an ASCII tree or Mermaid flowchart.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"format":    map[string]any{"type": "string", "enum": []string{"ascii", "mermaid"}},
					"all":       map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_checkpoint",
			Description: "Create a fresh baseline snapshot, prune older pre-checkpoint snapshots, and sync pinned lessons.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"note":      map[string]any{"type": "string"},
					"dry_run":   map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_truth_add",
			Description: "Record an epistemic claim or pinned cross-commit lesson.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"summary"},
				"properties": map[string]any{
					"workspace":  wsProp,
					"summary":    map[string]any{"type": "string"},
					"step_id":    map[string]any{"type": "string"},
					"pin":        map[string]any{"type": "boolean"},
					"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"evidence":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Workspace-relative file paths whose content hashes back this claim"},
					"supersedes": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_truth_pin",
			Description: "Pin or unpin an epistemic claim so it persists across commits and rewinds.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"workspace": wsProp,
					"id":        map[string]any{"type": "string"},
					"pinned":    map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_truth_lessons",
			Description: "List active pinned cross-commit lessons in markdown or json format.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"format":    map[string]any{"type": "string", "enum": []string{"markdown", "json"}},
				},
			},
		},
		{
			Name:        "rewit_truth_reconcile",
			Description: "Reconcile epistemic claims against the active causal timeline and file-level evidence hashes.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"head_id":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_summarize",
			Description: "Distill intra-commit micro-history (since latest checkpoint) into a commit message, PR markdown, or JSON summary.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"base":      map[string]any{"type": "string"},
					"target":    map[string]any{"type": "string"},
					"format":    map[string]any{"type": "string", "enum": []string{"commit", "pr", "markdown", "json"}},
					"title":     map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_apply",
			Description: "Apply the net file diff from a target branch or step (relative to base/LCA) onto the active workspace.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"target"},
				"properties": map[string]any{
					"workspace": wsProp,
					"target":    map[string]any{"type": "string"},
					"base":      map[string]any{"type": "string"},
					"paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"conflict":  map[string]any{"type": "string", "enum": []string{"markers", "fail", "ours", "theirs"}},
					"note":      map[string]any{"type": "string"},
					"decision":  decisionProp,
					"no_step":   map[string]any{"type": "boolean"},
					"dry_run":   map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_status",
			Description: "Summarize current intra-commit timeline status (active branch, steps since checkpoint, last green step, snapshots, and pinned lessons).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
				},
			},
		},
		{
			Name:        "rewit_trace",
			Description: "Correlate causal steps with read-only agy-pcp telemetry (token usage, LCP cache hit ratio, stability, and prefix divergence causes).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":        wsProp,
					"branch":           map[string]any{"type": "string"},
					"step_id":          map[string]any{"type": "string"},
					"all":              map[string]any{"type": "boolean"},
					"log_path":         map[string]any{"type": "string"},
					"match_git_branch": map[string]any{"type": "boolean"},
					"include_records":  map[string]any{"type": "boolean"},
				},
			},
		},
	}
}
