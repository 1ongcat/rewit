package matrix

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/diff"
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
	if rep.Footprint == nil || rep.Footprint.IntervalMaxPhysFootprint == 0 {
		t.Fatalf("expected non-nil Footprint telemetry with IntervalMaxPhysFootprint > 0, got %+v", rep.Footprint)
	}
	if rep.Footprint.LifetimeMaxPhysFootprint < rep.Footprint.IntervalMaxPhysFootprint {
		t.Fatalf("expected LifetimeMaxPhysFootprint >= IntervalMaxPhysFootprint, got %+v", rep.Footprint)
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
	if !strings.Contains(md, "# Rewit Counterfactual Matrix") || !strings.Contains(md, "| win |") || !strings.Contains(md, "Phys Footprint") {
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

func TestRun_CausalTraceFirstDivergenceAndTruthBinding(t *testing.T) {
	traceLib, err := filepath.Abs(filepath.Join("..", "..", "bin", "librewit_trace.dylib"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(traceLib); err != nil {
		t.Skipf("librewit_trace.dylib not built yet (%s): run `just build-trace`", traceLib)
	}

	// Build a tiny non-SIP C helper binary in TempDir that reads a file and queries an env var.
	helperDir := t.TempDir()
	helperSrc := filepath.Join(helperDir, "probe.c")
	helperBin := filepath.Join(helperDir, "probe")
	srcCode := `#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
int main(int argc, char **argv) {
    const char *m = getenv("REWIT_TEST_MODE");
    if (argc > 1) {
        int fd = open(argv[1], O_RDONLY);
        if (fd >= 0) {
            char buf[64];
            (void)read(fd, buf, sizeof(buf));
            close(fd);
        }
    }
    return (m && m[0] == 'f') ? 1 : 0;
}
`
	if err := os.WriteFile(helperSrc, []byte(srcCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("clang", "-O2", "-o", helperBin, helperSrc).CombinedOutput(); err != nil {
		t.Fatalf("compile helper probe: %v (%s)", err, out)
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "input.toml"), []byte("version = 1\n"), 0o644); err != nil {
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
			{Label: "pass", Command: "REWIT_TEST_MODE=pass " + helperBin + " input.toml"},
			{Label: "fail", Command: "REWIT_TEST_MODE=fail " + helperBin + " input.toml"},
		},
		SnapStore:   snapStore,
		DAGStore:    dagStore,
		ReplayStore: replayStore,
		TruthStore:  truthStore,
		Promote:     "auto",
		Cleanup:     true,
		Sandbox: SandboxOptions{
			CausalTrace:  true,
			TraceLibPath: traceLib,
		},
	})
	if err != nil {
		t.Fatalf("matrix Run with CausalTrace failed: %v", err)
	}
	if rep.CausalityDiff == nil || rep.CausalityDiff.FirstDivergence == nil {
		t.Fatalf("expected non-nil CausalityDiff.FirstDivergence, got %+v", rep.CausalityDiff)
	}
	if rep.CausalityDiff.FirstDivergence.Kind != "env" || rep.CausalityDiff.FirstDivergence.Key != "REWIT_TEST_MODE" {
		t.Fatalf("expected FirstDivergence on env REWIT_TEST_MODE, got %+v", rep.CausalityDiff.FirstDivergence)
	}

	// Verify diff.CompareNodes with WithCausal also surfaces the exact same divergence.
	td, err := diff.CompareNodes(rep.Results[0].Step, rep.Results[1].Step, snapStore, replayStore, diff.CompareOptions{
		WithCausal: true,
	})
	if err != nil {
		t.Fatalf("CompareNodes WithCausal failed: %v", err)
	}
	if td.Causality == nil || td.Causality.FirstDivergence == nil || td.Causality.FirstDivergence.Key != "REWIT_TEST_MODE" {
		t.Fatalf("expected CompareNodes Causality FirstDivergence on REWIT_TEST_MODE, got %+v", td.Causality)
	}

	// Verify TruthStore auto-recorded a claim bound to input.toml, and mutating input.toml marks it stale!
	claims := truthStore.List(truth.ClaimActive)
	if len(claims) != 1 || len(claims[0].Evidence) == 0 {
		t.Fatalf("expected 1 active causal claim with evidence, got %+v", claims)
	}
	foundInput := false
	for _, ev := range claims[0].Evidence {
		if ev.Path == "input.toml" && ev.SHA256 != "" {
			foundInput = true
		}
	}
	if !foundInput {
		t.Fatalf("expected claim evidence to contain input.toml with sha256, got %+v", claims[0].Evidence)
	}

	// Mutate input.toml, take next step, and reconcile -> claim must become stale!
	if err := os.WriteFile(filepath.Join(ws, "input.toml"), []byte("version = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nextSnap, err := snapStore.Create("", snapshot.Options{ParentID: rep.Results[0].Step.SnapshotID})
	if err != nil {
		t.Fatal(err)
	}
	nextNode, err := dagStore.AppendNode(dag.StepNode{
		SnapshotID: nextSnap.ID,
		Note:       "mutated input",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, nextNode.ID)
	if err != nil {
		t.Fatalf("ReconcileWithSnapshots failed: %v", err)
	}
	if rec.Stale != 1 {
		t.Fatalf("expected causal claim to become stale after input.toml drift, got %+v", rec)
	}
}
