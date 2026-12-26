package diff

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
	"rewit/internal/xnu"
)

// ErrMergeConflict is returned when ApplyNodes encounters a merge conflict under
// the "fail" conflict policy.
var ErrMergeConflict = errors.New("diff: merge conflict")

// ConflictFile describes a merge conflict encountered while applying a branch diff.
type ConflictFile struct {
	Path       string `json:"path"`
	Reason     string `json:"reason"`
	Resolution string `json:"resolution"` // "markers" | "aborted" | "ours" | "theirs"
}

// ApplyOptions configures applying the net file diff from BaseNode..TargetNode
// onto the active workspace.
type ApplyOptions struct {
	BaseNode       dag.StepNode
	TargetNode     dag.StepNode
	SnapStore      *snapshot.Store
	Paths          []string
	Ignore         map[string]bool
	ConflictPolicy string // ""|"markers" (default), "fail", "ours", "theirs"
	DryRun         bool
}

// ApplyReport summarizes the net file changes applied (or previewed) from
// BaseNode..TargetNode.
type ApplyReport struct {
	BaseNodeID   string         `json:"base_node_id"`
	TargetNodeID string         `json:"target_node_id"`
	TargetBranch string         `json:"target_branch,omitempty"`
	Applied      []FileDelta    `json:"applied,omitempty"`
	Merged       []string       `json:"merged,omitempty"`
	Conflicts    []ConflictFile `json:"conflicts,omitempty"`
	DryRun       bool           `json:"dry_run,omitempty"`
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
// applies it to SnapStore.WorkspaceRoot. When a workspace file has diverged from
// BaseNode, ApplyNodes performs a three-way merge using git merge-file.
func ApplyNodes(opts ApplyOptions) (ApplyReport, error) {
	if opts.SnapStore == nil {
		return ApplyReport{}, fmt.Errorf("diff: snapStore is nil")
	}
	if opts.TargetNode.ID == "" {
		return ApplyReport{}, fmt.Errorf("diff: target node is required")
	}

	policy := strings.ToLower(strings.TrimSpace(opts.ConflictPolicy))
	if policy == "" {
		policy = "markers"
	}
	switch policy {
	case "markers", "fail", "ours", "theirs":
	default:
		return ApplyReport{}, fmt.Errorf("diff: invalid conflict policy %q (use markers, fail, ours, or theirs)", opts.ConflictPolicy)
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

	var baseManifest, targetManifest snapshot.Manifest
	var hasBase, hasTarget bool
	if opts.BaseNode.SnapshotID != "" {
		if m, err := opts.SnapStore.LoadManifest(opts.BaseNode.SnapshotID); err == nil {
			baseManifest = m
			hasBase = true
		}
	}
	if opts.TargetNode.SnapshotID != "" {
		if m, err := opts.SnapStore.LoadManifest(opts.TargetNode.SnapshotID); err == nil {
			targetManifest = m
			hasTarget = true
		}
	}

	targetLabel := opts.TargetNode.Branch
	if targetLabel == "" {
		targetLabel = opts.TargetNode.ID
	}

	var hadFailConflict bool
	for _, f := range applied {
		switch DeltaStatus(f.Status) {
		case StatusAdded, StatusModified:
			if err := applyOrMergeFile(opts, policy, targetLabel, baseManifest, hasBase, targetManifest, hasTarget, f, &report); err != nil {
				if errors.Is(err, ErrMergeConflict) {
					hadFailConflict = true
					continue
				}
				return report, fmt.Errorf("diff: apply %s: %w", f.Path, err)
			}
		case StatusDeleted:
			if err := applyDeleteFile(opts, policy, baseManifest, hasBase, f, &report); err != nil {
				if errors.Is(err, ErrMergeConflict) {
					hadFailConflict = true
					continue
				}
				return report, fmt.Errorf("diff: delete %s: %w", f.Path, err)
			}
		}
	}
	if hadFailConflict {
		return report, fmt.Errorf("%w: %d file(s) conflicted", ErrMergeConflict, len(report.Conflicts))
	}
	return report, nil
}

func applyOrMergeFile(
	opts ApplyOptions,
	policy, targetLabel string,
	baseManifest snapshot.Manifest, hasBase bool,
	targetManifest snapshot.Manifest, hasTarget bool,
	f FileDelta,
	report *ApplyReport,
) error {
	currPath := filepath.Join(opts.SnapStore.WorkspaceRoot, filepath.FromSlash(f.Path))
	currBytes, currErr := os.ReadFile(currPath)
	if errors.Is(currErr, os.ErrNotExist) || !hasTarget {
		// Workspace file absent: clean COW apply.
		return opts.SnapStore.ApplyFile(opts.TargetNode.SnapshotID, f.Path)
	}
	if currErr != nil {
		return currErr
	}

	targetEntry, ok := targetManifest.Files[f.Path]
	if !ok {
		return opts.SnapStore.ApplyFile(opts.TargetNode.SnapshotID, f.Path)
	}
	targetFilePath, err := opts.SnapStore.ResolveFilePath(targetEntry.SourceID, f.Path)
	if err != nil {
		return err
	}
	targetBytes, err := os.ReadFile(targetFilePath)
	if err != nil {
		return err
	}
	if bytes.Equal(currBytes, targetBytes) {
		// Workspace already matches target.
		return nil
	}

	// Determine base file path and bytes (if present in BaseNode).
	baseFilePath := os.DevNull
	var baseBytes []byte
	var baseExisted bool
	if hasBase {
		if baseEntry, ok := baseManifest.Files[f.Path]; ok {
			if bp, err := opts.SnapStore.ResolveFilePath(baseEntry.SourceID, f.Path); err == nil {
				if bb, err := os.ReadFile(bp); err == nil {
					baseFilePath = bp
					baseBytes = bb
					baseExisted = true
				}
			}
		}
	}

	// Fast-forward path: workspace has not diverged from BaseNode.
	if baseExisted && bytes.Equal(currBytes, baseBytes) {
		return opts.SnapStore.ApplyFile(opts.TargetNode.SnapshotID, f.Path)
	}

	// Workspace diverged from BaseNode: apply conflict policy or three-way merge.
	switch policy {
	case "theirs":
		if err := opts.SnapStore.ApplyFile(opts.TargetNode.SnapshotID, f.Path); err != nil {
			return err
		}
		report.Conflicts = append(report.Conflicts, ConflictFile{
			Path:       f.Path,
			Reason:     "both modified",
			Resolution: "theirs",
		})
		return nil
	case "ours":
		report.Conflicts = append(report.Conflicts, ConflictFile{
			Path:       f.Path,
			Reason:     "both modified",
			Resolution: "ours",
		})
		return nil
	}

	merged, conflicted, err := threeWayMerge(currPath, baseFilePath, targetFilePath, targetLabel)
	if err != nil {
		return err
	}
	if !conflicted {
		mode := os.FileMode(0o644)
		if st, err := os.Stat(currPath); err == nil {
			mode = st.Mode().Perm()
		}
		if err := xnu.AtomicWriteFile(currPath, merged, mode); err != nil {
			return err
		}
		report.Merged = append(report.Merged, f.Path)
		return nil
	}

	if policy == "fail" {
		report.Conflicts = append(report.Conflicts, ConflictFile{
			Path:       f.Path,
			Reason:     "overlapping edits",
			Resolution: "aborted",
		})
		return ErrMergeConflict
	}

	// Default "markers" policy: write conflict markers to workspace file.
	mode := os.FileMode(0o644)
	if st, err := os.Stat(currPath); err == nil {
		mode = st.Mode().Perm()
	}
	if err := xnu.AtomicWriteFile(currPath, merged, mode); err != nil {
		return err
	}
	report.Conflicts = append(report.Conflicts, ConflictFile{
		Path:       f.Path,
		Reason:     "overlapping edits",
		Resolution: "markers",
	})
	return nil
}

func applyDeleteFile(
	opts ApplyOptions,
	policy string,
	baseManifest snapshot.Manifest, hasBase bool,
	f FileDelta,
	report *ApplyReport,
) error {
	currPath := filepath.Join(opts.SnapStore.WorkspaceRoot, filepath.FromSlash(f.Path))
	currBytes, currErr := os.ReadFile(currPath)
	if errors.Is(currErr, os.ErrNotExist) {
		return nil
	}
	if currErr == nil && hasBase {
		if baseEntry, ok := baseManifest.Files[f.Path]; ok {
			if bp, err := opts.SnapStore.ResolveFilePath(baseEntry.SourceID, f.Path); err == nil {
				if baseBytes, err := os.ReadFile(bp); err == nil && !bytes.Equal(currBytes, baseBytes) {
					// Delete-vs-modify conflict!
					switch policy {
					case "theirs":
						report.Conflicts = append(report.Conflicts, ConflictFile{
							Path:       f.Path,
							Reason:     "deleted in target but modified in workspace",
							Resolution: "theirs",
						})
						return opts.SnapStore.RemoveWorkspaceFile(f.Path)
					case "fail":
						report.Conflicts = append(report.Conflicts, ConflictFile{
							Path:       f.Path,
							Reason:     "deleted in target but modified in workspace",
							Resolution: "aborted",
						})
						return ErrMergeConflict
					default:
						// "ours" or "markers": preserve locally modified file.
						report.Conflicts = append(report.Conflicts, ConflictFile{
							Path:       f.Path,
							Reason:     "deleted in target but modified in workspace",
							Resolution: "ours",
						})
						return nil
					}
				}
			}
		}
	}
	return opts.SnapStore.RemoveWorkspaceFile(f.Path)
}

func threeWayMerge(currPath, basePath, targetPath, targetLabel string) ([]byte, bool, error) {
	cmd := exec.Command("git", "merge-file", "-p",
		"-L", "current",
		"-L", "base",
		"-L", targetLabel,
		currPath, basePath, targetPath,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 && exitErr.ExitCode() < 128 {
		// git merge-file exits with the number of conflicts (1..127).
		return stdout.Bytes(), true, nil
	}
	return nil, false, fmt.Errorf("git merge-file failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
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
