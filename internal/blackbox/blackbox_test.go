package blackbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rewit/internal/dag"
	"rewit/internal/telemetry"
)

func writeTempJSONL(t *testing.T, name string, lines []string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func TestIngestAntigravityAndMalformedTolerance(t *testing.T) {
	p := writeTempJSONL(t, "ag.jsonl", []string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"fix bug"}`,
		`{truncated malformed json line`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","model":"gemini-4","input_tokens":1000,"cache_read_tokens":9000,"output_tokens":200,"tool_calls":[{"name":"read_file","args":{"Path":"\"/tmp/a.go\""}}]}`,
		`{"source":"MODEL","type":"GENERIC","created_at":"2026-12-28T10:00:02Z","content":"Command exited with code 0\nok"}`,
	})

	tr, err := LoadTranscript(p)
	if err != nil {
		t.Fatalf("LoadTranscript: %v", err)
	}
	if tr.DetectedFormat != FormatAntigravity {
		t.Fatalf("expected format %q, got %q", FormatAntigravity, tr.DetectedFormat)
	}
	if len(tr.Warnings) != 1 {
		t.Fatalf("expected 1 warning for malformed line, got %d: %v", len(tr.Warnings), tr.Warnings)
	}

	var foundTool bool
	for _, ev := range tr.Events {
		if ev.Kind == KindToolCall {
			foundTool = true
			if ev.ToolName != "read_file" {
				t.Fatalf("expected tool read_file, got %q", ev.ToolName)
			}
			// Verify double-quoted Antigravity scalar unwrapping.
			if got := ev.ToolInput["Path"]; got != "/tmp/a.go" {
				t.Fatalf("expected unwrapped Path /tmp/a.go, got %#v", got)
			}
			if ev.InputHash == "" {
				t.Fatal("expected non-empty InputHash")
			}
		}
	}
	if !foundTool {
		t.Fatal("expected tool_call event in Antigravity transcript")
	}
}

func TestIngestGrokAutoDetect(t *testing.T) {
	grokPath := writeTempJSONL(t, "grok.jsonl", []string{
		`{"timestamp":"2026-12-28T11:00:00Z","role":"user","content":"run tests"}`,
		`{"timestamp":"2026-12-28T11:00:02Z","model":"grok-4","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"run_command","arguments":"{\"cmd\":\"just check\"}"}}]}}],"usage":{"prompt_tokens":2000,"completion_tokens":150,"total_tokens":2150,"prompt_tokens_details":{"cached_tokens":1500}}}`,
		`{"timestamp":"2026-12-28T11:00:05Z","role":"tool","tool_call_id":"call_1","content":"PASS","exit_code":0}`,
	})

	gr, err := LoadTranscript(grokPath)
	if err != nil {
		t.Fatalf("LoadTranscript grok: %v", err)
	}
	if gr.DetectedFormat != FormatGrok {
		t.Fatalf("expected grok, got %q", gr.DetectedFormat)
	}
	if len(gr.Events) != 4 {
		t.Fatalf("expected 4 grok events (turn, usage, tool_call, tool_result), got %d", len(gr.Events))
	}
}

func TestMergeAndDiagnoseAllFourAnomalies(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	transcriptPath := writeTempJSONL(t, "session.jsonl", []string{
		// Turn 1: normal baseline (5000 tokens, 90% cache hit)
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"turn 1"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","model":"gemini-4","input_tokens":500,"cache_read_tokens":4500,"output_tokens":100,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`,
		`{"source":"MODEL","type":"GENERIC","created_at":"2026-12-28T10:00:02Z","content":"Command exited with code 1\nFAIL"}`,
		// Turn 2: identical repeat #2 + cache cliff (90% -> 20%) + fail #2
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:10Z","content":"turn 2"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:11Z","model":"gemini-4","input_tokens":4000,"cache_read_tokens":1000,"output_tokens":100,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`,
		`{"source":"MODEL","type":"GENERIC","created_at":"2026-12-28T10:00:12Z","content":"Command exited with code 1\nFAIL"}`,
		// Turn 3: identical repeat #3 (loop_thrashing) + fail #3 (failed_chain)
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:20Z","content":"turn 3"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:21Z","model":"gemini-4","input_tokens":4000,"cache_read_tokens":1000,"output_tokens":100,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`,
		`{"source":"MODEL","type":"GENERIC","created_at":"2026-12-28T10:00:22Z","content":"Command exited with code 2\nFAIL huge output ` + strings.Repeat("x", 5000) + `"}`,
		// Turn 4: token spike (25000 tokens vs ~5100 median -> ~4.9x)
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:30Z","content":"turn 4"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:31Z","model":"gemini-4","input_tokens":20000,"cache_read_tokens":4000,"output_tokens":1000}`,
	})

	geminyPath := writeTempJSONL(t, "geminy.jsonl", []string{
		`{"type":"cmd_done","timestamp":"2026-12-28T10:00:03Z","command":"go test ./...","cwd":"/Volumes/XG6/rewit","exit_code":1,"duration_ms":420}`,
		`not json`,
	})

	steps := []dag.StepNode{
		{ID: "step_anchor_1", Branch: "main", Note: "before test loop", CreatedAt: t0.Add(-1 * time.Second)},
		{ID: "step_outside", Branch: "main", Note: "old step", CreatedAt: t0.Add(-2 * time.Hour)},
	}
	pcpRecs := []telemetry.Record{
		{
			Timestamp:       t0.Add(11 * time.Second),
			Model:           "gemini-4",
			Turn:            2,
			CacheHitRatio:   0.20,
			DivergenceCause: "system_prompt_changed",
			Usage:           telemetry.Usage{PromptTokens: 5000, CachedTokens: 1000, TotalTokens: 5100},
		},
	}

	tl, err := BuildTimeline(MergeOptions{
		TranscriptPath:   transcriptPath,
		GeminyPath:       geminyPath,
		Steps:            steps,
		TelemetryRecords: pcpRecs,
	})
	if err != nil {
		t.Fatalf("BuildTimeline: %v", err)
	}
	if len(tl.Sources) != 4 {
		t.Fatalf("expected all 4 sources merged, got %v", tl.Sources)
	}

	tl.Anomalies = Diagnose(tl, DefaultDiagnoseOptions())
	found := make(map[string]Anomaly)
	for _, a := range tl.Anomalies {
		found[a.Kind] = a
	}

	for _, want := range []string{AnomalyLoopThrashing, AnomalyCacheCliff, AnomalyTokenSpike, AnomalyFailedChain} {
		if _, ok := found[want]; !ok {
			t.Errorf("expected anomaly %q to be detected; got anomalies=%+v", want, tl.Anomalies)
		}
	}
	if fc, ok := found[AnomalyFailedChain]; ok && fc.NearestStepID != "step_anchor_1" {
		t.Errorf("expected failed_chain nearest step step_anchor_1, got %q", fc.NearestStepID)
	}

	// Verify OTel AgentData export.
	ad := tl.ToAgentData("conv_test")
	if ad.ConversationID != "conv_test" || len(ad.Turns) == 0 {
		t.Fatalf("unexpected AgentData export: %+v", ad)
	}

	// Verify text formatting includes anomalies & rewind hint.
	txt := FormatTimelineText(tl)
	if !strings.Contains(txt, "anomalies") || !strings.Contains(txt, "rewind=step_anchor_1") {
		t.Fatalf("expected anomalies and rewind hint in formatted text:\n%s", txt)
	}
}

func TestCompareSessionsTrajectoryAndFirstDivergence(t *testing.T) {
	sessionA := writeTempJSONL(t, "a.jsonl", []string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"fix"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","input_tokens":1000,"cache_read_tokens":3000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/a.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:02Z","input_tokens":1000,"cache_read_tokens":3000,"output_tokens":100,"tool_calls":[{"name":"edit_file","args":{"Path":"/repo/a.go","Target":"old"}}]}`,
	})
	sessionB := writeTempJSONL(t, "b.jsonl", []string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-28T11:00:00Z","content":"fix"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:01Z","input_tokens":1000,"cache_read_tokens":3000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/a.go"}}]}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-28T11:00:02Z","input_tokens":2000,"cache_read_tokens":1000,"output_tokens":200,"tool_calls":[{"name":"run_command","args":{"CommandLine":"rm -rf build"}}]}`,
	})

	sd, err := CompareSessionFiles(sessionA, sessionB, "", "", DefaultDiagnoseOptions())
	if err != nil {
		t.Fatalf("CompareSessionFiles: %v", err)
	}
	if sd.Trajectory.ExactMatch != 0.0 {
		t.Fatalf("expected ExactMatch=0.0, got %.2f", sd.Trajectory.ExactMatch)
	}
	if sd.Trajectory.Precision != 0.5 || sd.Trajectory.Recall != 0.5 {
		t.Fatalf("expected Precision=0.5 Recall=0.5, got %.2f / %.2f", sd.Trajectory.Precision, sd.Trajectory.Recall)
	}
	if sd.FirstDivergence == nil {
		t.Fatal("expected FirstDivergence to be non-nil")
	}
	if sd.FirstDivergence.Index != 1 || sd.FirstDivergence.Kind != "tool_name" {
		t.Fatalf("unexpected FirstDivergence: %+v", sd.FirstDivergence)
	}

	txt := FormatSessionDiffText(sd)
	if !strings.Contains(txt, "first trajectory divergence [tool_name] at call #2") {
		t.Fatalf("unexpected formatted session diff:\n%s", txt)
	}
}

func TestDiscoverAntigravityTranscript(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	conv1 := filepath.Join(appDir, "brain", "conv-old", ".system_generated", "logs")
	conv2 := filepath.Join(appDir, "brain", "conv-new", ".system_generated", "logs")
	if err := os.MkdirAll(conv1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(conv2, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(conv1, "transcript.jsonl")
	p2 := filepath.Join(conv2, "transcript.jsonl")
	if err := os.WriteFile(p1, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(p1, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 1. Exact convID match via ResolveSessionRef
	if got := ResolveSessionRef("conv-old"); got != p1 {
		t.Fatalf("expected conv-old -> %s, got %s", p1, got)
	}
	// 2. Latest mtime fallback when no convID/env set
	if got := DiscoverAntigravityTranscript(""); got != p2 {
		t.Fatalf("expected newest %s, got %s", p2, got)
	}
	// 3. ANTIGRAVITY_CONVERSATION_ID env var takes precedence
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-old")
	if got := ResolveSessionRef("auto"); got != p1 {
		t.Fatalf("expected env conv-old -> %s, got %s", p1, got)
	}
}
