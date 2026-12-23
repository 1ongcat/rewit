package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func TestCLI_ReplayPassiveRecord(t *testing.T) {
	ws := t.TempDir()
	var out, errBuf bytes.Buffer

	if err := run([]string{
		"replay", "record", "-C", ws,
		"-step", "step-1",
		"-tool", "edit_file",
		"-input", `{"path":"a.go"}`,
		"-output", "ok",
		"-exit", "0",
		"-json",
	}, &out, &errBuf); err != nil {
		t.Fatalf("passive replay record failed: %v (%s)", err, errBuf.String())
	}

	var rec replay.ToolIO
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil {
		t.Fatalf("decode tool_io json: %v", err)
	}
	if rec.StepID != "step-1" || rec.ToolName != "edit_file" || rec.Output != "ok" {
		t.Fatalf("unexpected recorded tool_io: %+v", rec)
	}

	store, err := replay.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	list := store.ListByStep("step-1")
	if len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("expected persisted tool_io for step-1, got %+v", list)
	}
}

func TestCLI_HookWorkflow(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer

	// Empty stdin should be a clean no-op.
	if err := runWithStdin([]string{"hook"}, strings.NewReader("   \n"), &out, &errBuf); err != nil {
		t.Fatalf("empty hook stdin failed: %v", err)
	}

	// SessionStart without toolCall -> records step only.
	sessionPayload, _ := json.Marshal(map[string]any{
		"cwd":            ws,
		"conversationId": "conv-1",
		"sessionId":      "sess-1",
		"hookEventName":  "SessionStart",
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(sessionPayload), &out, &errBuf); err != nil {
		t.Fatalf("SessionStart hook failed: %v (%s)", err, errBuf.String())
	}
	var res1 hookResult
	if err := json.Unmarshal(out.Bytes(), &res1); err != nil {
		t.Fatalf("decode hookResult 1: %v", err)
	}
	if res1.Step.Note != "SessionStart" || res1.Step.ConversationID != "conv-1" || res1.Step.SessionID != "sess-1" {
		t.Fatalf("unexpected step 1: %+v", res1.Step)
	}
	if res1.ToolIO != nil {
		t.Fatalf("expected nil ToolIO on SessionStart, got %+v", res1.ToolIO)
	}

	// PostToolUse with toolCall -> records step + tool_io linked to step ID.
	out.Reset()
	toolPayload, _ := json.Marshal(map[string]any{
		"workspacePaths": []string{ws},
		"conversationId": "conv-1",
		"sessionId":      "sess-1",
		"stepIdx":        19,
		"hookEventName":  "PostToolUse",
		"toolCall": map[string]any{
			"id":       "tc-42",
			"name":     "run_command",
			"input":    map[string]any{"CommandLine": "go test ./..."},
			"output":   "PASS",
			"exitCode": 0,
		},
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(toolPayload), &out, &errBuf); err != nil {
		t.Fatalf("PostToolUse hook failed: %v (%s)", err, errBuf.String())
	}
	var res2 hookResult
	if err := json.Unmarshal(out.Bytes(), &res2); err != nil {
		t.Fatalf("decode hookResult 2: %v", err)
	}
	if res2.Step.Note != "PostToolUse:run_command" || res2.Step.TraceID != "tc-42" {
		t.Fatalf("unexpected step 2: %+v", res2.Step)
	}
	if res2.Step.Seq != 2 || res2.Step.AgentStepIdx == nil || *res2.Step.AgentStepIdx != 19 {
		t.Fatalf("expected seq=2 and agent_step_idx=19 on step 2, got %+v", res2.Step)
	}
	if res2.ToolIO == nil || res2.ToolIO.StepID != res2.Step.ID || res2.ToolIO.ToolName != "run_command" || res2.ToolIO.Output != "PASS" {
		t.Fatalf("unexpected tool_io 2: %+v", res2.ToolIO)
	}

	// Verify stub replay can match the recorded tool_io from the hook.
	replayStore, err := replay.NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	entries := replayStore.ListByStep(res2.Step.ID)
	if len(entries) != 1 || entries[0].Input != `{"CommandLine":"go test ./..."}` {
		t.Fatalf("unexpected stored entries for %s: %+v", res2.Step.ID, entries)
	}

	// Verify hook step 2 reused step 1's snapshot because no files changed,
	// and step 3 creates a new delta snapshot when a file is modified.
	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Step.SnapshotID != res1.Step.SnapshotID {
		t.Fatalf("expected unchanged hook step 2 to reuse snapshot %s, got %s", res1.Step.SnapshotID, res2.Step.SnapshotID)
	}

	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	toolPayload3, _ := json.Marshal(map[string]any{
		"workspacePaths": []string{ws},
		"conversationId": "conv-1",
		"sessionId":      "sess-1",
		"hookEventName":  "PostToolUse",
		"toolCall": map[string]any{
			"id":     "tc-43",
			"name":   "edit_file",
			"input":  map[string]any{"path": "app.go"},
			"output": "ok",
		},
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(toolPayload3), &out, &errBuf); err != nil {
		t.Fatalf("PostToolUse hook 3 failed: %v (%s)", err, errBuf.String())
	}
	var res3 hookResult
	if err := json.Unmarshal(out.Bytes(), &res3); err != nil {
		t.Fatalf("decode hookResult 3: %v", err)
	}
	info3, err := snapStore.Get(res3.Step.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if info3.ParentID != res1.Step.SnapshotID || info3.ChangedCount != 1 {
		t.Fatalf("expected delta snapshot with parent=%s changed=1, got %+v", res1.Step.SnapshotID, info3)
	}
}

func TestCLI_HandoffWorkflow(t *testing.T) {
	ws := t.TempDir()
	goFile := filepath.Join(ws, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "v1"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}

	if err := os.WriteFile(goFile, []byte("package main\nfunc Hello() {}\nfunc World() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "v2"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}

	out.Reset()
	if err := run([]string{"handoff", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("handoff json failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), `"World"`) || !strings.Contains(out.String(), `"added"`) {
		t.Fatalf("expected added symbol World in handoff json:\n%s", out.String())
	}

	out.Reset()
	if err := run([]string{"handoff", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("handoff markdown failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "# Rewit State Handoff") || !strings.Contains(out.String(), "**World**") {
		t.Fatalf("expected markdown handoff output:\n%s", out.String())
	}
}

func TestCLI_CheckpointWorkflow(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "work.txt")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "wip-1"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	if err := os.WriteFile(f, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "wip-2"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}

	out.Reset()
	if err := run([]string{"checkpoint", "-C", ws, "-note", "post-commit", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("checkpoint failed: %v (%s)", err, errBuf.String())
	}
	var res checkpointResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode checkpoint json: %v", err)
	}
	if len(res.Pruned) != 2 || res.Snapshot == nil || res.Step == nil {
		t.Fatalf("unexpected checkpoint result: %+v", res)
	}

	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	list, err := snapStore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != res.Snapshot.ID {
		t.Fatalf("expected only baseline snapshot %s remaining, got %+v", res.Snapshot.ID, list)
	}
}

func TestCLI_TryWorkflow(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "out.txt")
	if err := os.WriteFile(f, []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "base"}, &out, &errBuf); err != nil {
		t.Fatalf("base step failed: %v", err)
	}

	out.Reset()
	if err := run([]string{
		"try", "-C", ws,
		"-case", "bad=echo no > out.txt && exit 2",
		"-case", "good=echo yes > out.txt",
		"-promote", "auto",
	}, &out, &errBuf); err != nil {
		t.Fatalf("rewit try failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "| good |") || !strings.Contains(out.String(), "try-good") {
		t.Fatalf("unexpected try output:\n%s", out.String())
	}

	got, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "yes" {
		t.Fatalf("expected out.txt=yes after promote, got %q", got)
	}
}

func TestCLI_PinnedLessonsAndCheckpoint(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "wip"}, &out, &errBuf); err != nil {
		t.Fatalf("step failed: %v", err)
	}

	out.Reset()
	if err := run([]string{
		"truth", "add", "-C", ws, "-pin", "-tags", "macos,apfs",
		"-summary", "never mix volumes on clonefile", "-json",
	}, &out, &errBuf); err != nil {
		t.Fatalf("truth add -pin failed: %v (%s)", err, errBuf.String())
	}
	var added struct {
		ID     string `json:"id"`
		Pinned bool   `json:"pinned"`
	}
	if err := json.Unmarshal(out.Bytes(), &added); err != nil {
		t.Fatalf("decode truth add json: %v", err)
	}
	if !added.Pinned || added.ID == "" {
		t.Fatalf("expected pinned claim, got %+v", added)
	}

	out.Reset()
	if err := run([]string{"checkpoint", "-C", ws, "-note", "post-commit", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("checkpoint failed: %v (%s)", err, errBuf.String())
	}
	var cpRes checkpointResult
	if err := json.Unmarshal(out.Bytes(), &cpRes); err != nil {
		t.Fatalf("decode checkpoint json: %v", err)
	}
	if cpRes.LessonsCount != 1 || cpRes.LessonsPath == "" {
		t.Fatalf("expected lessons_count=1 and lessons_path set, got %+v", cpRes)
	}

	out.Reset()
	if err := run([]string{"truth", "lessons", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("truth lessons failed: %v", err)
	}
	if !strings.Contains(out.String(), "never mix volumes on clonefile") {
		t.Fatalf("expected lesson in output, got:\n%s", out.String())
	}

	out.Reset()
	if err := run([]string{"truth", "unpin", "-C", ws, added.ID}, &out, &errBuf); err != nil {
		t.Fatalf("truth unpin failed: %v", err)
	}
	if _, err := os.Stat(cpRes.LessonsPath); !os.IsNotExist(err) {
		t.Fatalf("expected lessons.md removed after unpin, got: %v", err)
	}
}

func TestCLI_SummarizeWorkflow(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "main.go")
	if err := os.WriteFile(f, []byte("package main\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"checkpoint", "-C", ws, "-note", "post-commit"}, &out, &errBuf); err != nil {
		t.Fatalf("checkpoint failed: %v", err)
	}

	if err := os.WriteFile(f, []byte("package main\nfunc A() {}\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "add B"}, &out, &errBuf); err != nil {
		t.Fatalf("step failed: %v", err)
	}

	out.Reset()
	if err := run([]string{"summarize", "-C", ws, "-format", "commit"}, &out, &errBuf); err != nil {
		t.Fatalf("summarize commit failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "[modified] main.go") || !strings.Contains(out.String(), "added B") {
		t.Fatalf("unexpected commit summary:\n%s", out.String())
	}

	out.Reset()
	if err := run([]string{"summarize", "-C", ws, "-format", "pr", "-title", "feat: add B"}, &out, &errBuf); err != nil {
		t.Fatalf("summarize pr failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "## feat: add B") || !strings.Contains(out.String(), "`main.go` (modified)") {
		t.Fatalf("unexpected pr summary:\n%s", out.String())
	}
}

func TestCLI_ApplyWorkflow(t *testing.T) {
	ws := t.TempDir()
	baseFile := filepath.Join(ws, "base.txt")
	if err := os.WriteFile(baseFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "base"}, &out, &errBuf); err != nil {
		t.Fatalf("step base failed: %v", err)
	}
	baseID := strings.Split(strings.TrimSpace(out.String()), "\t")[0]

	out.Reset()
	if err := run([]string{"fork", "-C", ws, baseID, "exp"}, &out, &errBuf); err != nil {
		t.Fatalf("fork exp failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "exp.txt"), []byte("from-exp"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "exp work"}, &out, &errBuf); err != nil {
		t.Fatalf("step exp failed: %v", err)
	}

	// Rewind back to base on main, add a main-only file, then apply exp.
	out.Reset()
	if err := run([]string{"rewind", "-C", ws, baseID}, &out, &errBuf); err != nil {
		t.Fatalf("rewind failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.txt"), []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"apply", "-C", ws, "-json", "exp"}, &out, &errBuf); err != nil {
		t.Fatalf("apply exp failed: %v (%s)", err, errBuf.String())
	}
	var res applyResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode apply json: %v", err)
	}
	if len(res.Report.Applied) != 1 || res.Step == nil {
		t.Fatalf("unexpected apply result: %+v", res)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "exp.txt")); err != nil || string(got) != "from-exp" {
		t.Fatalf("expected exp.txt=from-exp, got %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "main.txt")); err != nil || string(got) != "main" {
		t.Fatalf("expected main.txt preserved, got %q (%v)", got, err)
	}
}

func TestCLI_LastGreenRewind(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "code.txt")
	if err := os.WriteFile(f, []byte("good-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "green step"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	s1ID := strings.Split(strings.TrimSpace(out.String()), "\t")[0]

	// Record a passing verification command against s1 -> auto-marks green.
	out.Reset()
	if err := run([]string{
		"replay", "record", "-C", ws, "-step", s1ID, "-tool", "shell",
		"-passive", "-input", "go test ./...", "-output", "ok", "-exit", "0",
	}, &out, &errBuf); err != nil {
		t.Fatalf("replay record failed: %v", err)
	}

	// Make a broken edit and record s2 (unverified).
	if err := os.WriteFile(f, []byte("broken-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-note", "broken edit"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}

	// Rewind using -last-green -> restores good-v1.
	out.Reset()
	if err := run([]string{"rewind", "-C", ws, "-last-green"}, &out, &errBuf); err != nil {
		t.Fatalf("rewind -last-green failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), s1ID) {
		t.Fatalf("expected rewind to %s, got:\n%s", s1ID, out.String())
	}
	got, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "good-v1" {
		t.Fatalf("expected code.txt=good-v1 after -last-green, got %q", got)
	}
}

func TestCLI_StatusAndLogCheckpointBoundary(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "work.txt")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "before-cp"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	if err := os.WriteFile(f, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"checkpoint", "-C", ws, "-note", "post-commit"}, &out, &errBuf); err != nil {
		t.Fatalf("checkpoint failed: %v", err)
	}
	if err := os.WriteFile(f, []byte("v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-green", "-note", "after-cp"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}

	// Default log should exclude pre-checkpoint node "before-cp".
	out.Reset()
	if err := run([]string{"log", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("log failed: %v", err)
	}
	if strings.Contains(out.String(), "before-cp") || !strings.Contains(out.String(), "after-cp") {
		t.Fatalf("expected log to start from checkpoint, got:\n%s", out.String())
	}

	// Status should report 1 step since checkpoint and 1 snapshot.
	out.Reset()
	if err := run([]string{"status", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("status failed: %v (%s)", err, errBuf.String())
	}
	var st statusResult
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("decode status json: %v", err)
	}
	if st.StepsSinceCheckpoint != 1 || st.LastGreenID == "" {
		t.Fatalf("unexpected status result: %+v", st)
	}
}

func TestCLI_DecisionsWorkflow(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "main.go")
	if err := os.WriteFile(f, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"checkpoint", "-C", ws, "-note", "post-commit"}, &out, &errBuf); err != nil {
		t.Fatalf("checkpoint failed: %v (%s)", err, errBuf.String())
	}

	if err := os.WriteFile(f, []byte("package main\n\nfunc main() { println(\"ok\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{
		"step", "-C", ws,
		"-note", "implement decision",
		"-intent", "preserve why decisions were made across sessions",
		"-constraints", "zero-CGO,64K-chunks",
		"-question", "How to record user decisions?",
		"-decision", "First-class Decision on StepNode",
		"-rejected", "note-only,claim-only",
		"-rationale", "Structured tree, handoff, and commit message",
		"-opinion", "architect|support|Attach Intent and Opinions to Decision|Survives rewind and handoff",
		"-opinion", `{"author":"reviewer","stance":"warn","suggestion":"Avoid polluting tool_io","reasoning":"Keep replay deterministic","adopted":true}`,
		"-decision-scope", "global",
		"-json",
	}, &out, &errBuf); err != nil {
		t.Fatalf("step with decision failed: %v (%s)", err, errBuf.String())
	}
	var stepNode dag.StepNode
	if err := json.Unmarshal(out.Bytes(), &stepNode); err != nil {
		t.Fatalf("decode step json: %v", err)
	}
	if stepNode.Decision == nil || stepNode.Decision.Choice != "First-class Decision on StepNode" || stepNode.Decision.Scope != dag.DecisionScopeGlobal {
		t.Fatalf("unexpected step decision: %+v", stepNode.Decision)
	}
	if stepNode.Decision.Intent != "preserve why decisions were made across sessions" || len(stepNode.Decision.Opinions) != 2 {
		t.Fatalf("unexpected intent/opinions: %+v", stepNode.Decision)
	}

	// log -decisions should list the recorded decision.
	out.Reset()
	if err := run([]string{"log", "-C", ws, "-decisions"}, &out, &errBuf); err != nil {
		t.Fatalf("log -decisions failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "[global]") || !strings.Contains(out.String(), "First-class Decision on StepNode") || !strings.Contains(out.String(), "opinions=2") {
		t.Fatalf("unexpected log -decisions output:\n%s", out.String())
	}

	// summarize -format commit should render Decisions: section for prepare-commit-msg.
	out.Reset()
	if err := run([]string{"summarize", "-C", ws, "-format", "commit"}, &out, &errBuf); err != nil {
		t.Fatalf("summarize failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Decisions:") || !strings.Contains(out.String(), "note-only, claim-only") {
		t.Fatalf("unexpected summarize commit output:\n%s", out.String())
	}

	// handoff should render User Decisions section including Intent and Opinions.
	out.Reset()
	if err := run([]string{"handoff", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("handoff failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "## User Decisions") ||
		!strings.Contains(out.String(), "First-class Decision on StepNode") ||
		!strings.Contains(out.String(), "Intent: preserve why decisions were made across sessions") ||
		!strings.Contains(out.String(), "Opinion [architect (support)]") {
		t.Fatalf("unexpected handoff output:\n%s", out.String())
	}
}

func TestCLI_TruthEvidenceAndTrace(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "api.go")
	if err := os.WriteFile(f, []byte("package api\nconst V = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-trace", "pcp:sess-1#1", "-note", "v1"}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 failed: %v (%s)", err, errBuf.String())
	}

	out.Reset()
	if err := run([]string{"truth", "add", "-C", ws, "-evidence", "api.go", "-summary", "V is 1", "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("truth add failed: %v (%s)", err, errBuf.String())
	}
	var added truth.Claim
	if err := json.Unmarshal(out.Bytes(), &added); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	if len(added.Evidence) != 1 || added.Evidence[0].Path != "api.go" || added.Evidence[0].SHA256 == "" {
		t.Fatalf("unexpected evidence on claim: %+v", added.Evidence)
	}

	// Modify api.go and take step 2 on the same branch.
	if err := os.WriteFile(f, []byte("package api\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-trace", "pcp:sess-1#2", "-note", "v2"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 failed: %v (%s)", err, errBuf.String())
	}

	out.Reset()
	if err := run([]string{"truth", "reconcile", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("truth reconcile failed: %v (%s)", err, errBuf.String())
	}
	var recRep truth.ReconcileReport
	if err := json.Unmarshal(out.Bytes(), &recRep); err != nil {
		t.Fatalf("decode reconcile: %v", err)
	}
	if recRep.Stale != 1 || len(recRep.DriftedPaths[added.ID]) != 1 || recRep.DriftedPaths[added.ID][0] != "api.go" {
		t.Fatalf("expected api.go drift stale claim, got: %+v", recRep)
	}

	// Test rewit trace against synthetic agy-pcp telemetry JSONL.
	telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	telData := strings.Join([]string{
		`{"timestamp":"2026-12-11T10:00:00Z","session_id":"sess-1","turn":1,"model":"gemini-4-neon-medium","cache_hit_ratio":0.5,"stability_ratio":0.95,"usage":{"prompt_token_count":1000,"cached_content_token_count":500,"candidates_token_count":100,"thoughts_token_count":20,"total_token_count":1120}}`,
		`{"timestamp":"2026-12-11T10:01:00Z","session_id":"sess-1","turn":2,"model":"gemini-4-neon-medium","cache_hit_ratio":0.9,"stability_ratio":0.99,"divergence_cause":"prefix_drift","usage":{"prompt_token_count":2000,"cached_content_token_count":1800,"candidates_token_count":200,"thoughts_token_count":50,"total_token_count":2250}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(telPath, []byte(telData), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"trace", "-C", ws, "-log", telPath}, &out, &errBuf); err != nil {
		t.Fatalf("trace failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "turns=2") || !strings.Contains(out.String(), "prefix_drift=1") {
		t.Fatalf("unexpected trace output:\n%s", out.String())
	}
}

func TestCLI_InitDoctorAndSessionStartInject(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"init", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("init failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "mcpServers") {
		t.Fatalf("expected MCP snippet in init output:\n%s", out.String())
	}

	out.Reset()
	if err := run([]string{"doctor", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("doctor failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "apfs_clonefile") || !strings.Contains(out.String(), "git_hooks") {
		t.Fatalf("unexpected doctor output:\n%s", out.String())
	}

	// Add a decision and a pinned lesson so SessionStart has rich context to inject.
	out.Reset()
	if err := run([]string{"step", "-C", ws, "-green", "-decision", "Use pure Go", "-decision-scope", "global", "-note", "arch"}, &out, &errBuf); err != nil {
		t.Fatalf("step failed: %v (%s)", err, errBuf.String())
	}
	out.Reset()
	if err := run([]string{"truth", "add", "-C", ws, "-pin", "-tags", "apfs", "-summary", "Same volume required"}, &out, &errBuf); err != nil {
		t.Fatalf("truth add failed: %v (%s)", err, errBuf.String())
	}

	// Simulate Antigravity SessionStart hook with -inject-context.
	payload := fmt.Sprintf(`{"cwd":%q,"conversationId":"conv-1","hookEventName":"SessionStart"}`, ws)
	out.Reset()
	if err := runWithStdin([]string{"hook", "-inject-context"}, strings.NewReader(payload), &out, &errBuf); err != nil {
		t.Fatalf("hook SessionStart failed: %v (%s)", err, errBuf.String())
	}
	var hookOut struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(out.Bytes(), &hookOut); err != nil {
		t.Fatalf("decode hook injectSteps json: %v (raw=%s)", err, out.String())
	}
	if len(hookOut.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got %+v", hookOut)
	}
	msg := hookOut.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "step=#3") || !strings.Contains(msg, "(#2)") {
		t.Fatalf("expected step=#3 and last_green (#2) in SessionStart context:\n%s", msg)
	}
	if !strings.Contains(msg, "Use pure Go") || !strings.Contains(msg, "Same volume required") {
		t.Fatalf("expected decision and pinned lesson in SessionStart context:\n%s", msg)
	}

	// Simulate PostToolUse hook with -inject-context and stepIdx -> should emit {}.
	postPayload := fmt.Sprintf(`{"cwd":%q,"conversationId":"conv-1","stepIdx":7,"hookEventName":"PostToolUse","toolCall":{"id":"t1","name":"edit_file"}}`, ws)
	out.Reset()
	if err := runWithStdin([]string{"hook", "-inject-context"}, strings.NewReader(postPayload), &out, &errBuf); err != nil {
		t.Fatalf("hook PostToolUse failed: %v (%s)", err, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected {} for PostToolUse inject-context, got %q", out.String())
	}

	// Verify status and timeline show #seq and agent_step.
	out.Reset()
	if err := run([]string{"status", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("status failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "step=#4") || !strings.Contains(out.String(), "agent_step=7") {
		t.Fatalf("expected step=#4 and agent_step=7 in status output:\n%s", out.String())
	}
	out.Reset()
	if err := run([]string{"log", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("log failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "#4") || !strings.Contains(out.String(), "agent_step=7") {
		t.Fatalf("expected #4 and agent_step=7 in log output:\n%s", out.String())
	}
}

func TestCLISearch(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := run([]string{"step", "-C", ws, "-note", "implement fuzzy semantic search engine", "-decision", "Pure Go RRF hybrid search"}, &out, &errBuf); err != nil {
		t.Fatalf("step failed: %v (%s)", err, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"truth", "add", "-C", ws, "-summary", "模糊語意檢索預設過濾過期記憶", "-pin"}, &out, &errBuf); err != nil {
		t.Fatalf("truth add failed: %v (%s)", err, errBuf.String())
	}

	// Text output with typo query
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"search", "-C", ws, "fuzxy", "sematic"}, &out, &errBuf); err != nil {
		t.Fatalf("search text failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "implement fuzzy semantic search engine") {
		t.Fatalf("expected step match in text output:\n%s", out.String())
	}

	// JSON output with CJK query
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"search", "-C", ws, "-json", "-kind", "lesson", "模糊語意"}, &out, &errBuf); err != nil {
		t.Fatalf("search json failed: %v (%s)", err, errBuf.String())
	}
	var payload struct {
		Hits []struct {
			Kind  string `json:"kind"`
			Title string `json:"title"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("decode search json: %v (raw=%s)", err, out.String())
	}
	if len(payload.Hits) == 0 || payload.Hits[0].Kind != "lesson" {
		t.Fatalf("expected lesson hit in JSON output, got %+v", payload)
	}
}

func TestCLIHookMCPTimeline(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// 1. geminy/term_exec via call_mcp_tool
	geminyPayload, _ := json.Marshal(map[string]any{
		"cwd":           ws,
		"hookEventName": "PostToolUse",
		"toolCall": map[string]any{
			"id":   "mcp-1",
			"name": "call_mcp_tool",
			"args": map[string]any{
				"ServerName": "geminy",
				"ToolName":   "term_exec",
				"Arguments":  map[string]any{"session": "dev", "command": "cargo test"},
			},
			"output": map[string]any{
				"content": []map[string]any{
					{
						"type": "text",
						"text": `{"session_id":"dev","cwd":"/tmp/ws","exit_code":0,"mem_ref":"mem:abc123","output":"all tests passed"}`,
					},
				},
			},
		},
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(geminyPayload), &out, &errBuf); err != nil {
		t.Fatalf("geminy hook failed: %v (%s)", err, errBuf.String())
	}
	var res1 hookResult
	if err := json.Unmarshal(out.Bytes(), &res1); err != nil {
		t.Fatalf("decode geminy hookResult: %v", err)
	}
	if res1.Step.Note != "PostToolUse:geminy/term_exec" {
		t.Fatalf("unexpected geminy note: %q", res1.Step.Note)
	}
	if res1.ToolIO == nil || res1.ToolIO.ToolName != "geminy/term_exec" {
		t.Fatalf("unexpected geminy tool_io: %+v", res1.ToolIO)
	}
	if !strings.Contains(res1.ToolIO.Output, "mem:abc123") || !strings.Contains(res1.ToolIO.Output, "dev") {
		t.Fatalf("expected distilled geminy output, got: %s", res1.ToolIO.Output)
	}

	// 2. vtxse/vtx_search via call_mcp_tool
	out.Reset()
	errBuf.Reset()
	vtxsePayload, _ := json.Marshal(map[string]any{
		"cwd":           ws,
		"hookEventName": "PostToolUse",
		"toolCall": map[string]any{
			"id":   "mcp-2",
			"name": "call_mcp_tool",
			"args": map[string]any{
				"ServerName": "vtxse",
				"ToolName":   "vtx_search",
				"Arguments":  map[string]any{"query": "apfs clonefile"},
			},
			"output": map[string]any{
				"query": "apfs clonefile",
				"count": 2,
				"results": []map[string]any{
					{"url": "https://example.com/1", "title": "One"},
					{"url": "https://example.com/2", "title": "Two"},
				},
			},
		},
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(vtxsePayload), &out, &errBuf); err != nil {
		t.Fatalf("vtxse hook failed: %v (%s)", err, errBuf.String())
	}
	var res2 hookResult
	if err := json.Unmarshal(out.Bytes(), &res2); err != nil {
		t.Fatalf("decode vtxse hookResult: %v", err)
	}
	if res2.Step.Note != "PostToolUse:vtxse/vtx_search" {
		t.Fatalf("unexpected vtxse note: %q", res2.Step.Note)
	}
	if res2.Step.SnapshotID != res1.Step.SnapshotID {
		t.Fatalf("expected unchanged snapshot reuse: %s vs %s", res1.Step.SnapshotID, res2.Step.SnapshotID)
	}
	if res2.ToolIO == nil || !strings.Contains(res2.ToolIO.Output, "https://example.com/1") {
		t.Fatalf("expected top_urls in vtxse output, got: %+v", res2.ToolIO)
	}

	// 3. vtxpack/vtx_inspect with image blob omitted
	out.Reset()
	errBuf.Reset()
	hugeBase64 := strings.Repeat("A", 8192)
	vtxpackPayload, _ := json.Marshal(map[string]any{
		"cwd":           ws,
		"hookEventName": "PostToolUse",
		"toolCall": map[string]any{
			"id":   "mcp-3",
			"name": "call_mcp_tool",
			"args": map[string]any{
				"ServerName": "vtxpack",
				"ToolName":   "vtx_inspect",
				"Arguments":  map[string]any{"url": "http://127.0.0.1:3000"},
			},
			"output": map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": `{"url":"http://127.0.0.1:3000","sha256":"deadbeef","report_path":"/tmp/r.png","data":"` + hugeBase64 + `"}`},
					{"type": "image", "data": hugeBase64, "mimeType": "image/png"},
				},
			},
		},
	})
	if err := runWithStdin([]string{"hook", "-json"}, bytes.NewReader(vtxpackPayload), &out, &errBuf); err != nil {
		t.Fatalf("vtxpack hook failed: %v (%s)", err, errBuf.String())
	}
	var res3 hookResult
	if err := json.Unmarshal(out.Bytes(), &res3); err != nil {
		t.Fatalf("decode vtxpack hookResult: %v", err)
	}
	if res3.Step.Note != "PostToolUse:vtxpack/vtx_inspect" {
		t.Fatalf("unexpected vtxpack note: %q", res3.Step.Note)
	}
	if res3.ToolIO == nil || !strings.Contains(res3.ToolIO.Output, "deadbeef") || !strings.Contains(res3.ToolIO.Output, `"images_omitted":1`) {
		t.Fatalf("expected distilled vtxpack fingerprint with images_omitted, got: %+v", res3.ToolIO)
	}
	if strings.Contains(res3.ToolIO.Output, strings.Repeat("A", 100)) {
		t.Fatalf("expected base64 blob to be stripped from vtxpack output")
	}
}
