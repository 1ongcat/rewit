package telemetry

import "testing"

func TestExperimentRun_ThreePartMetricsAndMonotonicClock(t *testing.T) {
	run := NewExperimentRun("run_1", "try-a")
	run.Params["model"] = "gemini-neon"
	run.Params["temperature"] = 0.2

	run.LogTimeSeriesMetric("cache_hit_ratio", 1, 0.50)
	run.LogTimeSeriesMetric("cache_hit_ratio", 2, 0.75)
	// Overwrite same step 2 (rewind/retry semantics).
	run.LogTimeSeriesMetric("cache_hit_ratio", 2, 0.90)
	// Summary metric can differ from final time-series value (early stopping).
	run.LogSummaryMetric("cache_hit_ratio", 0.85)

	pts := run.TimeSeriesMetrics["cache_hit_ratio"]
	if len(pts) != 2 || pts[1].Value != 0.90 {
		t.Fatalf("expected 2 points with overwritten step 2 = 0.90, got %+v", pts)
	}
	if pts[0].MonotonicNs <= 0 || pts[1].MonotonicNs < pts[0].MonotonicNs {
		t.Fatalf("expected non-decreasing CLOCK_UPTIME_RAW timestamps: %+v", pts)
	}
	if run.SummaryMetrics["cache_hit_ratio"] != 0.85 {
		t.Fatalf("expected independent summary metric 0.85")
	}

	ev := NewTurnEvent("gen_ai.tool.call", map[string]any{
		AttrGenAIAgentName:      "rewit-agent",
		AttrGenAIConversationID: "conv-1",
	})
	if ev.MonotonicNs <= 0 || ev.Attributes[AttrGenAIAgentName] != "rewit-agent" {
		t.Fatalf("unexpected TurnEvent: %+v", ev)
	}
}
