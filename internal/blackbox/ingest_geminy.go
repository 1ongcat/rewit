package blackbox

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// GeminyResult holds parsed terminal events and warnings from a geminy --events JSONL stream.
type GeminyResult struct {
	Path     string
	Events   []BlackboxEvent
	Warnings []string
}

// LoadGeminyEvents reads a `geminy attach --events` JSONL stream and extracts
// shell command completions, OSC 133 exit codes, CWD transitions, and durations.
func LoadGeminyEvents(path string) (GeminyResult, error) {
	res := GeminyResult{Path: path}
	f, err := os.Open(path)
	if err != nil {
		return res, fmt.Errorf("blackbox: open geminy events %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxScanLineBytes)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("geminy line %d: malformed JSON skipped", lineNum))
			continue
		}
		if ev, ok := parseGeminyEvent(obj); ok {
			res.Events = append(res.Events, ev)
		}
	}
	if err := scanner.Err(); err != nil {
		return res, fmt.Errorf("blackbox: scan geminy events %s: %w", path, err)
	}
	return res, nil
}

func parseGeminyEvent(obj map[string]any) (BlackboxEvent, bool) {
	ts := parseTimestamp(obj, "timestamp", "ts", "ts_ms", "timestamp_ms", "created_at")
	monoNs := int64Field(obj, "monotonic_ns")
	evType := strings.ToLower(stringField(obj, "type", "event", "kind"))

	// Unwrap optional nested payload/data envelope.
	inner := obj
	if d, ok := obj["data"].(map[string]any); ok {
		inner = d
	} else if p, ok := obj["payload"].(map[string]any); ok {
		inner = p
	}
	if ts.IsZero() {
		ts = parseTimestamp(inner, "timestamp", "ts", "ts_ms", "timestamp_ms", "created_at")
	}

	cmd := stringField(inner, "command", "cmd", "command_line")
	if cmd == "" {
		cmd = stringField(obj, "command", "cmd", "command_line")
	}
	cwd := stringField(inner, "cwd", "dir")
	if cwd == "" {
		cwd = stringField(obj, "cwd", "dir")
	}
	durationMs := int64Field(inner, "duration_ms", "elapsed_ms")
	if durationMs == 0 {
		durationMs = int64Field(obj, "duration_ms", "elapsed_ms")
	}
	ec, hasEC := optIntField(inner, "exit_code", "exitCode", "status_code")
	if !hasEC {
		ec, hasEC = optIntField(obj, "exit_code", "exitCode", "status_code")
	}
	output := stringField(inner, "output", "text", "stdout", "stderr")
	if output == "" {
		output = stringField(obj, "output", "text")
	}

	// Keep command / OSC 133 completion / error events; skip pure screen-resize or heartbeat noise.
	isCmdEvent := cmd != "" || hasEC ||
		evType == "cmd_done" || evType == "command_done" || evType == "command_finished" ||
		evType == "exec" || evType == "shell_cmd" || evType == "osc133"
	if !isCmdEvent {
		return BlackboxEvent{}, false
	}

	var exitCode *int
	isErr := boolField(inner, "is_error") || boolField(obj, "is_error")
	if hasEC {
		exitCode = intPtr(ec)
		if ec != 0 {
			isErr = true
		}
	}

	toolInput := make(map[string]any)
	if cmd != "" {
		toolInput["command"] = cmd
	}
	if cwd != "" {
		toolInput["cwd"] = cwd
	}
	if len(toolInput) == 0 {
		toolInput = nil
	}

	summary := cmd
	if summary == "" {
		summary = truncateSummary(output, 160)
	}

	return BlackboxEvent{
		Timestamp:   ts,
		MonotonicNs: monoNs,
		Source:      SourceGeminy,
		Kind:        KindShellCmd,
		ToolName:    "geminy_shell",
		ToolInput:   toolInput,
		InputHash:   HashInput("geminy_shell", toolInput, cmd),
		Command:     cmd,
		CWD:         cwd,
		DurationMs:  durationMs,
		ExitCode:    exitCode,
		IsError:     isErr,
		OutputBytes: len(output),
		Summary:     truncateSummary(summary, 160),
	}, true
}
