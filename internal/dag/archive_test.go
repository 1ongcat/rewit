package dag

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileStore_ArchiveBeforeLatestCheckpointAndReload(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	// Pre-checkpoint steps, including a global decision.
	s1, err := store.AppendNode(StepNode{
		ID:         "s1",
		SnapshotID: "snap_1",
		Note:       "explore",
		Decision: &Decision{
			Choice:    "keep-zero-cgo",
			Rationale: "pure Go portability",
			Scope:     DecisionScopeGlobal,
		},
	})
	if err != nil {
		t.Fatalf("append s1: %v", err)
	}
	if _, err := store.AppendNode(StepNode{
		ID:         "s2",
		SnapshotID: "snap_2",
		Note:       "implement",
	}); err != nil {
		t.Fatalf("append s2: %v", err)
	}

	// Checkpoint node.
	cp, err := store.AppendNode(StepNode{
		ID:         "cp1",
		SnapshotID: "snap_cp1",
		Note:       "post-commit",
	})
	if err != nil {
		t.Fatalf("append cp1: %v", err)
	}

	rep, err := store.ArchiveBeforeLatestCheckpoint()
	if err != nil {
		t.Fatalf("ArchiveBeforeLatestCheckpoint: %v", err)
	}
	if rep.ArchivedEntries != 2 || rep.KeptEntries != 1 {
		t.Fatalf("unexpected archive report: %+v", rep)
	}
	if len(rep.ArchiveFiles) != 1 {
		t.Fatalf("expected 1 archive file, got %v", rep.ArchiveFiles)
	}

	expectedName := archiveFileName(time.Now().Local().Format("2006-01-02"), 0)
	if filepath.Base(rep.ArchiveFiles[0]) != expectedName {
		t.Fatalf("archive filename = %q, want %q", filepath.Base(rep.ArchiveFiles[0]), expectedName)
	}

	// Active oplog.jsonl should contain only cp1.
	activeLines, _, err := readOplogLines(store.OplogPath)
	if err != nil {
		t.Fatalf("read active oplog: %v", err)
	}
	if len(activeLines) != 1 {
		t.Fatalf("expected 1 active line, got %d", len(activeLines))
	}

	// Append a post-checkpoint step.
	s3, err := store.AppendNode(StepNode{
		ID:         "s3",
		SnapshotID: "snap_3",
		Note:       "after-cp",
	})
	if err != nil {
		t.Fatalf("append s3: %v", err)
	}

	// Reload from disk and verify full causal timeline + global decisions survive.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload NewFileStore: %v", err)
	}
	if got := reloaded.LatestCheckpointID(); got != cp.ID {
		t.Fatalf("LatestCheckpointID() = %q, want %q", got, cp.ID)
	}
	allNodes, err := reloaded.Log("")
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(allNodes) != 4 || allNodes[0].ID != s1.ID || allNodes[3].ID != s3.ID {
		t.Fatalf("unexpected reloaded nodes: %+v", allNodes)
	}
	decs := reloaded.DecisionsInRange(cp.ID, s3.ID, true)
	if len(decs) != 1 || decs[0].Decision.Choice != "keep-zero-cgo" {
		t.Fatalf("expected global decision to survive archive reload, got %+v", decs)
	}
}

func TestFileStore_ArchiveRollsOverAt64KiB(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	// Write enough entries (> 130 KiB) to force at least 3 chunks:
	// oplog-YYYY-MM-DD.jsonl, oplog-YYYY-MM-DD_1.jsonl, oplog-YYYY-MM-DD_2.jsonl.
	bigNote := strings.Repeat("x", 4096)
	const count = 36
	for i := 0; i < count; i++ {
		if _, err := store.AppendNode(StepNode{
			ID:         fmt.Sprintf("step_%02d", i),
			SnapshotID: fmt.Sprintf("snap_%02d", i),
			Note:       bigNote,
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if _, err := store.AppendNode(StepNode{
		ID:         "cp_big",
		SnapshotID: "snap_cp_big",
		Note:       "checkpoint",
	}); err != nil {
		t.Fatalf("append checkpoint: %v", err)
	}

	rep, err := store.ArchiveBeforeLatestCheckpoint()
	if err != nil {
		t.Fatalf("ArchiveBeforeLatestCheckpoint: %v", err)
	}
	if rep.ArchivedEntries != count {
		t.Fatalf("ArchivedEntries = %d, want %d", rep.ArchivedEntries, count)
	}
	if len(rep.ArchiveFiles) < 3 {
		t.Fatalf("expected >= 3 archive files for >130 KiB payload, got %d: %v", len(rep.ArchiveFiles), rep.ArchiveFiles)
	}

	date := time.Now().Local().Format("2006-01-02")
	for idx, path := range rep.ArchiveFiles {
		wantName := archiveFileName(date, idx)
		if filepath.Base(path) != wantName {
			t.Fatalf("chunk %d name = %q, want %q", idx, filepath.Base(path), wantName)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Size() > maxArchiveFileSize {
			t.Fatalf("chunk %s size = %d > %d", path, info.Size(), maxArchiveFileSize)
		}
	}

	// Verify reload preserves exact order across chunks.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	nodes, err := reloaded.Log("")
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(nodes) != count+1 {
		t.Fatalf("reloaded node count = %d, want %d", len(nodes), count+1)
	}
	if nodes[0].ID != "step_00" || nodes[count-1].ID != fmt.Sprintf("step_%02d", count-1) || nodes[count].ID != "cp_big" {
		t.Fatalf("unexpected order after multi-chunk reload: first=%s last=%s", nodes[0].ID, nodes[len(nodes)-1].ID)
	}
}

func TestListArchiveFiles_NumericChunkSort(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"oplog-2026-12-12_10.jsonl",
		"oplog-2026-12-12_2.jsonl",
		"oplog-2026-12-12.jsonl",
		"oplog-2026-12-12_1.jsonl",
		"oplog-2026-12-11.jsonl",
		"ignore-me.txt",
		"oplog-bad-date.jsonl",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := listArchiveFiles(dir)
	if err != nil {
		t.Fatalf("listArchiveFiles: %v", err)
	}
	want := []string{
		"oplog-2026-12-11.jsonl",
		"oplog-2026-12-12.jsonl",
		"oplog-2026-12-12_1.jsonl",
		"oplog-2026-12-12_2.jsonl",
		"oplog-2026-12-12_10.jsonl",
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if filepath.Base(got[i]) != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, filepath.Base(got[i]), want[i])
		}
	}
}

func TestFileStore_CompressColdArchivesAndTransparentReload(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "step_1", SnapshotID: "snap_1", Note: "initial work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "step_2", SnapshotID: "snap_2", Note: "checkpoint: v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "step_3", SnapshotID: "snap_3", Note: "post checkpoint"}); err != nil {
		t.Fatal(err)
	}

	rep, err := store.ArchiveBeforeLatestCheckpoint()
	if err != nil {
		t.Fatalf("ArchiveBeforeLatestCheckpoint: %v", err)
	}
	if rep.ArchivedEntries != 1 || len(rep.ArchiveFiles) != 1 {
		t.Fatalf("unexpected archive report: %+v", rep)
	}

	now := time.Now().UTC()
	// Too fresh -> should not compress yet, and should report a future deadline.
	comp1, nextDue, err := store.CompressColdArchives(30*time.Minute, now, false)
	if err != nil {
		t.Fatalf("CompressColdArchives(fresh): %v", err)
	}
	if len(comp1) != 0 || nextDue == nil {
		t.Fatalf("expected 0 compressed and non-nil nextDue, got comp=%v nextDue=%v", comp1, nextDue)
	}

	// Past threshold -> compresses to .jsonl.lzfse and removes plain .jsonl.
	comp2, nextDue2, err := store.CompressColdArchives(30*time.Minute, now.Add(1*time.Hour), false)
	if err != nil {
		t.Fatalf("CompressColdArchives(cold): %v", err)
	}
	if len(comp2) != 1 || nextDue2 != nil {
		t.Fatalf("expected 1 compressed and nil nextDue, got comp=%v nextDue=%v", comp2, nextDue2)
	}
	lzfsePath := filepath.Join(store.ArchiveDir(), comp2[0]+".lzfse")
	if _, err := os.Stat(lzfsePath); err != nil {
		t.Fatalf("expected compressed archive %s to exist: %v", lzfsePath, err)
	}
	if _, err := os.Stat(filepath.Join(store.ArchiveDir(), comp2[0])); !os.IsNotExist(err) {
		t.Fatalf("expected plain archive to be removed, got err=%v", err)
	}

	// Reload from scratch and verify all 3 steps (including step_1 from .jsonl.lzfse) are intact.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload FileStore with .lzfse archive: %v", err)
	}
	nodes, err := reloaded.Log("")
	if err != nil {
		t.Fatalf("reloaded.Log: %v", err)
	}
	if len(nodes) != 3 || nodes[0].ID != "step_1" || nodes[2].ID != "step_3" {
		t.Fatalf("unexpected reloaded nodes: %+v", nodes)
	}
}
