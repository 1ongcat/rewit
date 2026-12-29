// Package blackbox implements a read-only, zero-LLM cross-agent flight recorder
// and session replay diff engine. It normalizes heterogeneous event streams
// (Antigravity transcripts, Grok/xAI JSONL, geminy --events, agy-pcp telemetry,
// and rewit DAG steps) into a unified timeline for deterministic anomaly
// diagnosis and cross-session trajectory comparison.
package blackbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"rewit/internal/telemetry"
)

// Event sources normalized into BlackboxEvent.
const (
	SourceTranscript = "transcript"
	SourceGeminy     = "geminy"
	SourceAgyPCP     = "agy_pcp"
	SourceRewitStep  = "rewit_step"
)

// Event kinds normalized into BlackboxEvent.
const (
	KindTurn        = "turn"
	KindToolCall    = "tool_call"
	KindToolResult  = "tool_result"
	KindUsage       = "usage"
	KindShellCmd    = "shell_cmd"
	KindPrefixDrift = "prefix_drift"
	KindStep        = "step"
)

// Detected transcript formats.
const (
	FormatUnknown     = "unknown"
	FormatAntigravity = "antigravity"
	FormatGrok        = "grok"
	FormatGeneric     = "generic"
)

// Anomaly kinds emitted by deterministic session diagnosis.
const (
	AnomalyLoopThrashing = "loop_thrashing"
	AnomalyCacheCliff    = "cache_cliff"
	AnomalyTokenSpike    = "token_spike"
	AnomalyFailedChain   = "failed_chain"
)

// BlackboxEvent is the canonical, source-agnostic timeline event.
type BlackboxEvent struct {
	Timestamp        time.Time      `json:"timestamp,omitempty"`
	MonotonicNs      int64          `json:"monotonic_ns,omitempty"`
	Source           string         `json:"source"`
	Kind             string         `json:"kind"`
	TurnIndex        int            `json:"turn_index"`
	Model            string         `json:"model,omitempty"`
	ToolName         string         `json:"tool_name,omitempty"`
	ToolInput        map[string]any `json:"tool_input,omitempty"`
	InputHash        string         `json:"input_hash,omitempty"`
	Command          string         `json:"command,omitempty"`
	CWD              string         `json:"cwd,omitempty"`
	DurationMs       int64          `json:"duration_ms,omitempty"`
	ExitCode         *int           `json:"exit_code,omitempty"`
	IsError          bool           `json:"is_error,omitempty"`
	OutputBytes      int            `json:"output_bytes,omitempty"`
	Summary          string         `json:"summary,omitempty"`
	InputTokens      int64          `json:"input_tokens,omitempty"`
	OutputTokens     int64          `json:"output_tokens,omitempty"`
	CacheReadTokens  int64          `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64          `json:"cache_write_tokens,omitempty"`
	TotalTokens      int64          `json:"total_tokens,omitempty"`
	CacheHitRatio    *float64       `json:"cache_hit_ratio,omitempty"`
	DivergenceCause  string         `json:"divergence_cause,omitempty"`
	StepID           string         `json:"step_id,omitempty"`
	Branch           string         `json:"branch,omitempty"`
	FilesTouched     []string       `json:"files_touched,omitempty"`
}

// TimelineSummary aggregates headline metrics across a SessionTimeline.
type TimelineSummary struct {
	Turns            int       `json:"turns"`
	ToolCalls        int       `json:"tool_calls"`
	ShellCommands    int       `json:"shell_commands"`
	Errors           int       `json:"errors"`
	Models           []string  `json:"models,omitempty"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	TokensPerTurn    float64   `json:"tokens_per_turn"`
	AvgCacheHitRatio float64   `json:"avg_cache_hit_ratio"`
	DurationMs       int64     `json:"duration_ms"`
	FirstAt          time.Time `json:"first_at,omitempty"`
	LastAt           time.Time `json:"last_at,omitempty"`
}

// Anomaly represents a deterministic, zero-LLM diagnostic finding in a session.
type Anomaly struct {
	Kind          string  `json:"kind"`
	Severity      string  `json:"severity"` // "warning" | "critical"
	StartTurn     int     `json:"start_turn"`
	EndTurn       int     `json:"end_turn"`
	Summary       string  `json:"summary"`
	ToolName      string  `json:"tool_name,omitempty"`
	Count         int     `json:"count,omitempty"`
	DropDelta     float64 `json:"drop_delta,omitempty"`
	SpikeRatio    float64 `json:"spike_ratio,omitempty"`
	ExitCodes     []int   `json:"exit_codes,omitempty"`
	NearestStepID string  `json:"nearest_step_id,omitempty"`
	Evidence      string  `json:"evidence,omitempty"`
}

// SessionTimeline is the unified, read-only blackbox view of one agent session.
type SessionTimeline struct {
	SessionPath    string          `json:"session_path,omitempty"`
	DetectedFormat string          `json:"detected_format,omitempty"`
	Sources        []string        `json:"sources,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
	Events         []BlackboxEvent `json:"events"`
	Summary        TimelineSummary `json:"summary"`
	Anomalies      []Anomaly       `json:"anomalies,omitempty"`
}

// HashInput returns a deterministic 12-hex-char SHA-256 fingerprint for a tool
// invocation or command so loop detection can match repeated calls without
// storing full raw payloads.
func HashInput(toolName string, input map[string]any, fallback string) string {
	h := sha256.New()
	h.Write([]byte(strings.TrimSpace(toolName)))
	h.Write([]byte{0})
	if len(input) > 0 {
		// Go's json.Marshal sorts map keys deterministically.
		if encoded, err := json.Marshal(input); err == nil {
			h.Write(encoded)
		} else {
			h.Write([]byte(fallback))
		}
	} else if fallback != "" {
		h.Write([]byte(fallback))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// ToAgentData exports the SessionTimeline into the OTel GenAI AgentData contract.
func (tl *SessionTimeline) ToAgentData(conversationID string) telemetry.AgentData {
	ad := telemetry.AgentData{
		ConversationID: conversationID,
		Agents: map[string]telemetry.AgentSpec{
			"rewit": {
				AgentType: "blackbox_timeline",
			},
		},
	}
	if tl == nil || len(tl.Events) == 0 {
		return ad
	}

	toolSet := make(map[string]bool)
	turnBuckets := make(map[int][]telemetry.TurnEvent)
	maxTurn := 0

	for _, ev := range tl.Events {
		if ev.ToolName != "" {
			toolSet[ev.ToolName] = true
		}
		tIdx := ev.TurnIndex
		if tIdx < 0 {
			tIdx = 0
		}
		if tIdx > maxTurn {
			maxTurn = tIdx
		}

		attrs := map[string]any{
			"source": ev.Source,
			"kind":   ev.Kind,
		}
		if ev.Model != "" {
			attrs["gen_ai.request.model"] = ev.Model
		}
		if ev.ToolName != "" {
			attrs["gen_ai.tool.name"] = ev.ToolName
		}
		if ev.InputHash != "" {
			attrs["input_hash"] = ev.InputHash
		}
		if ev.Command != "" {
			attrs["command"] = ev.Command
		}
		if ev.CWD != "" {
			attrs["cwd"] = ev.CWD
		}
		if ev.ExitCode != nil {
			attrs["exit_code"] = *ev.ExitCode
		}
		if ev.IsError {
			attrs["is_error"] = true
		}
		if ev.TotalTokens > 0 {
			attrs["gen_ai.usage.total_tokens"] = ev.TotalTokens
		}
		if ev.InputTokens > 0 {
			attrs["gen_ai.usage.input_tokens"] = ev.InputTokens
		}
		if ev.OutputTokens > 0 {
			attrs["gen_ai.usage.output_tokens"] = ev.OutputTokens
		}
		if ev.CacheReadTokens > 0 {
			attrs["gen_ai.usage.cache_read_tokens"] = ev.CacheReadTokens
		}
		if ev.CacheHitRatio != nil {
			attrs["cache_hit_ratio"] = *ev.CacheHitRatio
		}
		if ev.StepID != "" {
			attrs["rewit.step_id"] = ev.StepID
		}
		if ev.DivergenceCause != "" {
			attrs["divergence_cause"] = ev.DivergenceCause
		}
		if ev.Summary != "" {
			attrs["summary"] = ev.Summary
		}

		ts := ev.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		turnBuckets[tIdx] = append(turnBuckets[tIdx], telemetry.TurnEvent{
			Name:        fmt.Sprintf("%s.%s", ev.Source, ev.Kind),
			Timestamp:   ts,
			MonotonicNs: ev.MonotonicNs,
			Attributes:  attrs,
		})
	}

	var tools []string
	for t := range toolSet {
		tools = append(tools, t)
	}
	spec := ad.Agents["rewit"]
	spec.Tools = tools
	ad.Agents["rewit"] = spec

	for idx := 0; idx <= maxTurn; idx++ {
		evs := turnBuckets[idx]
		if len(evs) == 0 {
			continue
		}
		ad.Turns = append(ad.Turns, telemetry.AgentTurn{
			TurnID:    fmt.Sprintf("turn_%d", idx),
			TurnIndex: idx,
			Events:    evs,
		})
	}
	return ad
}

func intPtr(v int) *int {
	return &v
}

func float64Ptr(v float64) *float64 {
	return &v
}

func truncateSummary(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	cut := maxLen - 3
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
