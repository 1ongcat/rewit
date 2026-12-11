package handoff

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

func TestBuild_SymbolFailedToolAndClaims(t *testing.T) {
	ws := t.TempDir()
	codeV1 := `package app

type Config struct {
	Port int
}

func Start() int {
	return 1
}

func Legacy() {}
`
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte(codeV1), 0o644); err != nil {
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

	s1, err := snapStore.Create("", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n1, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: s1.ID,
		Note:       "base",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mutate app.go: modify Start, remove Legacy, add Stop, keep Config unchanged.
	codeV2 := `package app

type Config struct {
	Port int
}

func Start() int {
	return 2
}

func Stop() {}
`
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte(codeV2), 0o644); err != nil {
		t.Fatal(err)
	}

	s2, err := snapStore.Create("", snapshot.Options{ParentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: s2.ID,
		Note:       "refactor",
	})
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

	if _, err := truthStore.Add(truth.Claim{
		Summary:    "app.Start returns port status code 2",
		StepID:     n2.ID,
		SnapshotID: s2.ID,
	}); err != nil {
		t.Fatal(err)
	}

	pack, err := Build(context.Background(), BuildOptions{
		BaseNode:    n1,
		TargetNode:  n2,
		SnapStore:   snapStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	if pack.Summary.Modified != 1 || len(pack.FailedTools) != 1 || len(pack.ActiveClaims) != 1 {
		t.Fatalf("unexpected pack summary/tools/claims: %+v", pack)
	}

	gotSyms := make(map[string]string)
	for _, sym := range pack.Symbols {
		gotSyms[sym.Kind+":"+sym.Name] = sym.Status
	}
	if gotSyms["func:Start"] != "modified" || gotSyms["func:Stop"] != "added" || gotSyms["func:Legacy"] != "deleted" {
		t.Fatalf("unexpected symbol deltas: %+v", gotSyms)
	}
	if _, hasConfig := gotSyms["type:Config"]; hasConfig {
		t.Fatalf("unchanged type Config should not appear in symbol deltas: %+v", gotSyms)
	}

	md := RenderMarkdown(pack)
	if !strings.Contains(md, "# Rewit State Handoff") || !strings.Contains(md, "**Start**") || !strings.Contains(md, "go_test") {
		t.Fatalf("unexpected markdown:\n%s", md)
	}
}
