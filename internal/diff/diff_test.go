package diff

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
)

func TestCompareSnapshots_AddedModifiedDeleted(t *testing.T) {
	left := t.TempDir()
	right := t.TempDir()

	// Unchanged file
	writeFile(t, filepath.Join(left, "same.txt"), "same")
	writeFile(t, filepath.Join(right, "same.txt"), "same")

	// Modified file
	writeFile(t, filepath.Join(left, "sub", "app.go"), "package main\n// v1\n")
	writeFile(t, filepath.Join(right, "sub", "app.go"), "package main\n// v2-longer\n")

	// Deleted file
	writeFile(t, filepath.Join(left, "old.txt"), "remove-me")

	// Added file
	writeFile(t, filepath.Join(right, "new.txt"), "hello")

	// Ignored files (.git and custom)
	writeFile(t, filepath.Join(left, ".git", "HEAD"), "main")
	writeFile(t, filepath.Join(right, ".git", "HEAD"), "feat")
	writeFile(t, filepath.Join(right, "node_modules", "x.js"), "ignored")

	deltas, err := CompareSnapshots(left, right, CompareOptions{
		Ignore: map[string]bool{"node_modules": true},
	})
	if err != nil {
		t.Fatalf("CompareSnapshots failed: %v", err)
	}

	if len(deltas) != 3 {
		t.Fatalf("expected 3 deltas, got %d: %+v", len(deltas), deltas)
	}

	got := make(map[string]FileDelta, len(deltas))
	for _, d := range deltas {
		got[d.Path] = d
	}

	if got["new.txt"].Status != string(StatusAdded) {
		t.Fatalf("expected new.txt added, got %+v", got["new.txt"])
	}
	if got["old.txt"].Status != string(StatusDeleted) {
		t.Fatalf("expected old.txt deleted, got %+v", got["old.txt"])
	}
	if got["sub/app.go"].Status != string(StatusModified) || got["sub/app.go"].SizeDelta <= 0 {
		t.Fatalf("expected sub/app.go modified with positive SizeDelta, got %+v", got["sub/app.go"])
	}
}

func TestCompareNodes_FullTimelineAndFailedTools(t *testing.T) {
	ws := t.TempDir()
	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	replayStore, err := replay.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: passing state
	writeFile(t, filepath.Join(ws, "main.go"), "v1")
	s1Snap, err := snapStore.Create("snap1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n1, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: s1Snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replayStore.Record(replay.ToolIO{
		StepID:   n1.ID,
		ToolName: "go_test",
		Input:    "go test ./...",
		Output:   "ok",
		ExitCode: 0,
	}); err != nil {
		t.Fatal(err)
	}

	// Step 2: modified file + failing test
	writeFile(t, filepath.Join(ws, "main.go"), "v2-buggy")
	writeFile(t, filepath.Join(ws, "extra.go"), "new")
	s2Snap, err := snapStore.Create("snap2", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: s2Snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replayStore.Record(replay.ToolIO{
		StepID:   n2.ID,
		ToolName: "go_test",
		Input:    "go test ./...",
		Output:   "FAIL",
		ExitCode: 1,
	}); err != nil {
		t.Fatal(err)
	}

	td, err := CompareNodes(n1, n2, snapStore, replayStore, CompareOptions{})
	if err != nil {
		t.Fatalf("CompareNodes failed: %v", err)
	}

	if td.Summary.Added != 1 || td.Summary.Modified != 1 || td.Summary.Deleted != 0 {
		t.Fatalf("unexpected file summary: %+v", td.Summary)
	}
	if td.Summary.ToolDeltas != 1 || td.Summary.FailedTools != 1 {
		t.Fatalf("unexpected tool summary: %+v", td.Summary)
	}
	if len(td.FailedTools) != 1 || td.FailedTools[0].ExitCode != 1 {
		t.Fatalf("expected 1 failed tool in handoff, got %+v", td.FailedTools)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyNodes_SelectiveNetDiff(t *testing.T) {
	ws := t.TempDir()
	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(ws, "keep.txt"), "v1")
	writeFile(t, filepath.Join(ws, "drop.txt"), "old")
	s1, err := snapStore.Create("", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n1, err := dagStore.AppendNode(dag.StepNode{SnapshotID: s1.ID, Note: "base"})
	if err != nil {
		t.Fatal(err)
	}

	// Fork exp branch: modify keep.txt, add feature.txt, delete drop.txt.
	if _, err := dagStore.Fork(n1.ID, "exp"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ws, "keep.txt"), "v2-from-exp")
	writeFile(t, filepath.Join(ws, "feature.txt"), "feat")
	if err := os.Remove(filepath.Join(ws, "drop.txt")); err != nil {
		t.Fatal(err)
	}
	sExp, err := snapStore.Create("", snapshot.Options{ParentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	nExp, err := dagStore.AppendNode(dag.StepNode{Branch: "exp", SnapshotID: sExp.ID, Note: "exp changes"})
	if err != nil {
		t.Fatal(err)
	}

	// Rewind workspace back to n1 and add an unrelated file on main.
	if err := snapStore.Restore(s1.ID, snapshot.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.Rewind(n1.ID); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ws, "main_only.txt"), "stay")

	// Apply only feature.txt and drop.txt from exp (leaving keep.txt at v1 and main_only.txt intact).
	base := FindBaseNode(dagStore, nExp)
	if base.ID != n1.ID {
		t.Fatalf("FindBaseNode = %s, want %s", base.ID, n1.ID)
	}
	rep, err := ApplyNodes(ApplyOptions{
		BaseNode:   base,
		TargetNode: nExp,
		SnapStore:  snapStore,
		Paths:      []string{"feature.txt", "drop.txt"},
	})
	if err != nil {
		t.Fatalf("ApplyNodes failed: %v", err)
	}
	if len(rep.Applied) != 2 {
		t.Fatalf("expected 2 applied deltas, got %+v", rep.Applied)
	}

	if got, err := os.ReadFile(filepath.Join(ws, "feature.txt")); err != nil || string(got) != "feat" {
		t.Fatalf("expected feature.txt=feat, got %q (%v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "drop.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected drop.txt deleted, got: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "keep.txt")); err != nil || string(got) != "v1" {
		t.Fatalf("expected keep.txt untouched (v1), got %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "main_only.txt")); err != nil || string(got) != "stay" {
		t.Fatalf("expected main_only.txt untouched (stay), got %q (%v)", got, err)
	}
}

func TestApplyNodes_ThreeWayMergeAndConflicts(t *testing.T) {
	ws := t.TempDir()
	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	baseContent := "line1\nline2\nline3\nline4\nline5\n"
	writeFile(t, filepath.Join(ws, "shared.txt"), baseContent)
	writeFile(t, filepath.Join(ws, "conflict.txt"), "alpha\nbeta\n")
	sBase, err := snapStore.Create("", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	nBase, err := dagStore.AppendNode(dag.StepNode{SnapshotID: sBase.ID, Note: "base"})
	if err != nil {
		t.Fatal(err)
	}

	// Branch exp edits bottom of shared.txt and line 1 of conflict.txt.
	if _, err := dagStore.Fork(nBase.ID, "exp"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ws, "shared.txt"), "line1\nline2\nline3\nline4\nline5-exp\n")
	writeFile(t, filepath.Join(ws, "conflict.txt"), "alpha-exp\nbeta\n")
	sExp, err := snapStore.Create("", snapshot.Options{ParentID: sBase.ID})
	if err != nil {
		t.Fatal(err)
	}
	nExp, err := dagStore.AppendNode(dag.StepNode{Branch: "exp", SnapshotID: sExp.ID, Note: "exp edits"})
	if err != nil {
		t.Fatal(err)
	}

	// Rewind to base on main, edit top of shared.txt (non-overlapping) and line 1 of conflict.txt (overlapping).
	if err := snapStore.Restore(sBase.ID, snapshot.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.Rewind(nBase.ID); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ws, "shared.txt"), "line1-main\nline2\nline3\nline4\nline5\n")
	writeFile(t, filepath.Join(ws, "conflict.txt"), "alpha-main\nbeta\n")

	// 1. Clean three-way merge on shared.txt only.
	repClean, err := ApplyNodes(ApplyOptions{
		BaseNode:   nBase,
		TargetNode: nExp,
		SnapStore:  snapStore,
		Paths:      []string{"shared.txt"},
	})
	if err != nil {
		t.Fatalf("clean three-way apply failed: %v", err)
	}
	if len(repClean.Merged) != 1 || repClean.Merged[0] != "shared.txt" || len(repClean.Conflicts) != 0 {
		t.Fatalf("expected clean merge on shared.txt, got %+v", repClean)
	}
	mergedBytes, _ := os.ReadFile(filepath.Join(ws, "shared.txt"))
	if string(mergedBytes) != "line1-main\nline2\nline3\nline4\nline5-exp\n" {
		t.Fatalf("unexpected merged shared.txt:\n%s", string(mergedBytes))
	}

	// 2. Overlapping edit on conflict.txt with policy="fail" should abort without writing markers.
	repFail, err := ApplyNodes(ApplyOptions{
		BaseNode:       nBase,
		TargetNode:     nExp,
		SnapStore:      snapStore,
		Paths:          []string{"conflict.txt"},
		ConflictPolicy: "fail",
	})
	if !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("expected ErrMergeConflict, got err=%v rep=%+v", err, repFail)
	}
	stillMain, _ := os.ReadFile(filepath.Join(ws, "conflict.txt"))
	if string(stillMain) != "alpha-main\nbeta\n" {
		t.Fatalf("policy=fail should not overwrite conflict.txt, got:\n%s", string(stillMain))
	}

	// 3. Default policy="markers" writes conflict markers and reports conflict.
	repMarkers, err := ApplyNodes(ApplyOptions{
		BaseNode:       nBase,
		TargetNode:     nExp,
		SnapStore:      snapStore,
		Paths:          []string{"conflict.txt"},
		ConflictPolicy: "markers",
	})
	if err != nil {
		t.Fatalf("policy=markers should not return error, got: %v", err)
	}
	if len(repMarkers.Conflicts) != 1 || repMarkers.Conflicts[0].Resolution != "markers" {
		t.Fatalf("expected 1 markers conflict, got %+v", repMarkers.Conflicts)
	}
	markedBytes, _ := os.ReadFile(filepath.Join(ws, "conflict.txt"))
	if !strings.Contains(string(markedBytes), "<<<<<<< current") || !strings.Contains(string(markedBytes), ">>>>>>> exp") {
		t.Fatalf("expected conflict markers in conflict.txt:\n%s", string(markedBytes))
	}
}
