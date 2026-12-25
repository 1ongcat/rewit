package dag

import (
	"errors"
	"fmt"
	"testing"
)

func TestBranchHierarchyAndScope(t *testing.T) {
	if got := ParentBranch("main.try_a.sub1"); got != "main.try_a" {
		t.Fatalf("ParentBranch got=%q", got)
	}
	if !IsChildBranch("main.try_a", "main.try_a.sub1") {
		t.Fatalf("expected IsChildBranch true")
	}
	if IsChildBranch("main.try_a", "main.try_ab") {
		t.Fatalf("expected IsChildBranch false for prefix trap")
	}
	anc := BranchAncestors("main.try_a.sub1")
	if len(anc) != 3 || anc[0] != "main" || anc[1] != "main.try_a" || anc[2] != "main.try_a.sub1" {
		t.Fatalf("unexpected ancestors: %v", anc)
	}

	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.AppendNode(StepNode{
		ID:             "s1",
		Branch:         "main",
		SnapshotID:     "snap1",
		ArtifactState:  ArtifactLive,
		ExecutionState: ExecutionComplete,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.AppendNode(StepNode{
		ID:             "s2",
		ParentID:       s1.ID,
		Branch:         "main.sub1",
		SnapshotID:     "snap2",
		ArtifactState:  ArtifactLive,
		ExecutionState: ExecutionComplete,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.AppendNode(StepNode{
		ID:             "s3",
		ParentID:       s1.ID,
		Branch:         "other",
		SnapshotID:     "snap3",
		ArtifactState:  ArtifactPending,
		ExecutionState: ExecutionRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	onlyMain := store.NodesInBranchScope("main", false)
	if len(onlyMain) != 1 || onlyMain[0].ID != "s1" {
		t.Fatalf("unexpected onlyMain: %+v", onlyMain)
	}
	withChildren := store.NodesInBranchScope("main", true)
	if len(withChildren) != 2 {
		t.Fatalf("expected 2 nodes in main.*, got %d", len(withChildren))
	}
}

func TestQueryLineageSubgraph_BoundedAndLimit(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prev := ""
	for i := 1; i <= 5; i++ {
		n, err := store.AppendNode(StepNode{
			ID:         fmt.Sprintf("s%d", i),
			ParentID:   prev,
			Branch:     "main",
			SnapshotID: fmt.Sprintf("snap%d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		prev = n.ID
	}

	sub, err := store.QueryLineageSubgraph("s3", 1, 100)
	if err != nil {
		t.Fatalf("QueryLineageSubgraph: %v", err)
	}
	if len(sub.Nodes) != 3 {
		t.Fatalf("expected 3 nodes within 1 hop of s3 (s2,s3,s4), got %d", len(sub.Nodes))
	}
	if len(sub.Edges) == 0 {
		t.Fatalf("expected INPUT/OUTPUT edges")
	}

	_, err = store.QueryLineageSubgraph("s3", 10, 2)
	if !errors.Is(err, ErrLineageLimitExceeded) {
		t.Fatalf("expected ErrLineageLimitExceeded, got %v", err)
	}
}
