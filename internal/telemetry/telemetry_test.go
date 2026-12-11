package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rewit/internal/dag"
)

func TestLoadAndCorrelateSteps(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "telemetry.jsonl")

	lines := []string{
		`{"timestamp":"2026-12-11T10:00:00Z","session_id":"sess-a","turn":1,"model":"gemini-4-neon-medium","git_branch":"main","cache_hit_ratio":0.5,"stability_ratio":0.95,"divergence_cause":"none","usage":{"prompt_token_count":1000,"cached_content_token_count":500,"candidates_token_count":100,"thoughts_token_count":50,"total_token_count":1150}}`,
		`not-valid-json-line`,
		`{"timestamp":"2026-12-11T10:01:00Z","session_id":"sess-a","turn":2,"model":"gemini-4-neon-medium","git_branch":"main","cache_hit_ratio":0.9,"stability_ratio":0.99,"divergence_cause":"prefix_drift","usage":{"prompt_token_count":2000,"cached_content_token_count":1800,"candidates_token_count":200,"thoughts_token_count":100,"total_token_count":2300}}`,
		`{"timestamp":"2026-12-11T10:02:00Z","session_id":"sess-b","turn":1,"model":"gemini-4-neon-medium","git_branch":"feat","cache_hit_ratio":0.8,"stability_ratio":0.98,"divergence_cause":"none","usage":{"prompt_token_count":1000,"cached_content_token_count":800,"candidates_token_count":50,"thoughts_token_count":20,"total_token_count":1070}}`,
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	records, err := Load(logPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("expected 3 valid records, got %d", len(records))
	}

	t0, _ := time.Parse(time.RFC3339, "2026-12-11T10:00:10Z")
	t1, _ := time.Parse(time.RFC3339, "2026-12-11T10:01:10Z")
	t2, _ := time.Parse(time.RFC3339, "2026-12-11T10:02:10Z")

	steps := []dag.StepNode{
		{ID: "s1", Branch: "main", TraceID: "pcp:sess-a#1", CreatedAt: t0, Note: "explicit trace"},
		{ID: "s2", Branch: "main", GitRef: "main@abc123", CreatedAt: t1, Note: "window match"},
		{ID: "s3", Branch: "main", GitRef: "main@abc123", CreatedAt: t2, Note: "other git branch skipped"},
	}

	rep := CorrelateSteps(steps, records, CorrelateOptions{
		IncludeRecords: true,
		MatchGitBranch: true,
	})
	rep.LogPath = logPath

	if rep.RecordsScanned != 3 {
		t.Fatalf("expected 3 scanned, got %d", rep.RecordsScanned)
	}
	if rep.Steps[0].MatchedBy != "trace_id" || rep.Steps[0].Summary.Turns != 1 {
		t.Fatalf("unexpected step 0 match: %+v", rep.Steps[0])
	}
	if rep.Steps[1].MatchedBy != "window" || rep.Steps[1].Summary.Turns != 1 || rep.Steps[1].Summary.Divergences["prefix_drift"] != 1 {
		t.Fatalf("unexpected step 1 match: %+v", rep.Steps[1])
	}
	// Step 3 is on git_branch "main" while record 3 is on "feat", so it should not match.
	if rep.Steps[2].Summary.Turns != 0 {
		t.Fatalf("expected step 2 to skip mismatched git branch, got %+v", rep.Steps[2])
	}
	if rep.Total.Turns != 2 || rep.Total.PromptTokens != 3000 || rep.Total.CachedTokens != 2300 {
		t.Fatalf("unexpected total summary: %+v", rep.Total)
	}

	txt := FormatText(rep)
	if !strings.Contains(txt, "turns=2") || !strings.Contains(txt, "prefix_drift=1") {
		t.Fatalf("unexpected formatted text:\n%s", txt)
	}
}

func TestParseAndLatestTraceRef(t *testing.T) {
	sess, turn, ok := ParseTraceRef("pcp:auto-1234#7")
	if !ok || sess != "auto-1234" || turn != 7 {
		t.Fatalf("unexpected ParseTraceRef: sess=%q turn=%d ok=%v", sess, turn, ok)
	}
	if got := FormatTraceRef("auto-1234", 7); got != "pcp:auto-1234#7" {
		t.Fatalf("unexpected FormatTraceRef: %q", got)
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "telemetry.jsonl")
	line := `{"timestamp":"2026-12-11T12:00:00Z","session_id":"auto-xyz","turn":4,"git_branch":"main"}` + "\n"
	if err := os.WriteFile(logPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	since, _ := time.Parse(time.RFC3339, "2026-12-11T11:55:00Z")
	ref, ok := LatestTraceRef(logPath, since, "main")
	if !ok || ref != "pcp:auto-xyz#4" {
		t.Fatalf("unexpected LatestTraceRef: ref=%q ok=%v", ref, ok)
	}
	if _, ok := LatestTraceRef(filepath.Join(dir, "missing.jsonl"), since, "main"); ok {
		t.Fatal("expected false for missing telemetry file")
	}
}
