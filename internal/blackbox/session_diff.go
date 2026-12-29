package blackbox

import (
	"fmt"
	"sort"
	"strings"

	"rewit/internal/diff"
)

// TrajectoryDivergence pinpoints the first tool-call divergence between
// Session A (baseline) and Session B (candidate).
type TrajectoryDivergence struct {
	Index   int            `json:"index"`
	TurnA   int            `json:"turn_a"`
	TurnB   int            `json:"turn_b"`
	Kind    string         `json:"kind"` // "tool_name" | "param_keys" | "param_values" | "extra_in_a" | "extra_in_b"
	CallA   *diff.ToolCall `json:"call_a,omitempty"`
	CallB   *diff.ToolCall `json:"call_b,omitempty"`
	Summary string         `json:"summary"`
}

// SessionHealth summarizes resource usage and anomaly counts for one session side.
type SessionHealth struct {
	SessionPath      string         `json:"session_path,omitempty"`
	DetectedFormat   string         `json:"detected_format,omitempty"`
	Turns            int            `json:"turns"`
	ToolCalls        int            `json:"tool_calls"`
	ShellCommands    int            `json:"shell_commands"`
	Errors           int            `json:"errors"`
	TotalTokens      int64          `json:"total_tokens"`
	TokensPerTurn    float64        `json:"tokens_per_turn"`
	AvgCacheHitRatio float64        `json:"avg_cache_hit_ratio"`
	DurationMs       int64          `json:"duration_ms"`
	AnomalyCount     int            `json:"anomaly_count"`
	AnomaliesByKind  map[string]int `json:"anomalies_by_kind,omitempty"`
}

// SessionDiff compares two sessions across trajectory metrics, First Trajectory
// Divergence, resource burn, and deterministic anomalies.
type SessionDiff struct {
	SessionA           SessionHealth          `json:"session_a"`
	SessionB           SessionHealth          `json:"session_b"`
	Trajectory         diff.TrajectoryMetrics `json:"trajectory"`
	FirstDivergence    *TrajectoryDivergence  `json:"first_divergence,omitempty"`
	AnomaliesA         []Anomaly              `json:"anomalies_a,omitempty"`
	AnomaliesB         []Anomaly              `json:"anomalies_b,omitempty"`
	DeltaTokens        int64                  `json:"delta_tokens"`
	DeltaTurns         int                    `json:"delta_turns"`
	DeltaToolCalls     int                    `json:"delta_tool_calls"`
	DeltaErrors        int                    `json:"delta_errors"`
	DeltaCacheHitRatio float64                `json:"delta_cache_hit_ratio"`
}

// ExtractTrajectory pulls the ordered sequence of tool calls (and shell commands
// if no transcript tool calls exist) into a diff.Trajectory alongside each call's turn index.
func ExtractTrajectory(tl *SessionTimeline) (diff.Trajectory, []int) {
	if tl == nil {
		return diff.Trajectory{}, nil
	}
	var calls []diff.ToolCall
	var turns []int

	hasToolCalls := false
	for _, ev := range tl.Events {
		if ev.Kind == KindToolCall {
			hasToolCalls = true
			break
		}
	}

	for _, ev := range tl.Events {
		if ev.Kind == KindToolCall || (!hasToolCalls && ev.Kind == KindShellCmd) {
			calls = append(calls, diff.ToolCall{
				ToolName:  ev.ToolName,
				ToolInput: ev.ToolInput,
			})
			turns = append(turns, ev.TurnIndex)
		}
	}
	return diff.Trajectory{ToolCalls: calls}, turns
}

// CompareSessions computes deterministic trajectory metrics (via diff.EvaluateTrajectory),
// First Trajectory Divergence, and side-by-side health/anomaly deltas between
// Session A (baseline/reference) and Session B (candidate/predicted).
func CompareSessions(tlA, tlB *SessionTimeline, diagOpts DiagnoseOptions) SessionDiff {
	trajA, turnsA := ExtractTrajectory(tlA)
	trajB, turnsB := ExtractTrajectory(tlB)

	// Reference = A (baseline), Predicted = B (candidate).
	metrics := diff.EvaluateTrajectory(trajB, trajA)
	firstDiv := findFirstTrajectoryDivergence(trajA, turnsA, trajB, turnsB)

	anomsA := tlA.Anomalies
	if len(anomsA) == 0 {
		anomsA = Diagnose(tlA, diagOpts)
	}
	anomsB := tlB.Anomalies
	if len(anomsB) == 0 {
		anomsB = Diagnose(tlB, diagOpts)
	}

	healthA := buildSessionHealth(tlA, anomsA)
	healthB := buildSessionHealth(tlB, anomsB)

	return SessionDiff{
		SessionA:           healthA,
		SessionB:           healthB,
		Trajectory:         metrics,
		FirstDivergence:    firstDiv,
		AnomaliesA:         anomsA,
		AnomaliesB:         anomsB,
		DeltaTokens:        healthB.TotalTokens - healthA.TotalTokens,
		DeltaTurns:         healthB.Turns - healthA.Turns,
		DeltaToolCalls:     healthB.ToolCalls - healthA.ToolCalls,
		DeltaErrors:        healthB.Errors - healthA.Errors,
		DeltaCacheHitRatio: healthB.AvgCacheHitRatio - healthA.AvgCacheHitRatio,
	}
}

// CompareSessionFiles is a convenience helper that loads two session transcripts
// (with optional geminy event logs) and runs CompareSessions.
func CompareSessionFiles(sessionA, sessionB, geminyA, geminyB string, diagOpts DiagnoseOptions) (SessionDiff, error) {
	tlA, err := BuildTimeline(MergeOptions{
		TranscriptPath: sessionA,
		GeminyPath:     geminyA,
	})
	if err != nil {
		return SessionDiff{}, fmt.Errorf("blackbox: load session A: %w", err)
	}
	tlB, err := BuildTimeline(MergeOptions{
		TranscriptPath: sessionB,
		GeminyPath:     geminyB,
	})
	if err != nil {
		return SessionDiff{}, fmt.Errorf("blackbox: load session B: %w", err)
	}
	return CompareSessions(tlA, tlB, diagOpts), nil
}

func findFirstTrajectoryDivergence(trajA diff.Trajectory, turnsA []int, trajB diff.Trajectory, turnsB []int) *TrajectoryDivergence {
	nA, nB := len(trajA.ToolCalls), len(trajB.ToolCalls)
	common := min(nA, nB)

	for i := 0; i < common; i++ {
		callA := trajA.ToolCalls[i]
		callB := trajB.ToolCalls[i]

		if diff.ToolNameMatch(callB, callA) == 0.0 {
			cA, cB := callA, callB
			return &TrajectoryDivergence{
				Index:   i,
				TurnA:   turnAt(turnsA, i),
				TurnB:   turnAt(turnsB, i),
				Kind:    "tool_name",
				CallA:   &cA,
				CallB:   &cB,
				Summary: fmt.Sprintf("tool changed: %s -> %s", callA.ToolName, callB.ToolName),
			}
		}
		if diff.ToolParameterKeyMatch(callB, callA) == 0.0 {
			cA, cB := callA, callB
			return &TrajectoryDivergence{
				Index:   i,
				TurnA:   turnAt(turnsA, i),
				TurnB:   turnAt(turnsB, i),
				Kind:    "param_keys",
				CallA:   &cA,
				CallB:   &cB,
				Summary: fmt.Sprintf("tool %s parameter keys diverged (%s vs %s)", callA.ToolName, sortedKeys(callA.ToolInput), sortedKeys(callB.ToolInput)),
			}
		}
		if diff.ToolParameterKVMatch(callB, callA) == 0.0 {
			cA, cB := callA, callB
			return &TrajectoryDivergence{
				Index:   i,
				TurnA:   turnAt(turnsA, i),
				TurnB:   turnAt(turnsB, i),
				Kind:    "param_values",
				CallA:   &cA,
				CallB:   &cB,
				Summary: fmt.Sprintf("tool %s parameter values diverged on keys [%s]", callA.ToolName, diffKeys(callA.ToolInput, callB.ToolInput)),
			}
		}
	}

	if nA > nB {
		cA := trajA.ToolCalls[common]
		return &TrajectoryDivergence{
			Index:   common,
			TurnA:   turnAt(turnsA, common),
			TurnB:   0,
			Kind:    "extra_in_a",
			CallA:   &cA,
			Summary: fmt.Sprintf("session B stopped early; A continued with %s", cA.ToolName),
		}
	}
	if nB > nA {
		cB := trajB.ToolCalls[common]
		return &TrajectoryDivergence{
			Index:   common,
			TurnA:   0,
			TurnB:   turnAt(turnsB, common),
			Kind:    "extra_in_b",
			CallB:   &cB,
			Summary: fmt.Sprintf("session B made extra call %s after A finished", cB.ToolName),
		}
	}
	return nil
}

func buildSessionHealth(tl *SessionTimeline, anoms []Anomaly) SessionHealth {
	if tl == nil {
		return SessionHealth{}
	}
	h := SessionHealth{
		SessionPath:      tl.SessionPath,
		DetectedFormat:   tl.DetectedFormat,
		Turns:            tl.Summary.Turns,
		ToolCalls:        tl.Summary.ToolCalls,
		ShellCommands:    tl.Summary.ShellCommands,
		Errors:           tl.Summary.Errors,
		TotalTokens:      tl.Summary.TotalTokens,
		TokensPerTurn:    tl.Summary.TokensPerTurn,
		AvgCacheHitRatio: tl.Summary.AvgCacheHitRatio,
		DurationMs:       tl.Summary.DurationMs,
		AnomalyCount:     len(anoms),
	}
	if len(anoms) > 0 {
		h.AnomaliesByKind = make(map[string]int)
		for _, a := range anoms {
			h.AnomaliesByKind[a.Kind]++
		}
	}
	return h
}

func turnAt(turns []int, i int) int {
	if i >= 0 && i < len(turns) {
		return turns[i]
	}
	return 0
}

func sortedKeys(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func diffKeys(a, b map[string]any) string {
	var changed []string
	for k, va := range a {
		if vb, ok := b[k]; !ok || fmt.Sprintf("%v", va) != fmt.Sprintf("%v", vb) {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	if len(changed) == 0 {
		return "unknown"
	}
	return strings.Join(changed, ",")
}
