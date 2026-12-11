// Package telemetry correlates rewit causal steps with read-only agy-pcp
// JSONL telemetry logs (token usage, LCP cache hit ratio, stability, and
// prefix divergence causes) without coupling into the proxy hot path.
package telemetry

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"rewit/internal/dag"
)

const (
	// EnvLogPath overrides the default agy-pcp telemetry JSONL file path.
	EnvLogPath = "AGY_PCP_TELEMETRY_LOG"

	defaultRelLogPath = ".local/state/agy-pcp/telemetry/telemetry.jsonl"
	defaultLookback   = 5 * time.Minute
	defaultGrace      = 2 * time.Second
)

// Usage mirrors the token accounting block emitted by agy-pcp telemetry.
type Usage struct {
	PromptTokens     int64 `json:"prompt_token_count"`
	CachedTokens     int64 `json:"cached_content_token_count"`
	CandidatesTokens int64 `json:"candidates_token_count"`
	ThoughtsTokens   int64 `json:"thoughts_token_count"`
	TotalTokens      int64 `json:"total_token_count"`
}

// Record represents a single JSONL line from agy-pcp's telemetry.jsonl.
type Record struct {
	Timestamp       time.Time `json:"timestamp"`
	SessionID       string    `json:"session_id"`
	Turn            int       `json:"turn"`
	Model           string    `json:"model"`
	Effort          string    `json:"effort,omitempty"`
	GitBranch       string    `json:"git_branch,omitempty"`
	CacheHitRatio   float64   `json:"cache_hit_ratio"`
	StabilityRatio  float64   `json:"stability_ratio"`
	LCPBytes        int64     `json:"lcp_bytes,omitempty"`
	DivergenceCause string    `json:"divergence_cause,omitempty"`
	Usage           Usage     `json:"usage"`
}

// Summary aggregates token usage and cache stability metrics across telemetry records.
type Summary struct {
	Turns            int            `json:"turns"`
	Models           []string       `json:"models,omitempty"`
	Sessions         []string       `json:"sessions,omitempty"`
	PromptTokens     int64          `json:"prompt_tokens"`
	CachedTokens     int64          `json:"cached_tokens"`
	CandidatesTokens int64          `json:"candidates_tokens"`
	ThoughtsTokens   int64          `json:"thoughts_tokens"`
	TotalTokens      int64          `json:"total_tokens"`
	CacheHitRatio    float64        `json:"cache_hit_ratio"`
	AvgStability     float64        `json:"avg_stability"`
	Divergences      map[string]int `json:"divergences,omitempty"`
	FirstAt          time.Time      `json:"first_at,omitempty"`
	LastAt           time.Time      `json:"last_at,omitempty"`
}

// StepTrace binds a single causal step to its correlated agy-pcp telemetry records.
type StepTrace struct {
	StepID    string   `json:"step_id"`
	Branch    string   `json:"branch"`
	Note      string   `json:"note,omitempty"`
	TraceID   string   `json:"trace_id,omitempty"`
	MatchedBy string   `json:"matched_by,omitempty"` // "trace_id" | "session" | "window"
	Summary   Summary  `json:"summary"`
	Records   []Record `json:"records,omitempty"`
}

// Report is the top-level correlation output across a causal timeline slice.
type Report struct {
	LogPath        string      `json:"log_path"`
	RecordsScanned int         `json:"records_scanned"`
	Steps          []StepTrace `json:"steps,omitempty"`
	Total          Summary     `json:"total"`
}

// CorrelateOptions controls how telemetry records are matched to causal steps.
type CorrelateOptions struct {
	IncludeRecords bool
	MatchGitBranch bool
	Lookback       time.Duration
	Grace          time.Duration
}

// DefaultLogPath resolves the agy-pcp telemetry JSONL path.
func DefaultLogPath() string {
	if env := strings.TrimSpace(os.Getenv(EnvLogPath)); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(defaultRelLogPath))
}

// Load reads agy-pcp telemetry records from path. Missing files return an empty slice and nil error.
func Load(path string) ([]Record, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("telemetry: open %s: %w", path, err)
	}
	defer f.Close()

	var records []Record
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// Skip partial or malformed lines written concurrently by the proxy.
			continue
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("telemetry: scan %s: %w", path, err)
	}
	return records, nil
}

// FormatTraceRef formats a canonical rewit trace reference for an agy-pcp session turn.
func FormatTraceRef(sessionID string, turn int) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	if turn > 0 {
		return fmt.Sprintf("pcp:%s#%d", sessionID, turn)
	}
	return "pcp:" + sessionID
}

// ParseTraceRef parses a trace reference such as "pcp:<session>#<turn>", "<session>#<turn>", or "pcp:<session>".
func ParseTraceRef(ref string) (sessionID string, turn int, ok bool) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return "", 0, false
	}
	s = strings.TrimPrefix(s, "pcp:")
	if idx := strings.LastIndex(s, "#"); idx >= 0 {
		sess := strings.TrimSpace(s[:idx])
		n, err := strconv.Atoi(strings.TrimSpace(s[idx+1:]))
		if sess != "" && err == nil && n > 0 {
			return sess, n, true
		}
	}
	return s, 0, s != ""
}

// LatestTraceRef returns the newest matching agy-pcp trace reference at or after since.
func LatestTraceRef(path string, since time.Time, gitBranch string) (string, bool) {
	records, err := Load(path)
	if err != nil || len(records) == 0 {
		return "", false
	}
	gitBranch = strings.TrimSpace(gitBranch)
	for i := len(records) - 1; i >= 0; i-- {
		rec := records[i]
		if !since.IsZero() && !rec.Timestamp.IsZero() && rec.Timestamp.Before(since) {
			continue
		}
		if gitBranch != "" && rec.GitBranch != "" && rec.GitBranch != gitBranch {
			continue
		}
		if ref := FormatTraceRef(rec.SessionID, rec.Turn); ref != "" {
			return ref, true
		}
	}
	return "", false
}

// ExtractGitBranch extracts the branch prefix from a rewit GitRef like "main@abc123-dirty".
func ExtractGitBranch(gitRef string) string {
	gitRef = strings.TrimSpace(gitRef)
	if gitRef == "" {
		return ""
	}
	if idx := strings.IndexByte(gitRef, '@'); idx > 0 {
		b := gitRef[:idx]
		if b != "detached" && b != "unknown" {
			return b
		}
	}
	return ""
}

// Summarize aggregates a slice of telemetry records.
func Summarize(records []Record) Summary {
	if len(records) == 0 {
		return Summary{}
	}
	var sum Summary
	sum.Turns = len(records)

	modelSet := make(map[string]bool)
	sessionSet := make(map[string]bool)
	var stabilityTotal float64
	var cacheRatioTotal float64

	for _, r := range records {
		if r.Model != "" {
			modelSet[r.Model] = true
		}
		if r.SessionID != "" {
			sessionSet[r.SessionID] = true
		}
		sum.PromptTokens += r.Usage.PromptTokens
		sum.CachedTokens += r.Usage.CachedTokens
		sum.CandidatesTokens += r.Usage.CandidatesTokens
		sum.ThoughtsTokens += r.Usage.ThoughtsTokens
		sum.TotalTokens += r.Usage.TotalTokens
		stabilityTotal += r.StabilityRatio
		cacheRatioTotal += r.CacheHitRatio

		if dc := strings.TrimSpace(r.DivergenceCause); dc != "" && dc != "none" {
			if sum.Divergences == nil {
				sum.Divergences = make(map[string]int)
			}
			sum.Divergences[dc]++
		}
		if !r.Timestamp.IsZero() {
			if sum.FirstAt.IsZero() || r.Timestamp.Before(sum.FirstAt) {
				sum.FirstAt = r.Timestamp
			}
			if sum.LastAt.IsZero() || r.Timestamp.After(sum.LastAt) {
				sum.LastAt = r.Timestamp
			}
		}
	}

	if sum.PromptTokens > 0 {
		sum.CacheHitRatio = float64(sum.CachedTokens) / float64(sum.PromptTokens)
	} else {
		sum.CacheHitRatio = cacheRatioTotal / float64(len(records))
	}
	sum.AvgStability = stabilityTotal / float64(len(records))

	for m := range modelSet {
		sum.Models = append(sum.Models, m)
	}
	sort.Strings(sum.Models)
	for s := range sessionSet {
		sum.Sessions = append(sum.Sessions, s)
	}
	sort.Strings(sum.Sessions)
	return sum
}

// CorrelateSteps maps telemetry records onto chronological causal steps and computes totals.
func CorrelateSteps(steps []dag.StepNode, records []Record, opts CorrelateOptions) Report {
	lookback := opts.Lookback
	if lookback <= 0 {
		lookback = defaultLookback
	}
	grace := opts.Grace
	if grace <= 0 {
		grace = defaultGrace
	}

	rep := Report{
		RecordsScanned: len(records),
		Steps:          make([]StepTrace, 0, len(steps)),
	}
	if len(steps) == 0 || len(records) == 0 {
		return rep
	}

	// Ensure chronological order for window boundaries.
	ordered := make([]dag.StepNode, len(steps))
	copy(ordered, steps)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
	})

	uniqueIndices := make(map[int]bool)
	var uniqueRecs []Record

	for i, step := range ordered {
		var winStart time.Time
		if i > 0 && !ordered[i-1].CreatedAt.IsZero() {
			winStart = ordered[i-1].CreatedAt
		} else if !step.CreatedAt.IsZero() {
			winStart = step.CreatedAt.Add(-lookback)
		}
		winEnd := step.CreatedAt.Add(grace)
		stepBranch := ""
		if opts.MatchGitBranch {
			stepBranch = ExtractGitBranch(step.GitRef)
		}

		matchedIdx, matchedBy := matchStepRecords(step, records, winStart, winEnd, stepBranch)
		matched := make([]Record, 0, len(matchedIdx))
		for _, idx := range matchedIdx {
			matched = append(matched, records[idx])
			if !uniqueIndices[idx] {
				uniqueIndices[idx] = true
				uniqueRecs = append(uniqueRecs, records[idx])
			}
		}

		st := StepTrace{
			StepID:    step.ID,
			Branch:    step.Branch,
			Note:      step.Note,
			TraceID:   step.TraceID,
			MatchedBy: matchedBy,
			Summary:   Summarize(matched),
		}
		if opts.IncludeRecords {
			st.Records = matched
		}
		rep.Steps = append(rep.Steps, st)
	}

	rep.Total = Summarize(uniqueRecs)
	return rep
}

func matchStepRecords(step dag.StepNode, records []Record, winStart, winEnd time.Time, gitBranch string) ([]int, string) {
	// 1. Explicit TraceID match.
	if sess, turn, ok := ParseTraceRef(step.TraceID); ok {
		var idx []int
		for i, r := range records {
			if r.SessionID != sess {
				continue
			}
			if turn > 0 && r.Turn != turn {
				continue
			}
			idx = append(idx, i)
		}
		if len(idx) > 0 {
			return idx, "trace_id"
		}
	}

	// 2. Explicit SessionID match within the step's time window.
	if strings.TrimSpace(step.SessionID) != "" {
		var idx []int
		for i, r := range records {
			if r.SessionID != step.SessionID {
				continue
			}
			if !inWindow(r.Timestamp, winStart, winEnd) {
				continue
			}
			idx = append(idx, i)
		}
		if len(idx) > 0 {
			return idx, "session"
		}
	}

	// 3. Time-window correlation (optionally scoped by git_branch).
	if !step.CreatedAt.IsZero() {
		var idx []int
		for i, r := range records {
			if !inWindow(r.Timestamp, winStart, winEnd) {
				continue
			}
			if gitBranch != "" && r.GitBranch != "" && r.GitBranch != gitBranch {
				continue
			}
			idx = append(idx, i)
		}
		if len(idx) > 0 {
			return idx, "window"
		}
	}
	return nil, ""
}

func inWindow(ts, start, end time.Time) bool {
	if ts.IsZero() {
		return false
	}
	if !start.IsZero() && ts.Before(start) {
		return false
	}
	if !end.IsZero() && ts.After(end) {
		return false
	}
	return true
}

// FormatText renders a concise human-readable telemetry report.
func FormatText(rep Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "log: %s (scanned=%d)\n", rep.LogPath, rep.RecordsScanned)
	if rep.Total.Turns == 0 {
		b.WriteString("no matching agy-pcp telemetry records found\n")
		return b.String()
	}
	fmt.Fprintf(&b, "total: turns=%d prompt=%d cached=%d (%.1f%%) out=%d thoughts=%d total=%d stability=%.1f%%\n",
		rep.Total.Turns,
		rep.Total.PromptTokens,
		rep.Total.CachedTokens,
		rep.Total.CacheHitRatio*100,
		rep.Total.CandidatesTokens,
		rep.Total.ThoughtsTokens,
		rep.Total.TotalTokens,
		rep.Total.AvgStability*100,
	)
	if len(rep.Total.Models) > 0 {
		fmt.Fprintf(&b, "models: %s\n", strings.Join(rep.Total.Models, ", "))
	}
	if len(rep.Total.Divergences) > 0 {
		keys := make([]string, 0, len(rep.Total.Divergences))
		for k := range rep.Total.Divergences {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, rep.Total.Divergences[k]))
		}
		fmt.Fprintf(&b, "divergences: %s\n", strings.Join(parts, ", "))
	}
	for _, st := range rep.Steps {
		if st.Summary.Turns == 0 {
			continue
		}
		note := st.Note
		if note == "" {
			note = "(no note)"
		}
		fmt.Fprintf(&b, "  %s [%s] via=%s turns=%d tokens=%d cache=%.1f%% %s\n",
			st.StepID, st.Branch, st.MatchedBy, st.Summary.Turns, st.Summary.TotalTokens, st.Summary.CacheHitRatio*100, note)
	}
	return b.String()
}
