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
	if len(r2.Result.Tools) != 13 {
		t.Fatalf("expected 13 MCP tools, got %d", len(r2.Result.Tools))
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
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rewit_step","arguments":{"note":"s1"}}}`,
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
