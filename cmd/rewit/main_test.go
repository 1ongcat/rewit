package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func TestCLI_SnapshotWorkflow(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "note.txt")
	if err := os.WriteFile(filePath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer

	if err := run([]string{"snapshot", "init", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("init failed: %v (%s)", err, errBuf.String())
	}

	out.Reset()
	if err := run([]string{"snapshot", "create", "-C", ws, "-json", "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("create failed: %v (%s)", err, errBuf.String())
	}
	var created snapshot.Info
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode create json: %v", err)
	}
	if created.ID != "s1" {
		t.Fatalf("created ID = %q, want s1", created.ID)
	}

	if err := os.WriteFile(filePath, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"snapshot", "list", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("list failed: %v", err)
	}
	var list []snapshot.Info
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("decode list json: %v", err)
	}
	if len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("unexpected list: %+v", list)
	}

	forkDst := filepath.Join(t.TempDir(), "fork-s1")
	out.Reset()
	if err := run([]string{"snapshot", "fork", "-C", ws, "s1", forkDst}, &out, &errBuf); err != nil {
		t.Fatalf("fork failed: %v", err)
	}
	gotFork, err := os.ReadFile(filepath.Join(forkDst, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFork) != "v1" {
		t.Fatalf("fork note.txt = %q, want v1", gotFork)
	}

	out.Reset()
	if err := run([]string{"snapshot", "restore", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	gotWS, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotWS) != "v1" {
		t.Fatalf("restored note.txt = %q, want v1", gotWS)
	}

	out.Reset()
	if err := run([]string{"snapshot", "compress", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("compress failed: %v", err)
	}

	aarDst := filepath.Join(t.TempDir(), "s1.aar")
	out.Reset()
	if err := run([]string{"snapshot", "archive", "-C", ws, "s1", aarDst}, &out, &errBuf); err != nil {
		t.Fatalf("archive failed: %v", err)
	}
	if _, err := os.Stat(aarDst); err != nil {
		t.Fatalf("expected archive at %s: %v", aarDst, err)
	}

	out.Reset()
	if err := run([]string{"snapshot", "delete", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
}

func TestCLI_TimelineWorkflow(t *testing.T) {
	ws := t.TempDir()
	mainFile := filepath.Join(ws, "main.txt")
	if err := os.WriteFile(mainFile, []byte("step-1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer

	// step 1
	if err := run([]string{"step", "-C", ws, "-conv", "conv-1", "-session", "sess-1", "-note", "v1", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v (%s)", err, errBuf.String())
	}
	var s1 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s1); err != nil {
		t.Fatalf("decode step 1: %v", err)
	}

	// mutate and step 2
	if err := os.WriteFile(mainFile, []byte("step-2-broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "v2", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}

	// fork from step 1 with APFS worktree clone
	forkDir := filepath.Join(t.TempDir(), "alt-ws")
	out.Reset()
	if err := run([]string{"fork", "-C", ws, "-dir", forkDir, "-json", s1.ID, "alt"}, &out, &errBuf); err != nil {
		t.Fatalf("fork failed: %v (%s)", err, errBuf.String())
	}
	gotFork, err := os.ReadFile(filepath.Join(forkDir, "main.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFork) != "step-1" {
		t.Fatalf("fork worktree = %q, want step-1", gotFork)
	}

	// rewind main workspace back to step 1
	out.Reset()
	if err := run([]string{"rewind", "-C", ws, "-json", s1.ID}, &out, &errBuf); err != nil {
		t.Fatalf("rewind failed: %v", err)
	}
	gotWS, err := os.ReadFile(mainFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotWS) != "step-1" {
		t.Fatalf("rewound workspace = %q, want step-1", gotWS)
	}

	// log -all should contain 3 nodes (s1, s2, fork)
	out.Reset()
	if err := run([]string{"log", "-C", ws, "-all", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("log failed: %v", err)
	}
	var nodes []dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &nodes); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("expected 3 nodes in log -all, got %d", len(nodes))
	}
}

func TestCLI_ReplayWorkflow(t *testing.T) {
	ws := t.TempDir()
	var out, errBuf bytes.Buffer

	// Record a live command for step s1.
	if err := run([]string{"replay", "record", "-C", ws, "-step", "s1", "-json", "--", "echo", "deterministic-output"}, &out, &errBuf); err != nil {
		t.Fatalf("replay record failed: %v (%s)", err, errBuf.String())
	}
	var rec replay.ToolIO
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil {
		t.Fatalf("decode record json: %v", err)
	}
	if rec.Stubbed || rec.ExitCode != 0 {
		t.Fatalf("unexpected record result: %+v", rec)
	}

	// Replay in stub mode.
	out.Reset()
	if err := run([]string{"replay", "stub", "-C", ws, "-step", "s1", "-json", "--", "echo", "deterministic-output"}, &out, &errBuf); err != nil {
		t.Fatalf("replay stub failed: %v (%s)", err, errBuf.String())
	}
	var stub replay.ToolIO
	if err := json.Unmarshal(out.Bytes(), &stub); err != nil {
		t.Fatalf("decode stub json: %v", err)
	}
	if !stub.Stubbed || stub.Output != rec.Output {
		t.Fatalf("unexpected stub result: %+v", stub)
	}

	// List recorded tool I/O.
	out.Reset()
	if err := run([]string{"replay", "list", "-C", ws, "-step", "s1", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("replay list failed: %v", err)
	}
	var list []replay.ToolIO
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("decode list json: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 entry in replay list, got %d", len(list))
	}
}

func TestCLI_DiffWorkflow(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "code.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	var s1 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s1); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}
	var s2 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s2); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"diff", "-C", ws, "-json", s1.ID, "main"}, &out, &errBuf); err != nil {
		t.Fatalf("diff failed: %v (%s)", err, errBuf.String())
	}
	var td diff.TimelineDiff
	if err := json.Unmarshal(out.Bytes(), &td); err != nil {
		t.Fatalf("decode diff json: %v", err)
	}
	if td.Summary.Modified != 1 || len(td.Files) != 1 || td.Files[0].Path != "code.go" {
		t.Fatalf("unexpected diff result: %+v", td)
	}
}

func TestCLI_TruthWorkflow(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	var s1 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s1); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	var s2 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s2); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"truth", "add", "-C", ws, "-step", s2.ID, "-summary", "v2 claim", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("truth add failed: %v (%s)", err, errBuf.String())
	}

	// Rewind to s1, reconcile claims (s2 claim becomes stale), then GC unreachable s2 snapshot.
	if err := run([]string{"rewind", "-C", ws, s1.ID}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"truth", "reconcile", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("truth reconcile failed: %v", err)
	}
	var recRep truth.ReconcileReport
	if err := json.Unmarshal(out.Bytes(), &recRep); err != nil {
		t.Fatal(err)
	}
	if recRep.Stale != 1 {
		t.Fatalf("expected 1 stale claim, got %+v", recRep)
	}

	out.Reset()
	if err := run([]string{"truth", "gc", "-C", ws, "-active-only", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("truth gc failed: %v", err)
	}
	var gcRep truth.GCReport
	if err := json.Unmarshal(out.Bytes(), &gcRep); err != nil {
		t.Fatal(err)
	}
	if len(gcRep.Reachable) != 1 || len(gcRep.Collected) != 1 {
		t.Fatalf("unexpected gc report: %+v", gcRep)
	}
}

func TestCLI_TreeWorkflow(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "first", "-json"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	var s1 dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &s1); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"fork", "-C", ws, s1.ID, "alt"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"tree", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("tree ascii failed: %v", err)
	}
	if !strings.Contains(out.String(), s1.ID) || !strings.Contains(out.String(), "*HEAD") {
		t.Fatalf("unexpected tree output:\n%s", out.String())
	}

	mmdPath := filepath.Join(t.TempDir(), "timeline.mmd")
	out.Reset()
	if err := run([]string{"tree", "-C", ws, "-format", "mermaid", "-o", mmdPath}, &out, &errBuf); err != nil {
		t.Fatalf("tree mermaid export failed: %v", err)
	}
	data, err := os.ReadFile(mmdPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "flowchart TD\n") {
		t.Fatalf("unexpected mermaid file:\n%s", data)
	}
}
