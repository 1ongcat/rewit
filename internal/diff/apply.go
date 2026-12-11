package diff

import (
	"fmt"
	"path/filepath"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
)

// ApplyOptions configures applying the net file diff from BaseNode..TargetNode
// onto the active workspace.
type ApplyOptions struct {
	BaseNode   dag.StepNode
	TargetNode dag.StepNode
	SnapStore  *snapshot.Store
	Paths      []string
	Ignore     map[string]bool
	DryRun     bool
}

// ApplyReport summarizes the net file changes applied (or previewed) from
// BaseNode..TargetNode.
type ApplyReport struct {
	BaseNodeID   string      `json:"base_node_id"`
	TargetNodeID string      `json:"target_node_id"`
	TargetBranch string      `json:"target_branch,omitempty"`
	Applied      []FileDelta `json:"applied,omitempty"`
	DryRun       bool        `json:"dry_run,omitempty"`
}

// FindBaseNode determines the best base node for applying TargetNode onto the
// active HEAD: the lowest common ancestor with HEAD if available, otherwise the
// latest checkpoint, target's parent, or target's root ancestor.
func FindBaseNode(dagStore *dag.FileStore, targetNode dag.StepNode) dag.StepNode {
	if dagStore == nil || targetNode.ID == "" {
		return dag.StepNode{}
	}
	targetAnc, err := dagStore.Ancestors(targetNode.ID)
	if err == nil && len(targetAnc) > 0 {
		if head, ok := dagStore.Head(); ok && head.ID != targetNode.ID {
			if headAnc, err := dagStore.Ancestors(head.ID); err == nil {
				headSet := make(map[string]bool, len(headAnc))
				for _, n := range headAnc {
					headSet[n.ID] = true
				}
				for i := len(targetAnc) - 1; i >= 0; i-- {
					if headSet[targetAnc[i].ID] {
						return targetAnc[i]
					}
				}
			}
		}
	}
	if cpID := dagStore.LatestCheckpointID(); cpID != "" && cpID != targetNode.ID {
		if n, err := dagStore.Get(cpID); err == nil {
			return n
		}
	}
	if targetNode.ParentID != "" {
		if n, err := dagStore.Get(targetNode.ParentID); err == nil {
			return n
		}
	}
	if len(targetAnc) > 0 && targetAnc[0].ID != targetNode.ID {
		return targetAnc[0]
	}
	return dag.StepNode{}
}

// ApplyNodes computes the net file delta between BaseNode and TargetNode and
// applies it to SnapStore.WorkspaceRoot using APFS COW clonefile.
func ApplyNodes(opts ApplyOptions) (ApplyReport, error) {
	if opts.SnapStore == nil {
		return ApplyReport{}, fmt.Errorf("diff: snapStore is nil")
	}
	if opts.TargetNode.ID == "" {
		return ApplyReport{}, fmt.Errorf("diff: target node is required")
	}

	td, err := CompareNodes(opts.BaseNode, opts.TargetNode, opts.SnapStore, nil, CompareOptions{
		Ignore: opts.Ignore,
	})
	if err != nil {
		return ApplyReport{}, err
	}

	applied := filterDeltasByPath(td.Files, opts.Paths)
	report := ApplyReport{
		BaseNodeID:   opts.BaseNode.ID,
		TargetNodeID: opts.TargetNode.ID,
		TargetBranch: opts.TargetNode.Branch,
		Applied:      applied,
		DryRun:       opts.DryRun,
	}
	if opts.DryRun {
		return report, nil
	}

	for _, f := range applied {
		switch DeltaStatus(f.Status) {
		case StatusAdded, StatusModified:
			if err := opts.SnapStore.ApplyFile(opts.TargetNode.SnapshotID, f.Path); err != nil {
				return ApplyReport{}, fmt.Errorf("diff: apply %s: %w", f.Path, err)
			}
		case StatusDeleted:
			if err := opts.SnapStore.RemoveWorkspaceFile(f.Path); err != nil {
				return ApplyReport{}, fmt.Errorf("diff: delete %s: %w", f.Path, err)
			}
		}
	}
	return report, nil
}

func filterDeltasByPath(deltas []FileDelta, rawPaths []string) []FileDelta {
	if len(rawPaths) == 0 {
		return deltas
	}
	cleanPrefixes := make([]string, 0, len(rawPaths))
	for _, p := range rawPaths {
		c := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(p))))
		if c != "" && c != "." {
			cleanPrefixes = append(cleanPrefixes, strings.TrimSuffix(c, "/"))
		}
	}
	if len(cleanPrefixes) == 0 {
		return deltas
	}
	var out []FileDelta
	for _, d := range deltas {
		for _, prefix := range cleanPrefixes {
			if d.Path == prefix || strings.HasPrefix(d.Path, prefix+"/") {
				out = append(out, d)
				break
			}
		}
	}
	return out
}
