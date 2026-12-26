package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func TestConverge_TruthOrphansColdCompressAndPreciseDeadline(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "app.go")
	if err := os.WriteFile(f, []byte("package app\nconst V = 1\n"), 0o644); err != nil {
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
	truthStore, err := truth.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1 + evidence-backed claim + pinned lesson.
	s1, err := snapStore.Create("snap_1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n1, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: s1.ID, Note: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := truth.CaptureEvidence(snapStore, s1.ID, []string{"app.go"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(truth.Claim{
		ID:         "c1",
		StepID:     n1.ID,
		SnapshotID: s1.ID,
		Summary:    "V is 1",
		Evidence:   ev,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(truth.Claim{
		ID:      "c_pin",
		StepID:  n1.ID,
		Summary: "Always keep same APFS volume",
		Pinned:  true,
	}); err != nil {
		t.Fatal(err)
	}

	// Step 2 modifies app.go on same branch -> c1 should drift stale on Converge.
	if err := os.WriteFile(f, []byte("package app\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2, err := snapStore.Create("snap_2", snapshot.Options{ParentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: s2.ID, Note: "v2"}); err != nil {
		t.Fatal(err)
	}

	// Create 1 expired orphan and 1 fresh orphan in .rewit/tmp/.
	tmpDir := filepath.Join(ws, snapshot.DefaultStoreDir, "tmp")
	expiredOrphan := filepath.Join(tmpDir, "try-old")
	freshOrphan := filepath.Join(tmpDir, "try-new")
	if err := os.MkdirAll(expiredOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(freshOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	oldTime := now.Add(-20 * time.Minute)
	freshTime := now.Add(-2 * time.Minute)
	if err := os.Chtimes(expiredOrphan, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(freshOrphan, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}

	// Pass 1 at `now`: should reconcile c1->stale, sync lessons.md, clean try-old,
	// keep try-new, keep snap_1 hot (not yet 30m old), and return precise NextDeadline.
	rep1, err := Converge(context.Background(), Options{
		Workspace: ws,
		Now:       now,
		ColdAfter: 30 * time.Minute,
		OrphanTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Converge pass 1 failed: %v", err)
	}
	if rep1.Reconciled == nil || rep1.Reconciled.Stale != 1 || rep1.LessonsCount != 1 {
		t.Fatalf("unexpected reconcile summary: %+v", rep1)
	}
	if len(rep1.CleanedOrphans) != 1 || rep1.CleanedOrphans[0] != "try-old" {
		t.Fatalf("expected try-old cleaned, got %+v", rep1.CleanedOrphans)
	}
	if len(rep1.CompressedSnapshots) != 0 {
		t.Fatalf("expected no cold compression yet, got %+v", rep1.CompressedSnapshots)
	}
	if rep1.NextDeadline == nil {
		t.Fatal("expected non-nil precise NextDeadline for try-new / snap_1")
	}

	// Pass 2 at `now + 1h`: should clean try-new and compress snap_1 (leaving HEAD snap_2 hot).
	future := now.Add(1 * time.Hour)
	rep2, err := Converge(context.Background(), Options{
		Workspace: ws,
		Now:       future,
		ColdAfter: 30 * time.Minute,
		OrphanTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Converge pass 2 failed: %v", err)
	}
	if len(rep2.CleanedOrphans) != 1 || rep2.CleanedOrphans[0] != "try-new" {
		t.Fatalf("expected try-new cleaned at future time, got %+v", rep2.CleanedOrphans)
	}
	if len(rep2.CompressedSnapshots) != 1 || rep2.CompressedSnapshots[0] != "snap_1" {
		t.Fatalf("expected snap_1 compressed (and HEAD snap_2 left hot), got %+v", rep2.CompressedSnapshots)
	}

	// Pass 3 immediately after: fully converged and idle (NextDeadline == nil).
	rep3, err := Converge(context.Background(), Options{
		Workspace: ws,
		Now:       future.Add(time.Minute),
		ColdAfter: 30 * time.Minute,
		OrphanTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Converge pass 3 failed: %v", err)
	}
	if rep3.Changed() || rep3.NextDeadline != nil {
		t.Fatalf("expected idle no-op pass 3, got %+v", rep3)
	}
	if txt := FormatReport(rep3); !strings.Contains(txt, "next_deadline=idle") {
		t.Fatalf("unexpected formatted report: %s", txt)
	}
}

func TestWatch_EdgeWakeupAndPreciseDeadline(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "svc.go")
	if err := os.WriteFile(f, []byte("package svc\nconst X = 1\n"), 0o644); err != nil {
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
	truthStore, err := truth.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	s1, err := snapStore.Create("snap_1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n1, err := dagStore.AppendNode(dag.StepNode{ID: "s1", SnapshotID: s1.ID, Note: "init"})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := truth.CaptureEvidence(snapStore, s1.ID, []string{"svc.go"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := truthStore.Add(truth.Claim{ID: "c1", StepID: n1.ID, SnapshotID: s1.ID, Summary: "X=1", Evidence: ev}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var reports []Report
	doneCh := make(chan error, 1)

	go func() {
		doneCh <- Watch(ctx, WatchOptions{
			Converge: Options{
				Workspace: ws,
				OrphanTTL: 120 * time.Millisecond,
			},
			Debounce: 30 * time.Millisecond,
			OnConverge: func(rep Report, err error) {
				if err != nil {
					t.Errorf("OnConverge error: %v", err)
					return
				}
				mu.Lock()
				reports = append(reports, rep)
				mu.Unlock()
			},
		})
	}()

	// Wait for initial pass.
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) >= 1
	})

	// Trigger Edge wakeup by mutating svc.go, taking step 2, and creating a fresh orphan dir.
	if err := os.WriteFile(f, []byte("package svc\nconst X = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2, err := snapStore.Create("snap_2", snapshot.Options{ParentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{ID: "s2", SnapshotID: s2.ID, Note: "bump"}); err != nil {
		t.Fatal(err)
	}
	orphanDir := filepath.Join(ws, snapshot.DefaultStoreDir, "tmp", "try-ephemeral")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Edge wakeup should reconcile c1 -> stale, and Precise Deadline should clean try-ephemeral after 120ms.
	waitFor(t, 3*time.Second, func() bool {
		ts, err := truth.NewFileStore(ws)
		if err != nil {
			return false
		}
		c, err := ts.Get("c1")
		if err != nil || c.Status != truth.ClaimStale {
			return false
		}
		_, statErr := os.Stat(orphanDir)
		return os.IsNotExist(statErr)
	})

	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Watch exited with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not shut down promptly after cancel")
	}
}

func TestWatch_FSEventsRecursiveSubdirWakeup(t *testing.T) {
	ws := t.TempDir()
	nestedDir := filepath.Join(ws, "pkg", "deep", "sub")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(ws, snapshot.DefaultStoreDir)
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var passCount int
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Watch(ctx, WatchOptions{
			Converge:    Options{Workspace: ws},
			Debounce:    40 * time.Millisecond,
			UseFSEvents: true,
			OnConverge: func(_ Report, err error) {
				if err != nil {
					return
				}
				mu.Lock()
				passCount++
				mu.Unlock()
			},
		})
	}()

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return passCount >= 1
	})

	mu.Lock()
	before := passCount
	mu.Unlock()

	// Write inside a deep nested directory that kqueue's fixed watchTargets does not monitor.
	if err := os.WriteFile(filepath.Join(nestedDir, "change.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return passCount > before
	})

	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Watch(FSEvents) exited with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch(FSEvents) did not shut down promptly")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}
