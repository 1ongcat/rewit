package diff

import (
	"math"
	"testing"
)

func TestTrajectoryMetrics_AllDeterministic(t *testing.T) {
	ref := Trajectory{
		ToolCalls: []ToolCall{
			{ToolName: "read_file", ToolInput: map[string]any{"path": "a.go"}},
			{ToolName: "run_tests", ToolInput: map[string]any{"pkg": "./..."}},
		},
	}

	// Exact match
	exact := EvaluateTrajectory(ref, ref)
	if exact.ExactMatch != 1 || exact.InOrderMatch != 1 || exact.AnyOrderMatch != 1 || exact.Precision != 1 || exact.Recall != 1 {
		t.Fatalf("unexpected exact metrics: %+v", exact)
	}

	// Extra step in between -> in_order=1, exact=0, precision=2/3, recall=1
	extra := Trajectory{
		ToolCalls: []ToolCall{
			{ToolName: "read_file", ToolInput: map[string]any{"path": "a.go"}},
			{ToolName: "search", ToolInput: map[string]any{"q": "foo"}},
			{ToolName: "run_tests", ToolInput: map[string]any{"pkg": "./..."}},
		},
	}
	mExtra := EvaluateTrajectory(extra, ref)
	if mExtra.ExactMatch != 0 || mExtra.InOrderMatch != 1 || mExtra.AnyOrderMatch != 1 {
		t.Fatalf("unexpected extra metrics: %+v", mExtra)
	}
	if math.Abs(mExtra.Precision-2.0/3.0) > 1e-9 || mExtra.Recall != 1.0 {
		t.Fatalf("unexpected precision/recall: %+v", mExtra)
	}

	// Reversed order -> any_order=1, in_order=0
	swapped := Trajectory{
		ToolCalls: []ToolCall{ref.ToolCalls[1], ref.ToolCalls[0]},
	}
	mSwap := EvaluateTrajectory(swapped, ref)
	if mSwap.InOrderMatch != 0 || mSwap.AnyOrderMatch != 1 {
		t.Fatalf("unexpected swapped metrics: %+v", mSwap)
	}

	// Single tool use & single-step tool call metrics
	if TrajectorySingleToolUse(extra, "search") != 1 || TrajectorySingleToolUse(extra, "missing") != 0 {
		t.Fatalf("unexpected TrajectorySingleToolUse")
	}
	c1 := ToolCall{ToolName: "read_file", ToolInput: map[string]any{"path": "a.go"}}
	c2 := ToolCall{ToolName: "read_file", ToolInput: map[string]any{"path": "b.go"}}
	if ToolCallValid(c1) != 1 || ToolNameMatch(c1, c2) != 1 || ToolParameterKeyMatch(c1, c2) != 1 || ToolParameterKVMatch(c1, c2) != 0 {
		t.Fatalf("unexpected single-step tool call metrics")
	}
}

func TestCompareCandidatesByRubric(t *testing.T) {
	group := RubricGroup{
		GroupID: "rg_v1",
		Items: []RubricItem{
			{ID: "r1", Description: "Passes unit tests"},
			{ID: "r2", Description: "Zero CGO dependencies"},
		},
	}
	comp := CompareCandidatesByRubric(group, map[string][]RubricVerdict{
		"try-a": {
			{RubricID: "r1", Verdict: true, Reasoning: "just check green"},
			{RubricID: "r2", Verdict: true, Reasoning: "pure Go"},
		},
		"try-b": {
			{RubricID: "r1", Verdict: true},
			{RubricID: "r2", Verdict: false, Reasoning: "used cgo"},
		},
	})
	if comp.Tied || comp.WinnerID != "try-a" {
		t.Fatalf("expected winner try-a, got %+v", comp)
	}
}
