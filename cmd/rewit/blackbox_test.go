package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIBlackboxTraceAndSessionDiff(t *testing.T) {
	dir := t.TempDir()
	sessionA := filepath.Join(dir, "session_a.jsonl")
	sessionB := filepath.Join(dir, "session_b.jsonl")
	geminyB := filepath.Join(dir, "geminy_b.jsonl")
	agentDataOut := filepath.Join(dir, "agent_data.json")

	linesA := strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"run build"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","model":"gemini-4","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/main.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:02Z","model":"gemini-4","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`,
	}, "\n") + "\n"
	linesB := strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T11:00:00Z","content":"run build"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:01Z","model":"gemini-4","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/main.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:02Z","model":"gemini-4","input_tokens":4000,"cache_read_tokens":500,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/main.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:03Z","model":"gemini-4","input_tokens":4000,"cache_read_tokens":500,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/main.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:04Z","model":"gemini-4","input_tokens":4000,"cache_read_tokens":500,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/main.go"}}]}`,
	}, "\n") + "\n"
	gemLines := `{"type":"cmd_done","timestamp":"2026-12-28T11:00:05Z","command":"go test","cwd":"/repo","exit_code":1,"duration_ms":250}` + "\n"

	if err := os.WriteFile(sessionA, []byte(linesA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionB, []byte(linesB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(geminyB, []byte(gemLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. rewit trace -transcript -geminy -diagnose -export-agent-data -json (pure read-only, no .rewit created)
	var out, errBuf bytes.Buffer
	if err := run([]string{"trace", "-C", dir, "-transcript", sessionB, "-geminy", geminyB, "-diagnose", "-export-agent-data", agentDataOut, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("trace blackbox failed: %v (%s)", err, errBuf.String())
	}
	if _, err := os.Stat(filepath.Join(dir, ".rewit")); err == nil {
		t.Fatal("expected blackbox trace to stay strictly read-only without creating .rewit")
	}
	if _, err := os.Stat(agentDataOut); err != nil {
		t.Fatalf("expected exported agent_data.json: %v", err)
	}
	if !strings.Contains(out.String(), `"loop_thrashing"`) || !strings.Contains(out.String(), `"cache_cliff"`) {
		t.Fatalf("expected loop_thrashing and cache_cliff in trace json:\n%s", out.String())
	}

	// 2. rewit diff -session (text + json)
	out.Reset()
	errBuf.Reset()
	if err := run([]string{"diff", "-session", "-geminy-b", geminyB, sessionA, sessionB}, &out, &errBuf); err != nil {
		t.Fatalf("diff -session text failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "first trajectory divergence [tool_name] at call #2") {
		t.Fatalf("unexpected diff -session text:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"diff", "-session", "-json", sessionA, sessionB}, &out, &errBuf); err != nil {
		t.Fatalf("diff -session json failed: %v (%s)", err, errBuf.String())
	}
	var diffPayload struct {
		FirstDivergence *struct {
			Kind  string `json:"kind"`
			Index int    `json:"index"`
		} `json:"first_divergence"`
		Trajectory struct {
			ExactMatch float64 `json:"trajectory_exact_match"`
		} `json:"trajectory"`
	}
	if err := json.Unmarshal(out.Bytes(), &diffPayload); err != nil {
		t.Fatalf("decode diff -session json: %v", err)
	}
	if diffPayload.FirstDivergence == nil || diffPayload.FirstDivergence.Kind != "tool_name" || diffPayload.FirstDivergence.Index != 1 {
		t.Fatalf("unexpected diff -session json payload: %+v", diffPayload)
	}
}
