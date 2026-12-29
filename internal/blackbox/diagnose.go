package blackbox

import (
	"fmt"
	"sort"
	"strings"
)

// DiagnoseOptions controls deterministic anomaly detection thresholds.
type DiagnoseOptions struct {
	LoopRepeatThreshold  int     // consecutive identical calls or failed edit loops (default 3)
	CacheCliffDrop       float64 // single-turn cache_hit_ratio drop threshold (default 0.25)
	TokenSpikeMultiplier float64 // multiple of session median turn tokens (default 2.0)
	TokenSpikeMinTokens  int64   // minimum token count to trigger token_spike (default 4000)
	FailedChainThreshold int     // consecutive failed tool/shell events (default 3)
}

// DefaultDiagnoseOptions returns tuned defaults for zero-LLM anomaly detection.
func DefaultDiagnoseOptions() DiagnoseOptions {
	return DiagnoseOptions{
		LoopRepeatThreshold:  3,
		CacheCliffDrop:       0.25,
		TokenSpikeMultiplier: 2.0,
		TokenSpikeMinTokens:  4000,
		FailedChainThreshold: 3,
	}
}

func (o DiagnoseOptions) withDefaults() DiagnoseOptions {
	d := DefaultDiagnoseOptions()
	if o.LoopRepeatThreshold <= 0 {
		o.LoopRepeatThreshold = d.LoopRepeatThreshold
	}
	if o.CacheCliffDrop <= 0 {
		o.CacheCliffDrop = d.CacheCliffDrop
	}
	if o.TokenSpikeMultiplier <= 0 {
		o.TokenSpikeMultiplier = d.TokenSpikeMultiplier
	}
	if o.TokenSpikeMinTokens <= 0 {
		o.TokenSpikeMinTokens = d.TokenSpikeMinTokens
	}
	if o.FailedChainThreshold <= 0 {
		o.FailedChainThreshold = d.FailedChainThreshold
	}
	return o
}

// Diagnose runs all 4 deterministic, zero-LLM anomaly detectors over a SessionTimeline.
func Diagnose(tl *SessionTimeline, opts DiagnoseOptions) []Anomaly {
	if tl == nil || len(tl.Events) == 0 {
		return nil
	}
	cfg := opts.withDefaults()
	var anomalies []Anomaly
	anomalies = append(anomalies, detectLoopThrashing(tl.Events, cfg)...)
	anomalies = append(anomalies, detectCacheCliffs(tl.Events, cfg)...)
	anomalies = append(anomalies, detectTokenSpikes(tl.Events, cfg)...)
	anomalies = append(anomalies, detectFailedChains(tl.Events, cfg)...)

	sort.SliceStable(anomalies, func(i, j int) bool {
		if anomalies[i].StartTurn != anomalies[j].StartTurn {
			return anomalies[i].StartTurn < anomalies[j].StartTurn
		}
		return anomalies[i].Kind < anomalies[j].Kind
	})
	return anomalies
}

// detectLoopThrashing catches:
//  1. >= N consecutive identical (tool_name, input_hash) calls
//  2. >= N edits to the same file path interleaved with non-zero exits/errors
func detectLoopThrashing(events []BlackboxEvent, cfg DiagnoseOptions) []Anomaly {
	var out []Anomaly

	// Detector A: identical consecutive calls, evaluated per stream kind
	// (tool_call vs shell_cmd) so interleaved geminy events do not mask tool loops.
	for _, targetKind := range []string{KindToolCall, KindShellCmd} {
		var lastKey, lastTool, lastStep string
		streak := 0
		startTurn := 0
		endTurn := 0

		flushIdentical := func() {
			if streak >= cfg.LoopRepeatThreshold {
				out = append(out, Anomaly{
					Kind:          AnomalyLoopThrashing,
					Severity:      "critical",
					StartTurn:     startTurn,
					EndTurn:       endTurn,
					ToolName:      lastTool,
					Count:         streak,
					NearestStepID: lastStep,
					Summary:       fmt.Sprintf("repeated identical %s call %d times (turns %d..%d)", lastTool, streak, startTurn, endTurn),
				})
			}
		}

		for _, ev := range events {
			if ev.Kind != targetKind {
				continue
			}
			key := ev.ToolName + ":" + ev.InputHash
			if key == lastKey && lastKey != "" {
				streak++
				endTurn = ev.TurnIndex
			} else {
				flushIdentical()
				lastKey = key
				lastTool = ev.ToolName
				lastStep = ev.StepID
				streak = 1
				startTurn = ev.TurnIndex
				endTurn = ev.TurnIndex
			}
		}
		flushIdentical()
	}

	// Detector B: repeated edits to the same file with ongoing failures.
	type fileLoop struct {
		count     int
		fails     int
		startTurn int
		endTurn   int
		stepID    string
	}
	fileEdits := make(map[string]*fileLoop)
	var lastEditedFile string

	for _, ev := range events {
		if ev.Kind == KindToolCall && isEditTool(ev.ToolName) {
			if p := extractFilePath(ev.ToolInput); p != "" {
				fl := fileEdits[p]
				if fl == nil {
					fl = &fileLoop{startTurn: ev.TurnIndex, stepID: ev.StepID}
					fileEdits[p] = fl
				}
				fl.count++
				fl.endTurn = ev.TurnIndex
				lastEditedFile = p
			}
		} else if (ev.Kind == KindToolResult || ev.Kind == KindShellCmd) && ev.IsError && lastEditedFile != "" {
			if fl := fileEdits[lastEditedFile]; fl != nil {
				fl.fails++
			}
		}
	}
	for path, fl := range fileEdits {
		if fl.count >= cfg.LoopRepeatThreshold && fl.fails >= cfg.LoopRepeatThreshold-1 {
			out = append(out, Anomaly{
				Kind:          AnomalyLoopThrashing,
				Severity:      "warning",
				StartTurn:     fl.startTurn,
				EndTurn:       fl.endTurn,
				ToolName:      "edit",
				Count:         fl.count,
				NearestStepID: fl.stepID,
				Evidence:      path,
				Summary:       fmt.Sprintf("file %s edited %d times with %d subsequent failures (turns %d..%d)", path, fl.count, fl.fails, fl.startTurn, fl.endTurn),
			})
		}
	}

	return out
}

// detectCacheCliffs catches single-turn cache_hit_ratio drops >= CacheCliffDrop
// or explicit agy-pcp prefix_drift events.
func detectCacheCliffs(events []BlackboxEvent, cfg DiagnoseOptions) []Anomaly {
	var out []Anomaly
	var prevRatio *float64
	var lastAction string

	for _, ev := range events {
		if ev.Kind == KindToolCall || ev.Kind == KindShellCmd || ev.Kind == KindStep {
			if ev.ToolName != "" {
				lastAction = ev.ToolName
				if p := extractFilePath(ev.ToolInput); p != "" {
					lastAction += "(" + p + ")"
				} else if ev.Command != "" {
					lastAction += "(" + truncateSummary(ev.Command, 48) + ")"
				}
			} else if ev.StepID != "" {
				lastAction = "step:" + ev.StepID
			}
		}

		if ev.Kind == KindPrefixDrift {
			out = append(out, Anomaly{
				Kind:          AnomalyCacheCliff,
				Severity:      "warning",
				StartTurn:     ev.TurnIndex,
				EndTurn:       ev.TurnIndex,
				NearestStepID: ev.StepID,
				Evidence:      lastAction,
				Summary:       fmt.Sprintf("agy-pcp prefix_drift (%s) at turn %d", ev.DivergenceCause, ev.TurnIndex),
			})
			if ev.CacheHitRatio != nil {
				r := *ev.CacheHitRatio
				prevRatio = &r
			}
			continue
		}

		if ev.Kind == KindUsage && ev.CacheHitRatio != nil {
			curr := *ev.CacheHitRatio
			if prevRatio != nil {
				drop := *prevRatio - curr
				if drop >= cfg.CacheCliffDrop {
					out = append(out, Anomaly{
						Kind:          AnomalyCacheCliff,
						Severity:      "critical",
						StartTurn:     ev.TurnIndex,
						EndTurn:       ev.TurnIndex,
						DropDelta:     drop,
						NearestStepID: ev.StepID,
						Evidence:      lastAction,
						Summary:       fmt.Sprintf("cache hit ratio dropped %.1f%% (%.1f%% -> %.1f%%) at turn %d", drop*100, *prevRatio*100, curr*100, ev.TurnIndex),
					})
				}
			}
			prevRatio = &curr
		}
	}
	return out
}

// detectTokenSpikes catches turns whose token consumption exceeds
// median * TokenSpikeMultiplier (and >= TokenSpikeMinTokens).
func detectTokenSpikes(events []BlackboxEvent, cfg DiagnoseOptions) []Anomaly {
	type turnStat struct {
		turn          int
		tokens        int64
		stepID        string
		biggestOutput int
		biggestTool   string
	}
	byTurn := make(map[int]*turnStat)
	var prevResultBytes int
	var prevResultTool string

	// Prefer transcript usage when present to avoid double-counting with agy_pcp.
	hasTranscriptUsage := false
	for _, ev := range events {
		if ev.Source == SourceTranscript && ev.Kind == KindUsage {
			hasTranscriptUsage = true
			break
		}
	}

	for _, ev := range events {
		if ev.Kind == KindToolResult || ev.Kind == KindShellCmd {
			if ev.OutputBytes > prevResultBytes {
				prevResultBytes = ev.OutputBytes
				prevResultTool = ev.ToolName
			}
		}
		if ev.Kind != KindUsage && ev.Kind != KindPrefixDrift {
			continue
		}
		if hasTranscriptUsage && ev.Source != SourceTranscript {
			continue
		}
		tok := ev.TotalTokens
		if tok == 0 {
			tok = ev.InputTokens + ev.OutputTokens
		}
		if tok <= 0 {
			continue
		}
		st := byTurn[ev.TurnIndex]
		if st == nil {
			st = &turnStat{turn: ev.TurnIndex, stepID: ev.StepID}
			byTurn[ev.TurnIndex] = st
		}
		st.tokens += tok
		if prevResultBytes > st.biggestOutput {
			st.biggestOutput = prevResultBytes
			st.biggestTool = prevResultTool
		}
		prevResultBytes = 0
		prevResultTool = ""
	}

	if len(byTurn) < 3 {
		return nil
	}

	vals := make([]int64, 0, len(byTurn))
	stats := make([]*turnStat, 0, len(byTurn))
	for _, st := range byTurn {
		vals = append(vals, st.tokens)
		stats = append(stats, st)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	median := float64(vals[len(vals)/2])
	if len(vals)%2 == 0 {
		median = float64(vals[len(vals)/2-1]+vals[len(vals)/2]) / 2.0
	}
	if median <= 0 {
		return nil
	}

	var out []Anomaly
	for _, st := range stats {
		ratio := float64(st.tokens) / median
		if ratio > cfg.TokenSpikeMultiplier && st.tokens >= cfg.TokenSpikeMinTokens {
			evid := ""
			if st.biggestOutput > 0 {
				evid = fmt.Sprintf("%s output %dB", st.biggestTool, st.biggestOutput)
			}
			out = append(out, Anomaly{
				Kind:          AnomalyTokenSpike,
				Severity:      "warning",
				StartTurn:     st.turn,
				EndTurn:       st.turn,
				SpikeRatio:    ratio,
				NearestStepID: st.stepID,
				Evidence:      evid,
				Summary:       fmt.Sprintf("turn %d consumed %d tokens (%.1fx session median %.0f)", st.turn, st.tokens, ratio, median),
			})
		}
	}
	return out
}

// detectFailedChains catches >= N consecutive failed tool_result or non-zero geminy shell commands.
func detectFailedChains(events []BlackboxEvent, cfg DiagnoseOptions) []Anomaly {
	var out []Anomaly
	var chainCodes []int
	var chainTools []string
	var startTurn, endTurn int
	var nearestStep string

	flush := func() {
		if len(chainTools) >= cfg.FailedChainThreshold {
			out = append(out, Anomaly{
				Kind:          AnomalyFailedChain,
				Severity:      "critical",
				StartTurn:     startTurn,
				EndTurn:       endTurn,
				Count:         len(chainTools),
				ExitCodes:     append([]int(nil), chainCodes...),
				NearestStepID: nearestStep,
				Evidence:      strings.Join(chainTools, " -> "),
				Summary:       fmt.Sprintf("%d consecutive failures (turns %d..%d)", len(chainTools), startTurn, endTurn),
			})
		}
		chainCodes = nil
		chainTools = nil
	}

	for _, ev := range events {
		if ev.Kind != KindToolResult && ev.Kind != KindShellCmd {
			continue
		}
		failed := ev.IsError || (ev.ExitCode != nil && *ev.ExitCode != 0)
		if failed {
			if len(chainTools) == 0 {
				startTurn = ev.TurnIndex
				nearestStep = ev.StepID
			}
			endTurn = ev.TurnIndex
			name := ev.ToolName
			if name == "" {
				name = ev.Kind
			}
			chainTools = append(chainTools, name)
			if ev.ExitCode != nil {
				chainCodes = append(chainCodes, *ev.ExitCode)
			}
		} else {
			flush()
		}
	}
	flush()
	return out
}

func isEditTool(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "edit") || strings.Contains(l, "write") || strings.Contains(l, "patch") || strings.Contains(l, "replace")
}

func extractFilePath(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	for _, k := range []string{"Path", "path", "file_path", "TargetFile", "target_file", "filename"} {
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
