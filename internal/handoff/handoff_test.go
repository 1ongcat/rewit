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

func TestBuildSummary_CommitAndPRMarkdown(t *testing.T) {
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
	truthStore, err := truth.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	appFile := filepath.Join(ws, "app.go")
	if err := os.WriteFile(appFile, []byte("package main\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap1, err := snapStore.Create("", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cpNode, err := dagStore.AppendNode(dag.StepNode{SnapshotID: snap1.ID, Note: "post-commit"})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(appFile, []byte("package main\nfunc Run() { println(1) }\nfunc Helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := snapStore.Create("", snapshot.Options{ParentID: snap1.ID})
	if err != nil {
		t.Fatal(err)
	}
	step2, err := dagStore.AppendNode(dag.StepNode{SnapshotID: snap2.ID, Note: "add helper"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replayStore.Record(replay.ToolIO{
		StepID:   step2.ID,
		ToolName: "just check",
		Input:    "just check",
		ExitCode: 0,
	}); err != nil {
		t.Fatal(err)
	}

	sum, err := BuildSummary(context.Background(), SummarizeOptions{
		BaseNode:    cpNode,
		TargetNode:  step2,
		DAGStore:    dagStore,
		SnapStore:   snapStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
	})
	if err != nil {
		t.Fatalf("BuildSummary failed: %v", err)
	}
	if sum.StepsCount != 1 || len(sum.PassedTools) != 1 {
		t.Fatalf("unexpected summary counts: %+v", sum)
	}

	commitMsg := RenderCommitMessage(sum)
	if !strings.Contains(commitMsg, "modified app.go") || !strings.Contains(commitMsg, "PASS: just check") {
		t.Fatalf("unexpected commit message:\n%s", commitMsg)
	}

	prMD := RenderPRMarkdown(sum)
	if !strings.Contains(prMD, "### Verification") || !strings.Contains(prMD, "`Helper` added") {
		t.Fatalf("unexpected PR markdown:\n%s", prMD)
	}
}

func TestDecisionsInHandoffAndCommitSummary(t *testing.T) {
	ws := t.TempDir()
	srcFile := filepath.Join(ws, "app.go")
	if err := os.WriteFile(srcFile, []byte("package app\n\nfunc Main() {}\n"), 0o644); err != nil {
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

	// Pre-checkpoint global decision.
	snap0, err := snapStore.Create("snap_0", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: snap0.ID,
		Note:       "init",
		Decision: &dag.Decision{
			Choice:    "Never introduce CGO",
			Rejected:  []string{"sqlite-cgo"},
			Rationale: "Keep single static darwin/arm64 binary",
			Scope:     dag.DecisionScopeGlobal,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Checkpoint baseline.
	snap1, err := snapStore.Create("snap_1", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cpNode, err := dagStore.AppendNode(dag.StepNode{SnapshotID: snap1.ID, Note: "post-commit"})
	if err != nil {
		t.Fatal(err)
	}

	// Intra-commit step with branch decision.
	if err := os.WriteFile(srcFile, []byte("package app\n\nfunc Main() {}\nfunc Decide() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := snapStore.Create("snap_2", snapshot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	step2, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: snap2.ID,
		Note:       "add Decide",
		Decision: &dag.Decision{
			Question:  "How to store user decisions?",
			Choice:    "First-class Decision field on StepNode",
			Rejected:  []string{"ad-hoc Note text"},
			Rationale: "Structured handoff and commit message generation",
			Scope:     dag.DecisionScopeBranch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Handoff should include BOTH pre-checkpoint global decision and intra-commit decision.
	pack, err := Build(context.Background(), BuildOptions{
		BaseNode:    cpNode,
		TargetNode:  step2,
		DAGStore:    dagStore,
		SnapStore:   snapStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(pack.Decisions) != 2 {
		t.Fatalf("expected 2 handoff decisions (global + branch), got %d: %+v", len(pack.Decisions), pack.Decisions)
	}
	md := RenderMarkdown(pack)
	if !strings.Contains(md, "## User Decisions") ||
		!strings.Contains(md, "Never introduce CGO") ||
		!strings.Contains(md, "First-class Decision field on StepNode") {
		t.Fatalf("unexpected handoff markdown:\n%s", md)
	}

	// CommitSummary should include only the intra-commit decision (not pre-checkpoint global).
	sum, err := BuildSummary(context.Background(), SummarizeOptions{
		BaseNode:    cpNode,
		TargetNode:  step2,
		DAGStore:    dagStore,
		SnapStore:   snapStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
	})
	if err != nil {
		t.Fatalf("BuildSummary failed: %v", err)
	}
	if len(sum.Decisions) != 1 {
		t.Fatalf("expected 1 intra-commit decision in summary, got %d: %+v", len(sum.Decisions), sum.Decisions)
	}

	commitMsg := RenderCommitMessage(sum)
	if !strings.Contains(commitMsg, "Decisions:") ||
		!strings.Contains(commitMsg, "First-class Decision field on StepNode") ||
		strings.Contains(commitMsg, "Never introduce CGO") {
		t.Fatalf("unexpected commit message:\n%s", commitMsg)
	}

	prMD := RenderPRMarkdown(sum)
	if !strings.Contains(prMD, "### Decisions") || !strings.Contains(prMD, "ad-hoc Note text") {
		t.Fatalf("unexpected PR markdown:\n%s", prMD)
	}
}
