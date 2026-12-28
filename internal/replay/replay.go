// Package replay records and stubs tool I/O for deterministic timeline replay.
package replay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewit/internal/causal"
	"rewit/internal/flock"
)

const (
	storeDirName   = ".rewit"
	toolIOFileName = "tool_io.jsonl"
)

// ErrStubMiss is returned in ModeStub when no recorded ToolIO matches the call.
var ErrStubMiss = errors.New("replay: stub miss (no recorded tool_io)")

// ToolIO captures the input and recorded output of a single tool invocation.
type ToolIO struct {
	ID        string                   `json:"id,omitempty"`
	StepID    string                   `json:"step_id,omitempty"`
	ToolName  string                   `json:"tool_name"`
	Input     string                   `json:"input"`
	Env       map[string]string        `json:"env,omitempty"`
	Output    string                   `json:"output"`
	ExitCode  int                      `json:"exit_code"`
	Duration  time.Duration            `json:"duration"`
	InputHash string                   `json:"input_hash,omitempty"`
	Stubbed   bool                     `json:"stubbed,omitempty"`
	Causality *causal.RuntimeCausality `json:"causality,omitempty"`
	CreatedAt time.Time                `json:"created_at,omitempty"`
}

// Mode controls whether a step executes live or replays from recorded ToolIO.
type Mode int

const (
	ModeRecord Mode = iota
	ModeStub
)

func (m Mode) String() string {
	switch m {
	case ModeRecord:
		return "record"
	case ModeStub:
		return "stub"
	default:
		return fmt.Sprintf("Mode(%d)", int(m))
	}
}

// Executor executes a live tool call and returns its output and exit code.
type Executor func(ctx context.Context, toolName, input string, env map[string]string) (output string, exitCode int, err error)

// FileStore persists recorded ToolIO entries in <workspaceRoot>/.rewit/tool_io.jsonl.
type FileStore struct {
	mu         sync.RWMutex
	Path       string
	entries    []ToolIO
	byStep     map[string][]int
	byStepHash map[string][]int
	byHash     map[string][]int
}

// NewFileStore opens or initializes a FileStore at <workspaceRoot>/.rewit/tool_io.jsonl.
func NewFileStore(workspaceRoot string) (*FileStore, error) {
	if workspaceRoot == "" {
		return nil, errors.New("replay: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("replay: resolve workspace root: %w", err)
	}
	fs := &FileStore{
		Path:       filepath.Join(absRoot, storeDirName, toolIOFileName),
		byStep:     make(map[string][]int),
		byStepHash: make(map[string][]int),
		byHash:     make(map[string][]int),
	}
	if err := fs.load(); err != nil {
		return nil, err
	}
	return fs, nil
}

// Record appends a ToolIO entry to tool_io.jsonl and updates the in-memory index.
func (s *FileStore) Record(rec ToolIO) (ToolIO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.ToolName == "" {
		return ToolIO{}, errors.New("replay: tool_name must be non-empty")
	}
	if rec.ID == "" {
		id, err := generateID("io")
		if err != nil {
			return ToolIO{}, err
		}
		rec.ID = id
	}
	if rec.InputHash == "" {
		rec.InputHash = HashInput(rec.ToolName, rec.Input)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}

	if err := s.writeEntry(rec); err != nil {
		return ToolIO{}, err
	}
	s.indexEntry(rec)
	return rec, nil
}

// ListByStep returns all recorded ToolIO entries for stepID in append order.
func (s *FileStore) ListByStep(stepID string) []ToolIO {
	s.mu.RLock()
	defer s.mu.RUnlock()

	idxs := s.byStep[stepID]
	out := make([]ToolIO, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, s.entries[idx])
	}
	return out
}

// ListAll returns all recorded ToolIO entries in append order.
func (s *FileStore) ListAll() []ToolIO {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]ToolIO, len(s.entries))
	copy(out, s.entries)
	return out
}

// Runner executes tool calls in ModeRecord (live + persist) or ModeStub (frozen stub replay).
// Individual steps can be marked live via SetLiveStep to support counterfactual replay do(X = x').
type Runner struct {
	mu        sync.Mutex
	store     *FileStore
	mode      Mode
	exec      Executor
	liveSteps map[string]bool
	cursors   map[string]int
}

// NewRunner creates a Runner with the given store, mode, and live executor.
func NewRunner(store *FileStore, mode Mode, exec Executor) *Runner {
	return &Runner{
		store:     store,
		mode:      mode,
		exec:      exec,
		liveSteps: make(map[string]bool),
		cursors:   make(map[string]int),
	}
}

// SetLiveStep marks stepID to bypass stubbing and execute live even in ModeStub.
func (r *Runner) SetLiveStep(stepID string, live bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if live {
		r.liveSteps[stepID] = true
	} else {
		delete(r.liveSteps, stepID)
	}
}

// Run executes or replays a single tool invocation for stepID.
func (r *Runner) Run(ctx context.Context, stepID, toolName, input string, env map[string]string) (ToolIO, error) {
	if r.store == nil {
		return ToolIO{}, errors.New("replay: runner store is nil")
	}

	r.mu.Lock()
	isLive := r.mode == ModeRecord || r.liveSteps[stepID]
	r.mu.Unlock()

	if !isLive {
		return r.replayStub(stepID, toolName, input)
	}

	if r.exec == nil {
		return ToolIO{}, errors.New("replay: live executor is nil")
	}

	start := time.Now()
	output, exitCode, execErr := r.exec(ctx, toolName, input, env)
	dur := time.Since(start)

	rec, recErr := r.store.Record(ToolIO{
		StepID:   stepID,
		ToolName: toolName,
		Input:    input,
		Env:      copyEnv(env),
		Output:   output,
		ExitCode: exitCode,
		Duration: dur,
	})
	if recErr != nil {
		return ToolIO{}, recErr
	}
	return rec, execErr
}

func (r *Runner) replayStub(stepID, toolName, input string) (ToolIO, error) {
	hash := HashInput(toolName, input)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.store.mu.RLock()
	defer r.store.mu.RUnlock()

	// Prefer exact (stepID, inputHash) match first, then fallback to global inputHash.
	if stepID != "" {
		key := stepHashKey(stepID, hash)
		if idxs := r.store.byStepHash[key]; len(idxs) > 0 {
			cur := r.cursors[key]
			if cur >= len(idxs) {
				cur = len(idxs) - 1
			}
			r.cursors[key] = cur + 1
			hit := r.store.entries[idxs[cur]]
			hit.Stubbed = true
			return hit, nil
		}
	}

	if idxs := r.store.byHash[hash]; len(idxs) > 0 {
		cur := r.cursors[hash]
		if cur >= len(idxs) {
			cur = len(idxs) - 1
		}
		r.cursors[hash] = cur + 1
		hit := r.store.entries[idxs[cur]]
		hit.Stubbed = true
		return hit, nil
	}

	return ToolIO{}, fmt.Errorf("%w: step=%q tool=%q", ErrStubMiss, stepID, toolName)
}

// ExecCommand returns an Executor that runs a shell command in workDir via zsh -c.
func ExecCommand(workDir string) Executor {
	return func(ctx context.Context, _ string, input string, env map[string]string) (string, int, error) {
		cmd := exec.CommandContext(ctx, "zsh", "-c", input)
		if workDir != "" {
			cmd.Dir = workDir
		}
		if len(env) > 0 {
			merged := os.Environ()
			for k, v := range env {
				merged = append(merged, k+"="+v)
			}
			cmd.Env = merged
		}
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		exitCode := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}
		return buf.String(), exitCode, err
	}
}

// HashInput returns a deterministic SHA-256 hex digest of (toolName, input).
func HashInput(toolName, input string) string {
	h := sha256.New()
	h.Write([]byte(toolName))
	h.Write([]byte{0})
	h.Write([]byte(input))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *FileStore) load() error {
	if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return flock.WithRLock(s.Path+".lock", func() error {
		f, err := os.Open(s.Path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("replay: open tool_io: %w", err)
		}
		defer f.Close()

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var rec ToolIO
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				return fmt.Errorf("replay: parse tool_io line %d: %w", lineNum, err)
			}
			if rec.InputHash == "" {
				rec.InputHash = HashInput(rec.ToolName, rec.Input)
			}
			s.indexEntry(rec)
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("replay: scan tool_io: %w", err)
		}
		return nil
	})
}

func (s *FileStore) writeEntry(rec ToolIO) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return fmt.Errorf("replay: create tool_io dir: %w", err)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("replay: marshal tool_io: %w", err)
	}
	data = append(data, '\n')

	return flock.WithLock(s.Path+".lock", func() error {
		f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("replay: open tool_io for append: %w", err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("replay: append tool_io: %w", err)
		}
		return f.Close()
	})
}

func (s *FileStore) indexEntry(rec ToolIO) {
	idx := len(s.entries)
	s.entries = append(s.entries, rec)
	if rec.StepID != "" {
		s.byStep[rec.StepID] = append(s.byStep[rec.StepID], idx)
		s.byStepHash[stepHashKey(rec.StepID, rec.InputHash)] = append(s.byStepHash[stepHashKey(rec.StepID, rec.InputHash)], idx)
	}
	s.byHash[rec.InputHash] = append(s.byHash[rec.InputHash], idx)
}

func stepHashKey(stepID, hash string) string {
	return stepID + ":" + hash
}

func copyEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

func generateID(prefix string) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("replay: generate id: %w", err)
	}
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(b[:])), nil
}
