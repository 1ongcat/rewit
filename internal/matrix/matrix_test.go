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

func TestRun_WarmCacheIsolationAndNoSnapshotPollution(t *testing.T) {
	ws := t.TempDir()
	srcFile := filepath.Join(ws, "src.txt")
	if err := os.WriteFile(srcFile, []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(ws, "target", "cached.bin")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFile, []byte("hot"), 0o644); err != nil {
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
			{Label: "a", Command: `test "$(cat target/cached.bin)" = "hot" && echo mutated-a > target/cached.bin && echo from-a > src.txt`},
			{Label: "b", Command: `test "$(cat target/cached.bin)" = "hot" && echo mutated-b > target/cached.bin && echo from-b > src.txt`},
		},
		SnapStore:   snapStore,
		DAGStore:    dagStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
		WarmCache:   true,
		Promote:     "a",
		Cleanup:     true,
	})
	if err != nil {
		t.Fatalf("matrix Run with WarmCache failed: %v", err)
	}
	if rep.PromotedBranch != "try-a" {
		t.Fatalf("expected PromotedBranch=try-a, got %q", rep.PromotedBranch)
	}
	for _, r := range rep.Results {
		if r.ExitCode != 0 || r.Error != "" {
			t.Fatalf("variant %s failed: exit=%d err=%q out=%q", r.Label, r.ExitCode, r.Error, r.Output)
		}
		if len(r.WarmCaches) != 1 || r.WarmCaches[0] != "target" {
			t.Fatalf("variant %s expected WarmCaches=[target], got %v", r.Label, r.WarmCaches)
		}
		for _, f := range r.Diff.Files {
			if strings.HasPrefix(f.Path, "target/") || f.Path == "target" {
				t.Fatalf("variant %s diff polluted by warm cache path: %+v", r.Label, f)
			}
		}
	}

	// Workspace src.txt should be promoted from variant a, while original target/cached.bin stays untouched.
	gotSrc, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotSrc)) != "from-a" {
		t.Fatalf("expected src.txt=from-a, got %q", gotSrc)
	}
	gotCache, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotCache)) != "hot" {
		t.Fatalf("expected workspace target/cached.bin to stay hot, got %q", gotCache)
	}
}
