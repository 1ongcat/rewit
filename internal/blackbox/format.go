package blackbox

import (
	"fmt"
	"strings"
)

// FormatTimelineText renders a concise, human-readable blackbox summary and anomaly report.
func FormatTimelineText(tl *SessionTimeline) string {
	if tl == nil {
		return "no blackbox timeline data\n"
	}
	var b strings.Builder
	if tl.SessionPath != "" {
		fmt.Fprintf(&b, "session: %s (format=%s)\n", tl.SessionPath, tl.DetectedFormat)
	}
	if len(tl.Sources) > 0 {
		fmt.Fprintf(&b, "sources: %s (events=%d)\n", strings.Join(tl.Sources, ", "), len(tl.Events))
	}
	s := tl.Summary
	fmt.Fprintf(&b, "summary: turns=%d tool_calls=%d shell_cmds=%d errors=%d tokens=%d (%.0f/turn) cache_hit=%.1f%% duration=%dms\n",
		s.Turns, s.ToolCalls, s.ShellCommands, s.Errors, s.TotalTokens, s.TokensPerTurn, s.AvgCacheHitRatio*100, s.DurationMs)
	if len(s.Models) > 0 {
		fmt.Fprintf(&b, "models: %s\n", strings.Join(s.Models, ", "))
	}

	if len(tl.Anomalies) > 0 {
		fmt.Fprintf(&b, "anomalies (%d):\n", len(tl.Anomalies))
		for _, a := range tl.Anomalies {
			fmt.Fprintf(&b, "  [%s:%s] %s", a.Severity, a.Kind, a.Summary)
			if a.Evidence != "" {
				fmt.Fprintf(&b, " | evidence=%s", a.Evidence)
			}
			if a.NearestStepID != "" {
				fmt.Fprintf(&b, " | rewind=%s", a.NearestStepID)
			}
			b.WriteByte('\n')
		}
	}

	if len(tl.Warnings) > 0 {
		fmt.Fprintf(&b, "warnings (%d):\n", len(tl.Warnings))
		limit := min(len(tl.Warnings), 5)
		for i := 0; i < limit; i++ {
			fmt.Fprintf(&b, "  - %s\n", tl.Warnings[i])
		}
		if len(tl.Warnings) > limit {
			fmt.Fprintf(&b, "  ... (%d more)\n", len(tl.Warnings)-limit)
		}
	}

	return b.String()
}

// FormatSessionDiffText renders a side-by-side Replay Diff between Session A (baseline)
// and Session B (candidate), highlighting EvaluateTrajectory metrics and First Trajectory Divergence.
func FormatSessionDiffText(sd SessionDiff) string {
	var b strings.Builder
	fmt.Fprintf(&b, "session diff: A=%s (%s) vs B=%s (%s)\n",
		sd.SessionA.SessionPath, sd.SessionA.DetectedFormat,
		sd.SessionB.SessionPath, sd.SessionB.DetectedFormat)

	fmt.Fprintf(&b, "trajectory: exact=%.2f in_order=%.2f any_order=%.2f precision=%.2f recall=%.2f\n",
		sd.Trajectory.ExactMatch, sd.Trajectory.InOrderMatch, sd.Trajectory.AnyOrderMatch,
		sd.Trajectory.Precision, sd.Trajectory.Recall)

	if sd.FirstDivergence != nil {
		fmt.Fprintf(&b, "first trajectory divergence [%s] at call #%d (turn A=%d, B=%d): %s\n",
			sd.FirstDivergence.Kind, sd.FirstDivergence.Index+1,
			sd.FirstDivergence.TurnA, sd.FirstDivergence.TurnB, sd.FirstDivergence.Summary)
	} else {
		b.WriteString("first trajectory divergence: none (identical tool trajectory)\n")
	}

	fmt.Fprintf(&b, "health comparison (A -> B | delta):\n")
	fmt.Fprintf(&b, "  turns:        %d -> %d (%+d)\n", sd.SessionA.Turns, sd.SessionB.Turns, sd.DeltaTurns)
	fmt.Fprintf(&b, "  tool_calls:   %d -> %d (%+d)\n", sd.SessionA.ToolCalls, sd.SessionB.ToolCalls, sd.DeltaToolCalls)
	fmt.Fprintf(&b, "  errors:       %d -> %d (%+d)\n", sd.SessionA.Errors, sd.SessionB.Errors, sd.DeltaErrors)
	fmt.Fprintf(&b, "  total_tokens: %d -> %d (%+d)\n", sd.SessionA.TotalTokens, sd.SessionB.TotalTokens, sd.DeltaTokens)
	fmt.Fprintf(&b, "  tokens/turn:  %.0f -> %.0f\n", sd.SessionA.TokensPerTurn, sd.SessionB.TokensPerTurn)
	fmt.Fprintf(&b, "  cache_hit:    %.1f%% -> %.1f%% (%+.1f%%)\n",
		sd.SessionA.AvgCacheHitRatio*100, sd.SessionB.AvgCacheHitRatio*100, sd.DeltaCacheHitRatio*100)
	fmt.Fprintf(&b, "  duration_ms:  %d -> %d\n", sd.SessionA.DurationMs, sd.SessionB.DurationMs)
	fmt.Fprintf(&b, "  anomalies:    %d -> %d\n", sd.SessionA.AnomalyCount, sd.SessionB.AnomalyCount)

	if len(sd.AnomaliesB) > 0 {
		fmt.Fprintf(&b, "candidate (B) anomalies:\n")
		for _, a := range sd.AnomaliesB {
			fmt.Fprintf(&b, "  [%s:%s] %s", a.Severity, a.Kind, a.Summary)
			if a.Evidence != "" {
				fmt.Fprintf(&b, " | evidence=%s", a.Evidence)
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}
