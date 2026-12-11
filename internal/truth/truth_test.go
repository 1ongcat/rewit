package truth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
)

func TestTruth_ReconcileAndReload(t *testing.T) {
	ws := t.TempDir()
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	truthStore, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	// Build timeline: s1 -> s2 (rewound) -> s3 (new head on main).
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: "snap_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: "snap_2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.Rewind("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s3", SnapshotID: "snap_3"}); err != nil {
		t.Fatal(err)
	}

	if _, err := truthStore.Add(Claim{ID: "c1", StepID: "s1", SnapshotID: "snap_1", Summary: "old fact on s1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(Claim{ID: "c2", StepID: "s2", SnapshotID: "snap_2", Summary: "abandoned branch fact"}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(Claim{ID: "c3", StepID: "s3", SnapshotID: "snap_3", Summary: "updated fact", SupersedesID: "c1"}); err != nil {
		t.Fatal(err)
	}

	rep, err := truthStore.Reconcile(dagStore, "")
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if rep.HeadID != "s3" || rep.Active != 1 || rep.Stale != 1 || rep.Superseded != 1 {
		t.Fatalf("unexpected reconcile report: %+v", rep)
	}

	// Reload from disk and verify persisted statuses.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	c1, _ := reloaded.Get("c1")
	c2, _ := reloaded.Get("c2")
	c3, _ := reloaded.Get("c3")
	if c1.Status != ClaimSuperseded || c2.Status != ClaimStale || c3.Status != ClaimActive {
		t.Fatalf("unexpected statuses after reload: c1=%s c2=%s c3=%s", c1.Status, c2.Status, c3.Status)
	}
}

func TestTruth_GCWithArchiveAndDryRun(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	truthStore, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	s1Snap, err := snapStore.Create("snap_1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: s1Snap.ID}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2Snap, err := snapStore.Create("snap_2", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: s2Snap.ID}); err != nil {
		t.Fatal(err)
	}

	// Rewind to s1 so snap_2 becomes unreachable from main head.
	if _, err := dagStore.Rewind("s1"); err != nil {
		t.Fatal(err)
	}

	// Also add an orphan snapshot not referenced by any DAG node.
	if _, err := snapStore.Create("snap_orphan", snapshot.Options{}); err != nil {
		t.Fatal(err)
	}

	// DryRun should report snap_2 and snap_orphan without deleting them.
	dryRep, err := truthStore.GC(dagStore, snapStore, GCOptions{KeepActiveOnly: true, DryRun: true})
	if err != nil {
		t.Fatalf("GC DryRun failed: %v", err)
	}
	if len(dryRep.Reachable) != 1 || len(dryRep.Collected) != 2 {
		t.Fatalf("unexpected dryRun report: %+v", dryRep)
	}
	if _, err := snapStore.Get("snap_2"); err != nil {
		t.Fatalf("DryRun should not delete snap_2: %v", err)
	}

	// Real GC with ArchiveDir should archive unreachable snapshots to .aar and delete them.
	archiveDir := filepath.Join(t.TempDir(), "gc-archives")
	gcRep, err := truthStore.GC(dagStore, snapStore, GCOptions{
		KeepActiveOnly: true,
		ArchiveDir:     archiveDir,
	})
	if err != nil {
		t.Fatalf("GC failed: %v", err)
	}
	if len(gcRep.Collected) != 2 || len(gcRep.Archived) != 2 {
		t.Fatalf("unexpected GC report: %+v", gcRep)
	}

	if _, err := snapStore.Get("snap_1"); err != nil {
		t.Fatalf("snap_1 should remain reachable: %v", err)
	}
	if _, err := snapStore.Get("snap_2"); !errors.Is(err, snapshot.ErrNotFound) {
		t.Fatalf("snap_2 should be deleted after GC, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(archiveDir, "snap_2.aar")); err != nil {
		t.Fatalf("expected archived snap_2.aar: %v", err)
	}
}

func TestFileStore_PinnedLessonsSurviveReconcileAndSync(t *testing.T) {
	ws := t.TempDir()
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := dagStore.AppendNode(dag.StepNode{ID: "step_1", SnapshotID: "snap_1", Note: "root"})
	if err != nil {
		t.Fatal(err)
	}
	sExp, err := dagStore.Fork(s1.ID, "exp")
	if err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	pinnedClaim, err := store.Add(Claim{
		ID:      "claim_pinned",
		StepID:  sExp.ID,
		Summary: "APFS clonefile requires same volume",
		Pinned:  true,
		Tags:    []string{"apfs", "gotcha"},
	})
	if err != nil {
		t.Fatal(err)
	}
	unpinnedClaim, err := store.Add(Claim{
		ID:      "claim_temp",
		StepID:  sExp.ID,
		Summary: "temporary branch observation",
	})
	if err != nil {
		t.Fatal(err)
	}

	rep, err := store.Reconcile(dagStore, s1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Active != 1 || rep.Stale != 1 {
		t.Fatalf("unexpected reconcile report: %+v", rep)
	}

	gotPinned, err := store.Get(pinnedClaim.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPinned.Status != ClaimActive || !gotPinned.Pinned {
		t.Fatalf("pinned claim should remain active, got %+v", gotPinned)
	}
	gotUnpinned, err := store.Get(unpinnedClaim.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotUnpinned.Status != ClaimStale {
		t.Fatalf("unpinned off-branch claim should be stale, got %+v", gotUnpinned)
	}

	// Sync lessons.md and verify content.
	lessonsPath, count, err := store.SyncLessonsFile(ws)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 pinned lesson, got %d", count)
	}
	mdBytes, err := os.ReadFile(lessonsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mdBytes), "APFS clonefile requires same volume") || !strings.Contains(string(mdBytes), "apfs, gotcha") {
		t.Fatalf("unexpected lessons.md:\n%s", string(mdBytes))
	}

	// Pinning a stale claim reactivates it; unpinning all removes lessons.md.
	reactivated, err := store.SetPinned(unpinnedClaim.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if reactivated.Status != ClaimActive || !reactivated.Pinned {
		t.Fatalf("expected reactivated pinned claim, got %+v", reactivated)
	}
	if _, err := store.SetPinned(pinnedClaim.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPinned(unpinnedClaim.ID, false); err != nil {
		t.Fatal(err)
	}
	_, count, err = store.SyncLessonsFile(ws)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 pinned lessons after unpinning all, got %d", count)
	}
	if _, err := os.Stat(lessonsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected lessons.md to be removed when empty, got: %v", err)
	}
}

func TestTruth_EvidenceDriftInvalidation(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "auth.go"), []byte("package auth\nfunc Verify() bool { return true }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "config.go"), []byte("package auth\nconst Timeout = 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	truthStore, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: capture baseline snapshot.
	snap1, err := snapStore.Create("snap_1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s1, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: snap1.ID, Note: "initial"})
	if err != nil {
		t.Fatal(err)
	}

	// Reject path traversal.
	if _, err := CaptureEvidence(snapStore, snap1.ID, []string{"../outside.txt"}); err == nil {
		t.Fatal("expected error for path traversal evidence")
	}

	evAuth, err := CaptureEvidence(snapStore, snap1.ID, []string{"./auth.go"})
	if err != nil {
		t.Fatal(err)
	}
	evConfig, err := CaptureEvidence(snapStore, snap1.ID, []string{"config.go"})
	if err != nil {
		t.Fatal(err)
	}
	evMissing, err := CaptureEvidence(snapStore, snap1.ID, []string{"override.env"})
	if err != nil {
		t.Fatal(err)
	}
	if len(evMissing) != 1 || !evMissing[0].Missing {
		t.Fatalf("expected missing evidence for override.env, got %+v", evMissing)
	}

	// Add four claims on s1:
	// - cAuth: bound to auth.go (will be modified in s2 -> should become stale)
	// - cConfig: bound to config.go (untouched in s2 -> should stay active)
	// - cMissing: bound to absent override.env (created in s2 -> should become stale)
	// - cPinned: pinned claim bound to auth.go (should survive drift)
	if _, err := truthStore.Add(Claim{ID: "cAuth", StepID: s1.ID, SnapshotID: snap1.ID, Summary: "auth verified", Evidence: evAuth}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(Claim{ID: "cConfig", StepID: s1.ID, SnapshotID: snap1.ID, Summary: "timeout is 5s", Evidence: evConfig}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(Claim{ID: "cMissing", StepID: s1.ID, SnapshotID: snap1.ID, Summary: "no override.env present", Evidence: evMissing}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(Claim{ID: "cPinned", StepID: s1.ID, SnapshotID: snap1.ID, Summary: "pinned auth invariant", Pinned: true, Evidence: evAuth}); err != nil {
		t.Fatal(err)
	}

	// Step 2 on SAME branch: modify auth.go and create override.env, leave config.go untouched.
	if err := os.WriteFile(filepath.Join(ws, "auth.go"), []byte("package auth\nfunc Verify() bool { return false }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "override.env"), []byte("DEBUG=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := snapStore.Create("snap_2", snapshot.Options{ParentID: snap1.ID})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: snap2.ID, Note: "modify auth"})
	if err != nil {
		t.Fatal(err)
	}

	rep, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, s2.ID)
	if err != nil {
		t.Fatalf("ReconcileWithSnapshots failed: %v", err)
	}
	if rep.Active != 2 || rep.Stale != 2 || rep.Superseded != 0 {
		t.Fatalf("unexpected reconcile report: %+v", rep)
	}
	if len(rep.DriftedPaths["cAuth"]) != 1 || rep.DriftedPaths["cAuth"][0] != "auth.go" {
		t.Fatalf("expected cAuth drift on auth.go, got %+v", rep.DriftedPaths)
	}
	if len(rep.DriftedPaths["cMissing"]) != 1 || rep.DriftedPaths["cMissing"][0] != "override.env" {
		t.Fatalf("expected cMissing drift on override.env, got %+v", rep.DriftedPaths)
	}

	cAuth, _ := truthStore.Get("cAuth")
	cConfig, _ := truthStore.Get("cConfig")
	cMissing, _ := truthStore.Get("cMissing")
	cPinned, _ := truthStore.Get("cPinned")
	if cAuth.Status != ClaimStale || !strings.Contains(cAuth.Reason, "auth.go") {
		t.Fatalf("expected cAuth stale with reason mentioning auth.go, got %+v", cAuth)
	}
	if cConfig.Status != ClaimActive {
		t.Fatalf("expected cConfig active, got %+v", cConfig)
	}
	if cMissing.Status != ClaimStale || !strings.Contains(cMissing.Reason, "override.env") {
		t.Fatalf("expected cMissing stale with reason mentioning override.env, got %+v", cMissing)
	}
	if cPinned.Status != ClaimActive {
		t.Fatalf("expected pinned claim to stay active, got %+v", cPinned)
	}
}
