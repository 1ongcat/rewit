package diff

import (
	"encoding/json"
	"reflect"
	"strings"
)

// ToolCall mirrors Vertex AI Agent Evaluation Trajectory tool call schema.
type ToolCall struct {
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input,omitempty"`
}

// Trajectory represents an ordered sequence of tool calls executed by an agent.
type Trajectory struct {
	ToolCalls []ToolCall `json:"tool_calls"`
}

// TrajectoryMetrics aggregates all 6 deterministic trajectory-level metrics.
type TrajectoryMetrics struct {
	ExactMatch    float64 `json:"trajectory_exact_match"`
	InOrderMatch  float64 `json:"trajectory_in_order_match"`
	AnyOrderMatch float64 `json:"trajectory_any_order_match"`
	Precision     float64 `json:"trajectory_precision"`
	Recall        float64 `json:"trajectory_recall"`
}

// EvaluateTrajectory computes all deterministic trajectory metrics (zero LLM calls).
func EvaluateTrajectory(predicted, reference Trajectory) TrajectoryMetrics {
	return TrajectoryMetrics{
		ExactMatch:    TrajectoryExactMatch(predicted, reference),
		InOrderMatch:  TrajectoryInOrderMatch(predicted, reference),
		AnyOrderMatch: TrajectoryAnyOrderMatch(predicted, reference),
		Precision:     TrajectoryPrecision(predicted, reference),
		Recall:        TrajectoryRecall(predicted, reference),
	}
}

// TrajectoryExactMatch returns 1.0 iff predicted and reference have identical tool names,
// inputs, and order with no extra steps; otherwise 0.0.
func TrajectoryExactMatch(predicted, reference Trajectory) float64 {
	if len(predicted.ToolCalls) != len(reference.ToolCalls) {
		return 0.0
	}
	for i := range reference.ToolCalls {
		if !toolCallEqual(predicted.ToolCalls[i], reference.ToolCalls[i]) {
			return 0.0
		}
	}
	return 1.0
}

// TrajectoryInOrderMatch returns 1.0 iff every call in reference appears in predicted
// in the same relative order (extra calls in predicted are allowed).
func TrajectoryInOrderMatch(predicted, reference Trajectory) float64 {
	if len(reference.ToolCalls) == 0 {
		return 1.0
	}
	refIdx := 0
	for _, pred := range predicted.ToolCalls {
		if toolCallEqual(pred, reference.ToolCalls[refIdx]) {
			refIdx++
			if refIdx == len(reference.ToolCalls) {
				return 1.0
			}
		}
	}
	return 0.0
}

// TrajectoryAnyOrderMatch returns 1.0 iff every call in reference appears in predicted
// in any order (multiset containment, extra calls allowed).
func TrajectoryAnyOrderMatch(predicted, reference Trajectory) float64 {
	if len(reference.ToolCalls) == 0 {
		return 1.0
	}
	used := make([]bool, len(predicted.ToolCalls))
	for _, ref := range reference.ToolCalls {
		matched := false
		for i, pred := range predicted.ToolCalls {
			if !used[i] && toolCallEqual(pred, ref) {
				used[i] = true
				matched = true
				break
			}
		}
		if !matched {
			return 0.0
		}
	}
	return 1.0
}

// TrajectoryPrecision returns the fraction of predicted calls that match a reference call.
func TrajectoryPrecision(predicted, reference Trajectory) float64 {
	if len(predicted.ToolCalls) == 0 {
		if len(reference.ToolCalls) == 0 {
			return 1.0
		}
		return 0.0
	}
	hits := multisetMatchCount(predicted.ToolCalls, reference.ToolCalls)
	return float64(hits) / float64(len(predicted.ToolCalls))
}

// TrajectoryRecall returns the fraction of reference calls covered by predicted calls.
func TrajectoryRecall(predicted, reference Trajectory) float64 {
	if len(reference.ToolCalls) == 0 {
		return 1.0
	}
	hits := multisetMatchCount(predicted.ToolCalls, reference.ToolCalls)
	return float64(hits) / float64(len(reference.ToolCalls))
}

// TrajectorySingleToolUse returns 1.0 iff toolName appears at least once in predicted.
func TrajectorySingleToolUse(predicted Trajectory, toolName string) float64 {
	for _, tc := range predicted.ToolCalls {
		if tc.ToolName == toolName {
			return 1.0
		}
	}
	return 0.0
}

// ToolCallValid returns 1.0 if tc has a non-empty tool name and JSON-serializable input.
func ToolCallValid(tc ToolCall) float64 {
	if strings.TrimSpace(tc.ToolName) == "" {
		return 0.0
	}
	if tc.ToolInput != nil {
		if _, err := json.Marshal(tc.ToolInput); err != nil {
			return 0.0
		}
	}
	return 1.0
}

// ToolNameMatch returns 1.0 iff pred and ref have identical tool names.
func ToolNameMatch(pred, ref ToolCall) float64 {
	if pred.ToolName == ref.ToolName {
		return 1.0
	}
	return 0.0
}

// ToolParameterKeyMatch returns 1.0 iff pred and ref have the exact same set of parameter keys.
func ToolParameterKeyMatch(pred, ref ToolCall) float64 {
	if len(pred.ToolInput) != len(ref.ToolInput) {
		return 0.0
	}
	for k := range ref.ToolInput {
		if _, ok := pred.ToolInput[k]; !ok {
			return 0.0
		}
	}
	return 1.0
}

// ToolParameterKVMatch returns 1.0 iff pred and ref have identical parameter keys and values.
func ToolParameterKVMatch(pred, ref ToolCall) float64 {
	if len(pred.ToolInput) == 0 && len(ref.ToolInput) == 0 {
		return 1.0
	}
	if reflect.DeepEqual(pred.ToolInput, ref.ToolInput) {
		return 1.0
	}
	return 0.0
}

func toolCallEqual(a, b ToolCall) bool {
	if a.ToolName != b.ToolName {
		return false
	}
	return ToolParameterKVMatch(a, b) == 1.0
}

func multisetMatchCount(predicted, reference []ToolCall) int {
	used := make([]bool, len(reference))
	hits := 0
	for _, pred := range predicted {
		for j, ref := range reference {
			if !used[j] && toolCallEqual(pred, ref) {
				used[j] = true
				hits++
				break
			}
		}
	}
	return hits
}

// RubricItem defines a single binary pass/fail check in a Shared-Rubric Group.
type RubricItem struct {
	ID          string `json:"id"`
	Category    string `json:"category,omitempty"`
	Description string `json:"description"`
}

// RubricGroup is a fixed set of rubrics shared across all candidate branches
// to eliminate pairwise position bias.
type RubricGroup struct {
	GroupID string       `json:"group_id"`
	Items   []RubricItem `json:"items"`
}

// RubricVerdict embeds the full evaluated rubric text alongside its verdict & reasoning
// so historical evaluations remain self-contained.
type RubricVerdict struct {
	RubricID        string `json:"rubric_id"`
	EvaluatedRubric string `json:"evaluated_rubric"`
	Verdict         bool   `json:"verdict"`
	Reasoning       string `json:"reasoning,omitempty"`
}

// CandidateRubricResult aggregates one candidate's verdicts under a shared RubricGroup.
type CandidateRubricResult struct {
	CandidateID string          `json:"candidate_id"`
	Verdicts    []RubricVerdict `json:"verdicts"`
	PassCount   int             `json:"pass_count"`
	PassRate    float64         `json:"pass_rate"`
}

// RubricComparison summarizes Shared-Rubric Multi-Candidate evaluation.
type RubricComparison struct {
	GroupID    string                  `json:"group_id"`
	Candidates []CandidateRubricResult `json:"candidates"`
	WinnerID   string                  `json:"winner_id,omitempty"` // empty on tie
	Tied       bool                    `json:"tied,omitempty"`
}

// CompareCandidatesByRubric evaluates candidate verdict maps against a fixed RubricGroup
// and computes pass rates and winner/tie outcome without pairwise position bias.
func CompareCandidatesByRubric(group RubricGroup, candidateVerdicts map[string][]RubricVerdict) RubricComparison {
	comp := RubricComparison{GroupID: group.GroupID}
	rubricText := make(map[string]string, len(group.Items))
	for _, it := range group.Items {
		rubricText[it.ID] = it.Description
	}

	bestRate := -1.0
	for candID, verdicts := range candidateVerdicts {
		normalized := make([]RubricVerdict, 0, len(verdicts))
		passCount := 0
		for _, v := range verdicts {
			if v.EvaluatedRubric == "" {
				v.EvaluatedRubric = rubricText[v.RubricID]
			}
			if v.Verdict {
				passCount++
			}
			normalized = append(normalized, v)
		}
		denom := len(group.Items)
		if denom == 0 {
			denom = len(normalized)
		}
		rate := 0.0
		if denom > 0 {
			rate = float64(passCount) / float64(denom)
		}
		comp.Candidates = append(comp.Candidates, CandidateRubricResult{
			CandidateID: candID,
			Verdicts:    normalized,
			PassCount:   passCount,
			PassRate:    rate,
		})
		if rate > bestRate {
			bestRate = rate
			comp.WinnerID = candID
			comp.Tied = false
		} else if rate == bestRate {
			comp.WinnerID = ""
			comp.Tied = true
		}
	}
	return comp
}
