// Package diff compares parallel timeline snapshots and typed state deltas.
package diff

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"rewit/internal/causal"
	"rewit/internal/dag"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/xnu"
)

// DeltaStatus represents the change type of a file or tool invocation.
type DeltaStatus string

const (
	StatusAdded    DeltaStatus = "added"
	StatusModified DeltaStatus = "modified"
	StatusDeleted  DeltaStatus = "deleted"
)

// CompareOptions configures snapshot and timeline comparison.
type CompareOptions struct {
	Ignore         map[string]bool
	WithStructural bool // Attempt optional `difft --display json` on modified files.
	WithCausal     bool // Compare recorded RuntimeCausality and compute FirstDivergence.
}

// FileDelta summarizes a changed path between two timeline snapshots.
type FileDelta struct {
	Path       string `json:"path"`
	Status     string `json:"status"` // added | modified | deleted
	LeftHash   string `json:"left_hash,omitempty"`
	RightHash  string `json:"right_hash,omitempty"`
	SizeDelta  int64  `json:"size_delta,omitempty"`
	Structural string `json:"structural,omitempty"`
}

// ToolIODelta summarizes a changed tool invocation between two nodes.
type ToolIODelta struct {
	ToolName      string `json:"tool_name"`
	Input         string `json:"input"`
	Status        string `json:"status"` // added | modified | deleted
	LeftExitCode  int    `json:"left_exit_code,omitempty"`
	RightExitCode int    `json:"right_exit_code,omitempty"`
	LeftOutput    string `json:"left_output,omitempty"`
	RightOutput   string `json:"right_output,omitempty"`
}

// Summary aggregates counts for quick handoff inspection.
type Summary struct {
	Added       int `json:"added"`
	Modified    int `json:"modified"`
	Deleted     int `json:"deleted"`
	ToolDeltas  int `json:"tool_deltas"`
	FailedTools int `json:"failed_tools"`
}

// TimelineDiff compares two causal nodes across filesystem and tool I/O state.
type TimelineDiff struct {
	LeftNodeID      string                `json:"left_node_id"`
	RightNodeID     string                `json:"right_node_id"`
	LeftBranch      string                `json:"left_branch,omitempty"`
	RightBranch     string                `json:"right_branch,omitempty"`
	LeftSnapshotID  string                `json:"left_snapshot_id,omitempty"`
	RightSnapshotID string                `json:"right_snapshot_id,omitempty"`
	Files           []FileDelta           `json:"files,omitempty"`
	ToolChanges     []ToolIODelta         `json:"tool_changes,omitempty"`
	FailedTools     []replay.ToolIO       `json:"failed_tools,omitempty"`
	Trajectory      *TrajectoryMetrics    `json:"trajectory,omitempty"`
	Causality       *causal.CausalityDiff `json:"causality,omitempty"`
	Summary         Summary               `json:"summary"`
}

type fileEntry struct {
	hash string
	size int64
}

// CompareSnapshots computes sorted file deltas between leftDir and rightDir.
func CompareSnapshots(leftDir, rightDir string, opts CompareOptions) ([]FileDelta, error) {
	leftFiles, err := walkDigest(leftDir, opts.Ignore)
	if err != nil {
		return nil, fmt.Errorf("diff: scan left snapshot: %w", err)
	}
	rightFiles, err := walkDigest(rightDir, opts.Ignore)
	if err != nil {
		return nil, fmt.Errorf("diff: scan right snapshot: %w", err)
	}

	seen := make(map[string]bool, len(leftFiles)+len(rightFiles))
	paths := make([]string, 0, len(leftFiles)+len(rightFiles))
	for p := range leftFiles {
		seen[p] = true
		paths = append(paths, p)
	}
	for p := range rightFiles {
		if !seen[p] {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	var difftPath string
	if opts.WithStructural {
		difftPath, _ = exec.LookPath("difft")
	}

	var deltas []FileDelta
	for _, rel := range paths {
		l, lOK := leftFiles[rel]
		r, rOK := rightFiles[rel]
		switch {
		case !lOK && rOK:
			deltas = append(deltas, FileDelta{
				Path:      rel,
				Status:    string(StatusAdded),
				RightHash: r.hash,
				SizeDelta: r.size,
			})
		case lOK && !rOK:
			deltas = append(deltas, FileDelta{
				Path:      rel,
				Status:    string(StatusDeleted),
				LeftHash:  l.hash,
				SizeDelta: -l.size,
			})
		case l.hash != r.hash:
			d := FileDelta{
				Path:      rel,
				Status:    string(StatusModified),
				LeftHash:  l.hash,
				RightHash: r.hash,
				SizeDelta: r.size - l.size,
			}
			if difftPath != "" {
				d.Structural = runDifft(difftPath, filepath.Join(leftDir, rel), filepath.Join(rightDir, rel))
			}
			deltas = append(deltas, d)
		}
	}
	return deltas, nil
}

// CompareToolIO compares recorded ToolIO slices between two causal nodes.
func CompareToolIO(left, right []replay.ToolIO) []ToolIODelta {
	leftMap := make(map[string]replay.ToolIO, len(left))
	rightMap := make(map[string]replay.ToolIO, len(right))
	var keys []string
	seen := make(map[string]bool)

	for _, rec := range left {
		k := toolKey(rec)
		leftMap[k] = rec
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, rec := range right {
		k := toolKey(rec)
		rightMap[k] = rec
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var deltas []ToolIODelta
	for _, k := range keys {
		l, lOK := leftMap[k]
		r, rOK := rightMap[k]
		switch {
		case !lOK && rOK:
			deltas = append(deltas, ToolIODelta{
				ToolName:      r.ToolName,
				Input:         r.Input,
				Status:        string(StatusAdded),
				RightExitCode: r.ExitCode,
				RightOutput:   r.Output,
			})
		case lOK && !rOK:
			deltas = append(deltas, ToolIODelta{
				ToolName:     l.ToolName,
				Input:        l.Input,
				Status:       string(StatusDeleted),
				LeftExitCode: l.ExitCode,
				LeftOutput:   l.Output,
			})
		case l.ExitCode != r.ExitCode || l.Output != r.Output:
			deltas = append(deltas, ToolIODelta{
				ToolName:      r.ToolName,
				Input:         r.Input,
				Status:        string(StatusModified),
				LeftExitCode:  l.ExitCode,
				RightExitCode: r.ExitCode,
				LeftOutput:    l.Output,
				RightOutput:   r.Output,
			})
		}
	}
	return deltas
}

// CompareNodes builds a Typed State Handoff diff between leftNode and rightNode.
func CompareNodes(
	leftNode, rightNode dag.StepNode,
	snapStore *snapshot.Store,
	replayStore *replay.FileStore,
	opts CompareOptions,
) (TimelineDiff, error) {
	out := TimelineDiff{
		LeftNodeID:      leftNode.ID,
		RightNodeID:     rightNode.ID,
		LeftBranch:      leftNode.Branch,
		RightBranch:     rightNode.Branch,
		LeftSnapshotID:  leftNode.SnapshotID,
		RightSnapshotID: rightNode.SnapshotID,
	}

	if snapStore != nil && leftNode.SnapshotID != "" && rightNode.SnapshotID != "" {
		files, err := compareSnapshotStore(snapStore, leftNode.SnapshotID, rightNode.SnapshotID, opts)
		if err != nil {
			return TimelineDiff{}, err
		}
		out.Files = files
		for _, f := range files {
			switch f.Status {
			case string(StatusAdded):
				out.Summary.Added++
			case string(StatusModified):
				out.Summary.Modified++
			case string(StatusDeleted):
				out.Summary.Deleted++
			}
		}
	}

	if replayStore != nil {
		leftIO := replayStore.ListByStep(leftNode.ID)
		rightIO := replayStore.ListByStep(rightNode.ID)
		out.ToolChanges = CompareToolIO(leftIO, rightIO)
		out.Summary.ToolDeltas = len(out.ToolChanges)
		for _, rec := range rightIO {
			if rec.ExitCode != 0 {
				out.FailedTools = append(out.FailedTools, rec)
			}
		}
		out.Summary.FailedTools = len(out.FailedTools)
		if len(leftIO) > 0 || len(rightIO) > 0 {
			m := EvaluateTrajectory(toolIOToTrajectory(rightIO), toolIOToTrajectory(leftIO))
			out.Trajectory = &m
		}
		if opts.WithCausal {
			lCausal := latestCausality(leftIO)
			rCausal := latestCausality(rightIO)
			if lCausal != nil || rCausal != nil {
				out.Causality = causal.Compare(lCausal, rCausal)
			}
		}
	}

	return out, nil
}

func latestCausality(entries []replay.ToolIO) *causal.RuntimeCausality {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Causality != nil {
			return entries[i].Causality
		}
	}
	return nil
}

func toolIOToTrajectory(entries []replay.ToolIO) Trajectory {
	calls := make([]ToolCall, 0, len(entries))
	for _, e := range entries {
		calls = append(calls, ToolCall{
			ToolName:  e.ToolName,
			ToolInput: map[string]any{"input": e.Input},
		})
	}
	return Trajectory{ToolCalls: calls}
}

func toolKey(rec replay.ToolIO) string {
	if rec.InputHash != "" {
		return rec.InputHash
	}
	return replay.HashInput(rec.ToolName, rec.Input)
}

const diffNoCacheThreshold = 64 * 1024

func walkDigest(root string, extraIgnore map[string]bool) (map[string]fileEntry, error) {
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}
	rootFD, err := xnu.OpenDirConfined(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(rootFD) }()

	entries := make(map[string]fileEntry)
	matcher := snapshot.NewIgnoreMatcher(root, snapshot.Options{Ignore: extraIgnore})
	var walk func(dirFD int, absDir, relPrefix string) error
	walk = func(dirFD int, absDir, relPrefix string) error {
		bulk, err := xnu.ReadDirIdentitiesFD(dirFD)
		if err != nil {
			return err
		}
		sort.Slice(bulk, func(i, j int) bool { return bulk[i].Name < bulk[j].Name })
		for _, item := range bulk {
			if item.Identity.ShouldSkipScan() {
				continue
			}
			rel := item.Name
			if relPrefix != "" {
				rel = filepath.Join(relPrefix, item.Name)
			}
			isDir := item.Identity.IsDir && !item.Identity.IsSymlink
			if matcher.MatchPath(rel, isDir) {
				continue
			}
			path := filepath.Join(absDir, item.Name)
			if isDir {
				subFD, err := xnu.OpenAtBeneath(dirFD, item.Name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
				if err != nil {
					return err
				}
				err = walk(subFD, path, rel)
				_ = unix.Close(subFD)
				if err != nil {
					return err
				}
				continue
			}
			if item.Identity.IsSymlink {
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				sum := sha256.Sum256([]byte("symlink:" + target))
				entries[filepath.ToSlash(rel)] = fileEntry{
					hash: hex.EncodeToString(sum[:]),
					size: int64(len(target)),
				}
				continue
			}
			digest, size, err := hashFileAt(dirFD, item.Name, item.Identity.Size >= diffNoCacheThreshold)
			if err != nil {
				return err
			}
			entries[filepath.ToSlash(rel)] = fileEntry{hash: digest, size: size}
		}
		return nil
	}
	return entries, walk(rootFD, root, "")
}

func hashFileAt(dirFD int, name string, noCache bool) (string, int64, error) {
	f, err := xnu.OpenFileBeneath(dirFD, name, unix.O_RDONLY, 0)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	if noCache {
		_ = xnu.SetNoCache(f, true)
	}

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func runDifft(difftPath, leftFile, rightFile string) string {
	cmd := exec.Command(difftPath, "--display", "json", leftFile, rightFile)
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func compareSnapshotStore(snapStore *snapshot.Store, leftID, rightID string, opts CompareOptions) ([]FileDelta, error) {
	leftM, err := snapStore.LoadManifest(leftID)
	if err != nil {
		return nil, fmt.Errorf("diff: load left manifest: %w", err)
	}
	rightM, err := snapStore.LoadManifest(rightID)
	if err != nil {
		return nil, fmt.Errorf("diff: load right manifest: %w", err)
	}

	matcher := snapshot.NewIgnoreMatcher(snapStore.WorkspaceRoot, snapshot.Options{Ignore: opts.Ignore})
	seen := make(map[string]bool, len(leftM.Files)+len(rightM.Files))
	paths := make([]string, 0, len(leftM.Files)+len(rightM.Files))
	for p := range leftM.Files {
		if matcher.MatchPath(p, false) {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	for p := range rightM.Files {
		if matcher.MatchPath(p, false) || seen[p] {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var difftPath string
	if opts.WithStructural {
		difftPath, _ = exec.LookPath("difft")
	}

	var deltas []FileDelta
	for _, rel := range paths {
		l, lOK := leftM.Files[rel]
		r, rOK := rightM.Files[rel]
		switch {
		case !lOK && rOK:
			deltas = append(deltas, FileDelta{
				Path:      rel,
				Status:    string(StatusAdded),
				RightHash: manifestEntryHash(r),
				SizeDelta: r.Size,
			})
		case lOK && !rOK:
			deltas = append(deltas, FileDelta{
				Path:      rel,
				Status:    string(StatusDeleted),
				LeftHash:  manifestEntryHash(l),
				SizeDelta: -l.Size,
			})
		case l.SourceID != r.SourceID && manifestEntryHash(l) != manifestEntryHash(r):
			d := FileDelta{
				Path:      rel,
				Status:    string(StatusModified),
				LeftHash:  manifestEntryHash(l),
				RightHash: manifestEntryHash(r),
				SizeDelta: r.Size - l.Size,
			}
			if difftPath != "" && l.Symlink == "" && r.Symlink == "" {
				leftFile, lErr := snapStore.ResolveFilePath(l.SourceID, rel)
				rightFile, rErr := snapStore.ResolveFilePath(r.SourceID, rel)
				if lErr == nil && rErr == nil {
					d.Structural = runDifft(difftPath, leftFile, rightFile)
				}
			}
			deltas = append(deltas, d)
		}
	}
	return deltas, nil
}

func manifestEntryHash(e snapshot.FileEntry) string {
	if e.Symlink != "" {
		return "symlink:" + e.Symlink
	}
	return e.SHA256
}
