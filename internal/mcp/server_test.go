package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServer_InitializeListAndToolsCall(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.go"), []byte("package main\nfunc Hi() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"mcp-step"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_tree","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"missing_tool","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	// 1. initialize
	var r1 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil {
		t.Fatal(err)
	}
	res1 := r1["result"].(map[string]any)
	if res1["protocolVersion"] != protocolVersion {
		t.Fatalf("unexpected protocolVersion: %v", res1["protocolVersion"])
	}

	// 2. tools/list
	var r2 struct {
		Result struct {
			Tools []toolDef `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil {
		t.Fatal(err)
	}
	if len(r2.Result.Tools) != 19 {
		t.Fatalf("expected 19 MCP tools, got %d", len(r2.Result.Tools))
	}

	// 3. rewit_step
	var r3 struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &r3); err != nil {
		t.Fatal(err)
	}
	if r3.Result.IsError || !strings.Contains(r3.Result.Content[0].Text, `"mcp-step"`) {
		t.Fatalf("unexpected rewit_step result: %+v", r3.Result)
	}

	// 4. rewit_tree
	var r4 struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &r4); err != nil {
		t.Fatal(err)
	}
	if r4.Result.IsError || !strings.Contains(r4.Result.Content[0].Text, "*HEAD") {
		t.Fatalf("unexpected rewit_tree result: %+v", r4.Result)
	}

	// 5. unknown tool -> IsError = true
	var r5 struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[4]), &r5); err != nil {
		t.Fatal(err)
	}
	if !r5.Result.IsError {
		t.Fatalf("expected IsError=true for unknown tool, got %+v", r5.Result)
	}
}

func TestServer_PinnedLessonsAndCheckpoint(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"s1","trace_id":"pcp:s-mcp#1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_truth_add","arguments":{"summary":"keep seatbelts optional","pin":true,"tags":["sandbox"]}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_checkpoint","arguments":{"note":"post-commit"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_truth_lessons","arguments":{"format":"markdown"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d:\n%s", len(lines), out.String())
	}

	var cpResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &cpResp); err != nil {
		t.Fatal(err)
	}
	if cpResp.Result.IsError || !strings.Contains(cpResp.Result.Content[0].Text, `"lessons_count": 1`) {
		t.Fatalf("expected lessons_count=1 in checkpoint result, got: %+v", cpResp.Result)
	}

	var lessonsResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &lessonsResp); err != nil {
		t.Fatal(err)
	}
	if lessonsResp.Result.IsError || !strings.Contains(lessonsResp.Result.Content[0].Text, "keep seatbelts optional") {
		t.Fatalf("expected pinned lesson in markdown output, got: %+v", lessonsResp.Result)
	}
}

func TestServer_Summarize(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "work.go")
	if err := os.WriteFile(f, []byte("package main\nfunc One() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	var out bytes.Buffer
	reqs1 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_checkpoint","arguments":{"note":"post-commit"}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs1), &out); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("package main\nfunc One() {}\nfunc Two() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	reqs2 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"add Two"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_summarize","arguments":{"format":"commit"}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs2), &out); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), out.String())
	}
	var sumResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &sumResp); err != nil {
		t.Fatal(err)
	}
	if sumResp.Result.IsError || !strings.Contains(sumResp.Result.Content[0].Text, "[modified] work.go") {
		t.Fatalf("unexpected summarize result: %+v", sumResp.Result)
	}
}

func TestServer_Apply(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	var out bytes.Buffer
	reqs1 := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"base"}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs1), &out); err != nil {
		t.Fatal(err)
	}
	var stepResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &stepResp); err != nil {
		t.Fatal(err)
	}
	var stepNode struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(stepResp.Result.Content[0].Text), &stepNode); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	reqs2 := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_fork","arguments":{"from":"` + stepNode.ID + `","branch":"exp"}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs2), &out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("from-exp"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	reqs3 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_step","arguments":{"branch":"exp","note":"exp-b"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_rewind","arguments":{"target":"` + stepNode.ID + `"}}}` + "\n",
	}, "\n")
	if err := srv.Serve(context.Background(), strings.NewReader(reqs3), &out); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	reqs4 := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"rewit_apply","arguments":{"target":"exp"}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs4), &out); err != nil {
		t.Fatal(err)
	}
	var applyResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &applyResp); err != nil {
		t.Fatal(err)
	}
	if applyResp.Result.IsError || !strings.Contains(applyResp.Result.Content[0].Text, `"b.txt"`) {
		t.Fatalf("unexpected rewit_apply result: %+v", applyResp.Result)
	}
}

func TestServer_LastGreenRewind(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "app.txt")
	if err := os.WriteFile(f, []byte("green"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	var out bytes.Buffer
	reqs1 := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"green-base","green":true}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs1), &out); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	reqs2 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"bad"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_rewind","arguments":{"last_green":true}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs2), &out); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "green" {
		t.Fatalf("expected app.txt=green after last_green rewind, got %q", got)
	}
}

func TestServer_Status(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	var out bytes.Buffer
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_checkpoint","arguments":{"note":"post-commit"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"s1","green":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_status","arguments":{}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(lines))
	}
	var stResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &stResp); err != nil {
		t.Fatal(err)
	}
	if stResp.Result.IsError || !strings.Contains(stResp.Result.Content[0].Text, `"steps_since_checkpoint": 1`) {
		t.Fatalf("unexpected rewit_status result: %+v", stResp.Result)
	}
}

func TestServer_DecisionsEndToEnd(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "a.txt")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	var out bytes.Buffer
	reqs1 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_checkpoint","arguments":{"note":"post-commit"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"choose-arch","decision":{"question":"storage","choice":"JSONL oplog","rejected":["sqlite"],"rationale":"zero CGO","scope":"global"}}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs1), &out); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	reqs2 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"tweak","decision":"Keep API backwards compatible"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_handoff","arguments":{"format":"markdown"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"rewit_summarize","arguments":{"format":"commit"}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs2), &out); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(lines))
	}

	var handoffResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &handoffResp); err != nil {
		t.Fatal(err)
	}
	if handoffResp.Result.IsError ||
		!strings.Contains(handoffResp.Result.Content[0].Text, "JSONL oplog") ||
		!strings.Contains(handoffResp.Result.Content[0].Text, "Keep API backwards compatible") {
		t.Fatalf("unexpected rewit_handoff output: %+v", handoffResp.Result)
	}

	var sumResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &sumResp); err != nil {
		t.Fatal(err)
	}
	if sumResp.Result.IsError ||
		!strings.Contains(sumResp.Result.Content[0].Text, "Decisions:") ||
		!strings.Contains(sumResp.Result.Content[0].Text, "JSONL oplog") {
		t.Fatalf("unexpected rewit_summarize output: %+v", sumResp.Result)
	}
}

func TestServer_TruthEvidenceAndTrace(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "svc.go")
	if err := os.WriteFile(f, []byte("package svc\nconst OK = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &Server{WorkspaceRoot: ws, Version: "test"}
	var out bytes.Buffer
	reqs1 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"s1","trace_id":"pcp:s-mcp#1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_truth_add","arguments":{"summary":"OK is true","evidence":["svc.go"]}}}`,
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs1), &out); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("package svc\nconst OK = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	if err := os.WriteFile(telPath, []byte(`{"timestamp":"2026-12-11T10:00:00Z","session_id":"s-mcp","turn":1,"model":"gemini-4-neon-medium","cache_hit_ratio":0.8,"stability_ratio":0.99,"usage":{"prompt_token_count":1000,"cached_content_token_count":800,"candidates_token_count":100,"thoughts_token_count":10,"total_token_count":1110}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	traceReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "rewit_trace",
			"arguments": map[string]any{
				"log_path": telPath,
			},
		},
	})
	reqs2 := strings.Join([]string{
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"s2"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_truth_reconcile","arguments":{}}}`,
		string(traceReq),
	}, "\n") + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(reqs2), &out); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(lines))
	}

	var recResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &recResp); err != nil {
		t.Fatal(err)
	}
	if recResp.Result.IsError || !strings.Contains(recResp.Result.Content[0].Text, `"svc.go"`) {
		t.Fatalf("unexpected rewit_truth_reconcile output: %+v", recResp.Result)
	}

	var traceResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &traceResp); err != nil {
		t.Fatal(err)
	}
	if traceResp.Result.IsError || !strings.Contains(traceResp.Result.Content[0].Text, `"turns": 1`) {
		t.Fatalf("unexpected rewit_trace output: %+v", traceResp.Result)
	}
}

func TestServer_Search(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"add APFS snapshot restore","decision":{"choice":"Use pure Go without CGO","rationale":"Zero external runtime"}}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rewit_truth_add","arguments":{"summary":"不要覆寫頂層 .git 目錄","pin":true,"tags":["safety"]}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rewit_search","arguments":{"query":"快照還原","limit":5}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rewit_search","arguments":{"query":"pure Go","kinds":["decision"]}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d:\n%s", len(lines), out.String())
	}

	var searchResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &searchResp); err != nil {
		t.Fatal(err)
	}
	if searchResp.Result.IsError || !strings.Contains(searchResp.Result.Content[0].Text, "APFS snapshot restore") {
		t.Fatalf("unexpected rewit_search cross-lingual output: %+v", searchResp.Result)
	}

	var decResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &decResp); err != nil {
		t.Fatal(err)
	}
	if decResp.Result.IsError || !strings.Contains(decResp.Result.Content[0].Text, "Use pure Go without CGO") {
		t.Fatalf("unexpected rewit_search decision output: %+v", decResp.Result)
	}
}

func TestServer_BlackboxTraceAndSessionDiff(t *testing.T) {
	ws := t.TempDir()
	sessA := filepath.Join(ws, "a.jsonl")
	sessB := filepath.Join(ws, "b.jsonl")

	dataA := strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"check"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/a.go"}}]}`,
	}, "\n") + "\n"
	dataB := strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T11:00:00Z","content":"check"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:01Z","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/a.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:02Z","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/a.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:03Z","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/a.go"}}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(sessA, []byte(dataA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessB, []byte(dataB), 0o644); err != nil {
		t.Fatal(err)
	}

	req1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "rewit_trace",
			"arguments": map[string]any{
				"transcript_path": sessB,
				"diagnose":        true,
			},
		},
	})
	req2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "rewit_session_diff",
			"arguments": map[string]any{
				"session_a": sessA,
				"session_b": sessB,
			},
		},
	})
	reqs := string(req1) + "\n" + string(req2) + "\n"

	var out bytes.Buffer
	srv := &Server{WorkspaceRoot: ws, Version: "main@test"}
	if err := srv.Serve(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), out.String())
	}

	var traceResp, diffResp struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &traceResp); err != nil {
		t.Fatal(err)
	}
	if traceResp.Result.IsError || !strings.Contains(traceResp.Result.Content[0].Text, "loop_thrashing") {
		t.Fatalf("unexpected rewit_trace blackbox output: %+v", traceResp.Result)
	}
	if err := json.Unmarshal([]byte(lines[1]), &diffResp); err != nil {
		t.Fatal(err)
	}
	if diffResp.Result.IsError || !strings.Contains(diffResp.Result.Content[0].Text, `"kind": "tool_name"`) {
		t.Fatalf("unexpected rewit_session_diff output: %+v", diffResp.Result)
	}
}
