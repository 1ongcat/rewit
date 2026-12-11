package matrix

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func TestRun_ParallelVariantsAndPromoteAuto(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "val.txt")
	if err := os.WriteFile(target, []byte("init"), 0o644); err != nil {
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
	replayStore, err := replay.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	truthStore, err := truth.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	baseSnap, err := snapStore.Create("", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	baseNode, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: baseSnap.ID,
		Note:       "base",
	})
	if err != nil {
		t.Fatal(err)
	}

	rep, err := Run(context.Background(), Options{
		BaseNode: baseNode,
		Variants: []Variant{
			{Label: "fail", Command: "echo broken > val.txt && exit 1"},
			{Label: "win", Command: "echo fixed > val.txt"},
		},
		SnapStore:   snapStore,
		DAGStore:    dagStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
		Promote:     "auto",
		Cleanup:     true,
	})
	if err != nil {
		t.Fatalf("matrix Run failed: %v", err)
	}
	if rep.PromotedBranch != "try-win" {
		t.Fatalf("expected PromotedBranch=try-win, got %q", rep.PromotedBranch)
	}
	if len(rep.Results) != 2 || rep.Results[0].ExitCode != 1 || rep.Results[1].ExitCode != 0 || !rep.Results[1].Promoted {
		t.Fatalf("unexpected results: %+v", rep.Results)
	}

	// Workspace should now reflect the promoted winning branch!
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "fixed" {
		t.Fatalf("expected workspace val.txt=fixed after promote, got %q", got)
	}

	md := RenderMarkdown(rep)
	if !strings.Contains(md, "# Rewit Counterfactual Matrix") || !strings.Contains(md, "| win |") {
		t.Fatalf("unexpected markdown:\n%s", md)
	}
}
