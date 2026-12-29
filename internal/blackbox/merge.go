package blackbox

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/telemetry"
)

const defaultWindowGrace = 5 * time.Second

// MergeOptions configures multi-source timeline assembly (pure read-only).
type MergeOptions struct {
	TranscriptPath   string
	GeminyPath       string
	TelemetryLogPath string
	TelemetryRecords []telemetry.Record
	Steps            []dag.StepNode
	WindowGrace      time.Duration
}

// BuildTimeline merges transcript, geminy, agy-pcp telemetry, and rewit steps
// into a single chronologically ordered SessionTimeline without writing to disk.
func BuildTimeline(opts MergeOptions) (*SessionTimeline, error) {
	grace := opts.WindowGrace
	if grace <= 0 {
		grace = defaultWindowGrace
	}

	tl := &SessionTimeline{
		SessionPath:    opts.TranscriptPath,
		DetectedFormat: FormatUnknown,
	}
	sourceSet := make(map[string]bool)

	var primaryEvents []BlackboxEvent

	// 1. Agent transcript JSONL.
	if strings.TrimSpace(opts.TranscriptPath) != "" {
		tr, err := LoadTranscript(opts.TranscriptPath)
		if err != nil {
			return nil, err
		}
		tl.DetectedFormat = tr.DetectedFormat
		tl.Warnings = append(tl.Warnings, tr.Warnings...)
		if len(tr.Events) > 0 {
			sourceSet[SourceTranscript] = true
			primaryEvents = append(primaryEvents, tr.Events...)
		}
	}

	// 2. geminy --events JSONL.
	if strings.TrimSpace(opts.GeminyPath) != "" {
		gr, err := LoadGeminyEvents(opts.GeminyPath)
		if err != nil {
			return nil, err
		}
		tl.Warnings = append(tl.Warnings, gr.Warnings...)
		if len(gr.Events) > 0 {
			sourceSet[SourceGeminy] = true
			primaryEvents = append(primaryEvents, gr.Events...)
		}
	}

	// Determine primary session time window so auxiliary sources (agy-pcp, steps)
	// only attach records relevant to this session.
	winStart, winEnd := eventTimeBounds(primaryEvents)
	hasWindow := !winStart.IsZero() && !winEnd.IsZero()
	if hasWindow {
		winStart = winStart.Add(-grace)
		winEnd = winEnd.Add(grace)
	}

	merged := make([]BlackboxEvent, 0, len(primaryEvents)+len(opts.Steps))
	merged = append(merged, primaryEvents...)

	// 3. agy-pcp telemetry records.
	recs := opts.TelemetryRecords
	if len(recs) == 0 && strings.TrimSpace(opts.TelemetryLogPath) != "" {
		loaded, err := telemetry.Load(opts.TelemetryLogPath)
		if err != nil {
			return nil, err
		}
		recs = loaded
	}
	for _, r := range recs {
		if hasWindow && !r.Timestamp.IsZero() {
			if r.Timestamp.Before(winStart) || r.Timestamp.After(winEnd) {
				continue
			}
		}
		sourceSet[SourceAgyPCP] = true
		ev := BlackboxEvent{
			Timestamp:       r.Timestamp.UTC(),
			Source:          SourceAgyPCP,
			Kind:            KindUsage,
			TurnIndex:       r.Turn,
			Model:           r.Model,
			InputTokens:     r.Usage.PromptTokens,
			OutputTokens:    r.Usage.CandidatesTokens + r.Usage.ThoughtsTokens,
			CacheReadTokens: r.Usage.CachedTokens,
			TotalTokens:     r.Usage.TotalTokens,
			CacheHitRatio:   float64Ptr(r.CacheHitRatio),
			DivergenceCause: strings.TrimSpace(r.DivergenceCause),
		}
		if ev.DivergenceCause != "" && ev.DivergenceCause != "none" {
			ev.Kind = KindPrefixDrift
			ev.Summary = fmt.Sprintf("prefix_drift: %s (cache=%.1f%%)", ev.DivergenceCause, r.CacheHitRatio*100)
		}
		merged = append(merged, ev)
	}

	// 4. rewit DAG steps.
	for _, st := range opts.Steps {
		if hasWindow && !st.CreatedAt.IsZero() {
			if st.CreatedAt.Before(winStart) || st.CreatedAt.After(winEnd) {
				continue
			}
		}
		sourceSet[SourceRewitStep] = true
		merged = append(merged, BlackboxEvent{
			Timestamp:    st.CreatedAt.UTC(),
			Source:       SourceRewitStep,
			Kind:         KindStep,
			StepID:       st.ID,
			Branch:       st.Branch,
			Summary:      truncateSummary(st.Note, 160),
			FilesTouched: st.OutputArtifacts,
		})
	}

	// Chronological stable sort (preserving relative order for zero timestamps).
	sort.SliceStable(merged, func(i, j int) bool {
		ti, tj := merged[i].Timestamp, merged[j].Timestamp
		if ti.IsZero() || tj.IsZero() {
			return false
		}
		return ti.Before(tj)
	})

	// Backfill TurnIndex for non-transcript events and associate nearest StepID.
	currentTurn := 0
	lastStepID := ""
	for i := range merged {
		if merged[i].Source == SourceTranscript && merged[i].TurnIndex > 0 {
			currentTurn = merged[i].TurnIndex
		} else if merged[i].TurnIndex == 0 && currentTurn > 0 {
			merged[i].TurnIndex = currentTurn
		}
		if merged[i].Kind == KindStep && merged[i].StepID != "" {
			lastStepID = merged[i].StepID
		} else if merged[i].StepID == "" && lastStepID != "" {
			merged[i].StepID = lastStepID
		}
	}

	for s := range sourceSet {
		tl.Sources = append(tl.Sources, s)
	}
	sort.Strings(tl.Sources)
	tl.Events = merged
	tl.Summary = summarizeTimeline(merged)
	return tl, nil
}

func eventTimeBounds(events []BlackboxEvent) (time.Time, time.Time) {
	var first, last time.Time
	for _, ev := range events {
		if ev.Timestamp.IsZero() {
			continue
		}
		if first.IsZero() || ev.Timestamp.Before(first) {
			first = ev.Timestamp
		}
		if last.IsZero() || ev.Timestamp.After(last) {
			last = ev.Timestamp
		}
	}
	return first, last
}

func summarizeTimeline(events []BlackboxEvent) TimelineSummary {
	var sum TimelineSummary
	if len(events) == 0 {
		return sum
	}
	modelSet := make(map[string]bool)
	maxTurn := 0
	var cacheRatioSum float64
	var cacheRatioCount int

	// Avoid double-counting token usage if both transcript and agy_pcp emit usage.
	hasTranscriptUsage := false
	for _, ev := range events {
		if ev.Source == SourceTranscript && ev.Kind == KindUsage {
			hasTranscriptUsage = true
			break
		}
	}

	for _, ev := range events {
		if ev.TurnIndex > maxTurn {
			maxTurn = ev.TurnIndex
		}
		if ev.Model != "" {
			modelSet[ev.Model] = true
		}
		if !ev.Timestamp.IsZero() {
			if sum.FirstAt.IsZero() || ev.Timestamp.Before(sum.FirstAt) {
				sum.FirstAt = ev.Timestamp
			}
			if sum.LastAt.IsZero() || ev.Timestamp.After(sum.LastAt) {
				sum.LastAt = ev.Timestamp
			}
		}

		switch ev.Kind {
		case KindToolCall:
			sum.ToolCalls++
		case KindShellCmd:
			sum.ShellCommands++
		}
		if ev.IsError {
			sum.Errors++
		}

		if ev.Kind == KindUsage || ev.Kind == KindPrefixDrift {
			if ev.CacheHitRatio != nil {
				cacheRatioSum += *ev.CacheHitRatio
				cacheRatioCount++
			}
			// Prefer transcript usage when present; fall back to agy_pcp otherwise.
			if hasTranscriptUsage && ev.Source != SourceTranscript {
				continue
			}
			sum.InputTokens += ev.InputTokens
			sum.OutputTokens += ev.OutputTokens
			sum.CacheReadTokens += ev.CacheReadTokens
			sum.CacheWriteTokens += ev.CacheWriteTokens
			sum.TotalTokens += ev.TotalTokens
		}
	}

	sum.Turns = maxTurn
	if sum.Turns == 0 && len(events) > 0 {
		sum.Turns = 1
	}
	if sum.Turns > 0 && sum.TotalTokens > 0 {
		sum.TokensPerTurn = float64(sum.TotalTokens) / float64(sum.Turns)
	}
	if cacheRatioCount > 0 {
		sum.AvgCacheHitRatio = cacheRatioSum / float64(cacheRatioCount)
	}
	if !sum.FirstAt.IsZero() && !sum.LastAt.IsZero() && sum.LastAt.After(sum.FirstAt) {
		sum.DurationMs = sum.LastAt.Sub(sum.FirstAt).Milliseconds()
	}
	for m := range modelSet {
		sum.Models = append(sum.Models, m)
	}
	sort.Strings(sum.Models)
	return sum
}
