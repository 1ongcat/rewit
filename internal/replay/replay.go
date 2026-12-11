// Package replay records and stubs tool I/O for deterministic timeline replay.
package replay

import "time"

// ToolIO captures the input and recorded output of a single tool invocation.
type ToolIO struct {
	ToolName string        `json:"tool_name"`
	Input    string        `json:"input"`
	Output   string        `json:"output"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
}

// Mode controls whether a step executes live or replays from recorded ToolIO.
type Mode int

const (
	ModeRecord Mode = iota
	ModeStub
)
