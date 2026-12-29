package blackbox

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxScanLineBytes supports very large single-line tool outputs in JSONL transcripts.
const maxScanLineBytes = 16 * 1024 * 1024

// TranscriptResult holds events and metadata parsed from a single agent transcript file.
type TranscriptResult struct {
	Path           string
	DetectedFormat string
	Events         []BlackboxEvent
	Warnings       []string
}

// LoadTranscript streams and auto-detects an agent transcript JSONL file
// (Antigravity by default, Grok/xAI JSONL, or generic JSONL). Malformed or
// truncated lines are recorded as warnings rather than failing the whole session.
func LoadTranscript(path string) (TranscriptResult, error) {
	res := TranscriptResult{
		Path:           path,
		DetectedFormat: FormatUnknown,
	}
	f, err := os.Open(path)
	if err != nil {
		return res, fmt.Errorf("blackbox: open transcript %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxScanLineBytes)

	turnIdx := 0
	lineNum := 0
	pendingTools := make(map[string]string) // call_id -> tool_name
	var lastPendingTool string

	for scanner.Scan() {
		lineNum++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("transcript line %d: malformed JSON skipped", lineNum))
			continue
		}

		format := detectTranscriptLineFormat(obj)
		if (res.DetectedFormat == FormatUnknown || res.DetectedFormat == FormatGeneric) &&
			format != FormatUnknown && format != FormatGeneric {
			res.DetectedFormat = format
		} else if res.DetectedFormat == FormatUnknown && format != FormatUnknown {
			res.DetectedFormat = format
		}

		switch format {
		case FormatAntigravity:
			evs := parseAntigravityLine(obj, &turnIdx, &lastPendingTool)
			res.Events = append(res.Events, evs...)
		case FormatGrok:
			evs := parseGrokLine(obj, &turnIdx, pendingTools)
			res.Events = append(res.Events, evs...)
		default:
			evs := parseGenericLine(obj, &turnIdx)
			res.Events = append(res.Events, evs...)
		}
	}
	if err := scanner.Err(); err != nil {
		return res, fmt.Errorf("blackbox: scan transcript %s: %w", path, err)
	}
	if res.DetectedFormat == FormatUnknown && len(res.Events) > 0 {
		res.DetectedFormat = FormatGeneric
	}
	return res, nil
}

// DiscoverAntigravityTranscript locates the default Antigravity transcript.jsonl:
//  1. Exact match for convID (or ANTIGRAVITY_CONVERSATION_ID env var) under
//     ANTIGRAVITY_APP_DATA_DIR / ~/.gemini/antigravity-cli / ~/.gemini/antigravity.
//  2. Otherwise, the most recently modified transcript.jsonl across those brain dirs.
//
// Returns "" if no Antigravity transcript exists on this machine.
func DiscoverAntigravityTranscript(convID string) string {
	var baseDirs []string
	if envDir := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); envDir != "" {
		baseDirs = append(baseDirs, envDir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, rel := range []string{".gemini/antigravity-cli", ".gemini/antigravity"} {
			cand := filepath.Join(home, filepath.FromSlash(rel))
			dup := false
			for _, b := range baseDirs {
				if b == cand {
					dup = true
					break
				}
			}
			if !dup {
				baseDirs = append(baseDirs, cand)
			}
		}
	}

	targetConv := strings.TrimSpace(convID)
	if targetConv == "" {
		targetConv = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CONVERSATION_ID"))
	}
	if targetConv != "" {
		for _, base := range baseDirs {
			cand := filepath.Join(base, "brain", targetConv, ".system_generated", "logs", "transcript.jsonl")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}

	var bestPath string
	var bestMod time.Time
	for _, base := range baseDirs {
		pattern := filepath.Join(base, "brain", "*", ".system_generated", "logs", "transcript.jsonl")
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			st, err := os.Stat(m)
			if err != nil || st.IsDir() {
				continue
			}
			if bestPath == "" || st.ModTime().After(bestMod) {
				bestPath = m
				bestMod = st.ModTime()
			}
		}
	}
	return bestPath
}

// ResolveSessionRef resolves a session argument that may be a direct file path,
// "auto"/"latest" (newest Antigravity transcript), or a bare Antigravity conversation ID.
func ResolveSessionRef(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if s == "auto" || s == "latest" {
		if found := DiscoverAntigravityTranscript(""); found != "" {
			return found
		}
		return s
	}
	if _, err := os.Stat(s); err == nil {
		return s
	}
	if found := DiscoverAntigravityTranscript(s); found != "" {
		return found
	}
	return s
}

func detectTranscriptLineFormat(obj map[string]any) string {
	// Antigravity transcript.jsonl: has "source" in {"USER_EXPLICIT","MODEL","SYSTEM_SDK"} and "type" like "PLANNER_RESPONSE"/"USER_INPUT"/"GENERIC".
	if src := stringField(obj, "source"); src == "USER_EXPLICIT" || src == "MODEL" || src == "SYSTEM_SDK" {
		return FormatAntigravity
	}
	if typ := stringField(obj, "type"); typ == "PLANNER_RESPONSE" || typ == "USER_INPUT" || typ == "SYSTEM_MESSAGE" {
		return FormatAntigravity
	}

	// Grok / xAI OpenAI-compatible JSONL: model starts with "grok", or has "choices" / "tool_calls" / role=="tool".
	if model := strings.ToLower(stringField(obj, "model")); strings.HasPrefix(model, "grok") {
		return FormatGrok
	}
	if _, hasChoices := obj["choices"].([]any); hasChoices {
		return FormatGrok
	}
	if role := stringField(obj, "role"); role == "tool" || (role == "assistant" && obj["tool_calls"] != nil) {
		return FormatGrok
	}
	return FormatGeneric
}

func parseAntigravityLine(obj map[string]any, turnIdx *int, lastPendingTool *string) []BlackboxEvent {
	ts := parseTimestamp(obj, "created_at", "timestamp", "ts")
	src := stringField(obj, "source")
	typ := stringField(obj, "type")
	model := stringField(obj, "model")
	content := stringField(obj, "content")

	var out []BlackboxEvent

	switch {
	case typ == "USER_INPUT" || src == "USER_EXPLICIT":
		*turnIdx++
		*lastPendingTool = ""
		out = append(out, BlackboxEvent{
			Timestamp: ts,
			Source:    SourceTranscript,
			Kind:      KindTurn,
			TurnIndex: *turnIdx,
			Summary:   truncateSummary(content, 160),
		})
		return out

	case typ == "PLANNER_RESPONSE":
		if *turnIdx == 0 {
			*turnIdx = 1
		}
		inTok := int64Field(obj, "input_tokens")
		outTok := int64Field(obj, "output_tokens")
		cacheRead := int64Field(obj, "cache_read_tokens")
		cacheWrite := int64Field(obj, "cache_write_tokens")
		totalTok := int64Field(obj, "total_tokens")
		if totalTok == 0 {
			totalTok = inTok + outTok + cacheRead + cacheWrite
		}
		if inTok > 0 || outTok > 0 || cacheRead > 0 || totalTok > 0 {
			ev := BlackboxEvent{
				Timestamp:        ts,
				Source:           SourceTranscript,
				Kind:             KindUsage,
				TurnIndex:        *turnIdx,
				Model:            model,
				InputTokens:      inTok,
				OutputTokens:     outTok,
				CacheReadTokens:  cacheRead,
				CacheWriteTokens: cacheWrite,
				TotalTokens:      totalTok,
			}
			if denom := inTok + cacheRead; denom > 0 {
				ev.CacheHitRatio = float64Ptr(float64(cacheRead) / float64(denom))
			}
			out = append(out, ev)
		}

		if rawCalls, ok := obj["tool_calls"].([]any); ok {
			for _, rc := range rawCalls {
				cm, ok := rc.(map[string]any)
				if !ok {
					continue
				}
				name := stringField(cm, "name", "tool_name")
				if name == "" {
					continue
				}
				args := normalizeToolInput(cm["args"])
				if len(args) == 0 {
					args = normalizeToolInput(cm["input"])
				}
				*lastPendingTool = name
				out = append(out, BlackboxEvent{
					Timestamp: ts,
					Source:    SourceTranscript,
					Kind:      KindToolCall,
					TurnIndex: *turnIdx,
					Model:     model,
					ToolName:  name,
					ToolInput: args,
					InputHash: HashInput(name, args, ""),
				})
			}
		}
		return out

	case typ == "TOOL_RESULT" || (src == "MODEL" && typ == "GENERIC"):
		if *turnIdx == 0 {
			*turnIdx = 1
		}
		toolName := stringField(obj, "tool_name", "name")
		if toolName == "" {
			toolName = *lastPendingTool
		}
		isErr := boolField(obj, "is_error") || strings.EqualFold(stringField(obj, "status"), "ERROR") ||
			strings.EqualFold(stringField(obj, "status"), "FAILED") || detectErrorContent(content)
		var exitCode *int
		if ec, ok := optIntField(obj, "exit_code"); ok {
			exitCode = intPtr(ec)
			if ec != 0 {
				isErr = true
			}
		} else if ec, ok := extractExitCodeFromText(content); ok {
			exitCode = intPtr(ec)
			if ec != 0 {
				isErr = true
			}
		}
		out = append(out, BlackboxEvent{
			Timestamp:   ts,
			Source:      SourceTranscript,
			Kind:        KindToolResult,
			TurnIndex:   *turnIdx,
			ToolName:    toolName,
			ExitCode:    exitCode,
			IsError:     isErr,
			OutputBytes: len(content),
			Summary:     truncateSummary(content, 160),
		})
		return out
	}

	return out
}

func parseGrokLine(obj map[string]any, turnIdx *int, pendingTools map[string]string) []BlackboxEvent {
	ts := parseTimestamp(obj, "timestamp", "created_at", "created", "ts")
	model := stringField(obj, "model")

	// Unwrap chat completion envelope choices[0].message if present.
	msg := obj
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if m, ok := c0["message"].(map[string]any); ok {
				msg = m
			}
		}
	}

	role := stringField(msg, "role")
	var out []BlackboxEvent

	if role == "user" {
		*turnIdx++
		out = append(out, BlackboxEvent{
			Timestamp: ts,
			Source:    SourceTranscript,
			Kind:      KindTurn,
			TurnIndex: *turnIdx,
			Summary:   truncateSummary(extractTextContent(msg["content"]), 160),
		})
		return out
	}

	if *turnIdx == 0 {
		*turnIdx = 1
	}

	// Token usage (xAI / OpenAI chat completion schema).
	if usage, ok := obj["usage"].(map[string]any); ok {
		inTok := int64Field(usage, "prompt_tokens", "input_tokens")
		outTok := int64Field(usage, "completion_tokens", "output_tokens")
		cacheRead := int64Field(usage, "cached_tokens", "cache_read_tokens")
		if details, ok := usage["prompt_tokens_details"].(map[string]any); ok && cacheRead == 0 {
			cacheRead = int64Field(details, "cached_tokens")
		}
		totalTok := int64Field(usage, "total_tokens")
		if totalTok == 0 {
			totalTok = inTok + outTok
		}
		if totalTok > 0 {
			ev := BlackboxEvent{
				Timestamp:       ts,
				Source:          SourceTranscript,
				Kind:            KindUsage,
				TurnIndex:       *turnIdx,
				Model:           model,
				InputTokens:     inTok,
				OutputTokens:    outTok,
				CacheReadTokens: cacheRead,
				TotalTokens:     totalTok,
			}
			if inTok > 0 {
				ev.CacheHitRatio = float64Ptr(float64(cacheRead) / float64(inTok))
			}
			out = append(out, ev)
		}
	}

	// Tool calls in assistant message: tool_calls: [{id, type:"function", function:{name, arguments}}].
	if rawCalls, ok := msg["tool_calls"].([]any); ok {
		for _, rc := range rawCalls {
			cm, ok := rc.(map[string]any)
			if !ok {
				continue
			}
			callID := stringField(cm, "id")
			name := stringField(cm, "name", "tool_name")
			var rawArgs any = cm["arguments"]
			if fn, ok := cm["function"].(map[string]any); ok {
				if name == "" {
					name = stringField(fn, "name")
				}
				if fn["arguments"] != nil {
					rawArgs = fn["arguments"]
				}
			}
			if name == "" {
				continue
			}
			if callID != "" {
				pendingTools[callID] = name
			}
			input := normalizeToolInput(rawArgs)
			out = append(out, BlackboxEvent{
				Timestamp: ts,
				Source:    SourceTranscript,
				Kind:      KindToolCall,
				TurnIndex: *turnIdx,
				Model:     model,
				ToolName:  name,
				ToolInput: input,
				InputHash: HashInput(name, input, ""),
			})
		}
	}

	// Tool result message: role == "tool" with tool_call_id & content.
	if role == "tool" {
		callID := stringField(msg, "tool_call_id", "call_id", "id")
		name := stringField(msg, "name")
		if name == "" {
			name = pendingTools[callID]
		}
		text := extractTextContent(msg["content"])
		isErr := boolField(msg, "is_error") || detectErrorContent(text)
		var exitCode *int
		if ec, ok := optIntField(msg, "exit_code"); ok {
			exitCode = intPtr(ec)
			if ec != 0 {
				isErr = true
			}
		} else if ec, ok := extractExitCodeFromText(text); ok {
			exitCode = intPtr(ec)
			if ec != 0 {
				isErr = true
			}
		}
		out = append(out, BlackboxEvent{
			Timestamp:   ts,
			Source:      SourceTranscript,
			Kind:        KindToolResult,
			TurnIndex:   *turnIdx,
			ToolName:    name,
			ExitCode:    exitCode,
			IsError:     isErr,
			OutputBytes: len(text),
			Summary:     truncateSummary(text, 160),
		})
	}

	return out
}

func parseGenericLine(obj map[string]any, turnIdx *int) []BlackboxEvent {
	ts := parseTimestamp(obj, "timestamp", "created_at", "ts")
	var out []BlackboxEvent

	if role := stringField(obj, "role"); role == "user" {
		*turnIdx++
		out = append(out, BlackboxEvent{
			Timestamp: ts,
			Source:    SourceTranscript,
			Kind:      KindTurn,
			TurnIndex: *turnIdx,
			Summary:   truncateSummary(extractTextContent(obj["content"]), 160),
		})
		return out
	}

	if *turnIdx == 0 {
		*turnIdx = 1
	}

	if name := stringField(obj, "tool_name", "tool"); name != "" {
		input := normalizeToolInput(obj["tool_input"])
		if len(input) == 0 {
			input = normalizeToolInput(obj["input"])
		}
		if len(input) == 0 {
			input = normalizeToolInput(obj["args"])
		}
		out = append(out, BlackboxEvent{
			Timestamp: ts,
			Source:    SourceTranscript,
			Kind:      KindToolCall,
			TurnIndex: *turnIdx,
			ToolName:  name,
			ToolInput: input,
			InputHash: HashInput(name, input, ""),
		})
		if ec, ok := optIntField(obj, "exit_code"); ok {
			text := stringField(obj, "output", "result")
			out = append(out, BlackboxEvent{
				Timestamp:   ts,
				Source:      SourceTranscript,
				Kind:        KindToolResult,
				TurnIndex:   *turnIdx,
				ToolName:    name,
				ExitCode:    intPtr(ec),
				IsError:     ec != 0 || boolField(obj, "is_error"),
				OutputBytes: len(text),
				Summary:     truncateSummary(text, 160),
			})
		}
	}

	if u, ok := obj["usage"].(map[string]any); ok {
		inTok := int64Field(u, "input_tokens", "prompt_tokens")
		outTok := int64Field(u, "output_tokens", "completion_tokens")
		cacheRead := int64Field(u, "cache_read_tokens", "cached_tokens")
		totalTok := int64Field(u, "total_tokens")
		if totalTok == 0 {
			totalTok = inTok + outTok
		}
		if totalTok > 0 {
			ev := BlackboxEvent{
				Timestamp:       ts,
				Source:          SourceTranscript,
				Kind:            KindUsage,
				TurnIndex:       *turnIdx,
				Model:           stringField(obj, "model"),
				InputTokens:     inTok,
				OutputTokens:    outTok,
				CacheReadTokens: cacheRead,
				TotalTokens:     totalTok,
			}
			if inTok > 0 {
				ev.CacheHitRatio = float64Ptr(float64(cacheRead) / float64(inTok))
			}
			out = append(out, ev)
		}
	}

	return out
}

func normalizeToolInput(raw any) map[string]any {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
		out := make(map[string]any, len(v))
		for k, val := range v {
			// Antigravity transcript.jsonl sometimes JSON-encodes scalar arg strings twice.
			if s, ok := val.(string); ok && len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
				var unquoted string
				if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
					out[k] = unquoted
					continue
				}
			}
			out[k] = val
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil && len(m) > 0 {
			return m
		}
		return map[string]any{"raw": trimmed}
	default:
		return nil
	}
}

func extractTextContent(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t := stringField(m, "text", "content"); t != "" {
					parts = append(parts, t)
				}
			} else if s, ok := item.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func detectErrorContent(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "command exited with code ") && !strings.Contains(lower, "command exited with code 0")
}

func extractExitCodeFromText(s string) (int, bool) {
	const marker = "Command exited with code "
	idx := strings.Index(s, marker)
	if idx < 0 {
		return 0, false
	}
	rest := s[idx+len(marker):]
	var num int
	var found bool
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= '0' && c <= '9' {
			num = num*10 + int(c-'0')
			found = true
		} else {
			break
		}
	}
	return num, found
}

func parseTimestamp(obj map[string]any, keys ...string) time.Time {
	for _, k := range keys {
		raw, ok := obj[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return t.UTC()
			}
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t.UTC()
			}
		case float64:
			if v > 1e12 {
				return time.UnixMilli(int64(v)).UTC()
			}
			if v > 1e9 {
				return time.Unix(int64(v), 0).UTC()
			}
		}
	}
	return time.Time{}
}

func stringField(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func int64Field(obj map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := obj[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case int:
			return int64(v)
		}
	}
	return 0
}

func optIntField(obj map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		raw, ok := obj[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		case int64:
			return int(v), true
		}
	}
	return 0, false
}

func boolField(obj map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := obj[k].(bool); ok && v {
			return true
		}
	}
	return false
}
