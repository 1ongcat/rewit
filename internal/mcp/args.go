package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
)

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

func intArg(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func floatArg(args map[string]any, key string) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	default:
		return 0
	}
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
			Intent:      strArg(args, "intent"),
			Constraints: strSliceArg(args, "constraints"),
			Question:    strArg(args, "question"),
			Choice:      v,
			Rejected:    strSliceArg(args, "rejected"),
			Rationale:   strArg(args, "rationale"),
			Opinions:    opinionsArg(args),
			Scope:       dag.DecisionScope(strArg(args, "decision_scope")),
			DecidedBy:   strArg(args, "decided_by"),
		}
	case map[string]any:
		choice := strArg(v, "choice")
		if strings.TrimSpace(choice) == "" {
			return nil
		}
		return &dag.Decision{
			Intent:      strArg(v, "intent"),
			Constraints: strSliceArg(v, "constraints"),
			Question:    strArg(v, "question"),
			Choice:      choice,
			Rejected:    strSliceArg(v, "rejected"),
			Rationale:   strArg(v, "rationale"),
			Opinions:    opinionsArg(v),
			Scope:       dag.DecisionScope(strArg(v, "scope")),
			DecidedBy:   strArg(v, "decided_by"),
		}
	default:
		return nil
	}
}

func opinionsArg(args map[string]any) []dag.Opinion {
	raw, ok := args["opinions"]
	if !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []dag.Opinion
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, dag.Opinion{
			Author:      strArg(m, "author"),
			Role:        strArg(m, "role"),
			Stance:      strArg(m, "stance"),
			Suggestion:  strArg(m, "suggestion"),
			Reasoning:   strArg(m, "reasoning"),
			EvidenceRef: strArg(m, "evidence_ref"),
			Adopted:     boolArg(m, "adopted"),
		})
	}
	return out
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
