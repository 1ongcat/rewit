// Package causal parses runtime causality traces emitted by librewit_trace.dylib
// and computes First Divergence diffs between two executions.
package causal

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FileAccess records a file opened for reading or writing during execution.
type FileAccess struct {
	Path      string `json:"path"`
	Workspace bool   `json:"workspace,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Missing   bool   `json:"missing,omitempty"`
}

// EnvAccess records an environment variable actually queried via getenv(3).
// Values are stored as FNV-1a 64-bit hashes to avoid leaking secrets.
type EnvAccess struct {
	Name    string `json:"name"`
	Present bool   `json:"present"`
	ValHash string `json:"val_hash,omitempty"`
}

// RuntimeCausality summarizes deduplicated runtime inputs and side effects
// observed during a single command execution.
type RuntimeCausality struct {
	FilesRead    []FileAccess `json:"files_read,omitempty"`
	FilesWritten []FileAccess `json:"files_written,omitempty"`
	EnvRead      []EnvAccess  `json:"env_read,omitempty"`
	Subprocesses []string     `json:"subprocesses,omitempty"`
	NetConnects  []string     `json:"net_connects,omitempty"`
	EventCount   int          `json:"event_count,omitempty"`
}

// Divergence describes a single causal difference between two executions.
type Divergence struct {
	Kind    string `json:"kind"` // env | file_read | subprocess | net
	Key     string `json:"key"`
	Left    string `json:"left,omitempty"`
	Right   string `json:"right,omitempty"`
	Summary string `json:"summary"`
}

// CausalityDiff compares two RuntimeCausality traces and highlights the first
// actionable divergence.
type CausalityDiff struct {
	FirstDivergence *Divergence  `json:"first_divergence,omitempty"`
	EnvDiffs        []Divergence `json:"env_diffs,omitempty"`
	FileReadDiffs   []Divergence `json:"file_read_diffs,omitempty"`
	SubprocessDiffs []Divergence `json:"subprocess_diffs,omitempty"`
	NetDiffs        []Divergence `json:"net_diffs,omitempty"`
}

type rawEvent struct {
	Kind    string `json:"k"`
	Op      string `json:"op,omitempty"`
	Path    string `json:"p,omitempty"`
	Name    string `json:"n,omitempty"`
	Present bool   `json:"ok,omitempty"`
	ValHash string `json:"vh,omitempty"`
	Addr    string `json:"a,omitempty"`
}

// FindTraceLib locates librewit_trace.dylib using override, REWIT_TRACE_LIB,
// ~/.local/libexec/rewit/librewit_trace.dylib, or paths adjacent to the binary.
func FindTraceLib(override string) (string, error) {
	var candidates []string
	if strings.TrimSpace(override) != "" {
		candidates = append(candidates, strings.TrimSpace(override))
	}
	if envPath := strings.TrimSpace(os.Getenv("REWIT_TRACE_LIB")); envPath != "" {
		candidates = append(candidates, envPath)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "libexec", "rewit", "librewit_trace.dylib"))
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "librewit_trace.dylib"),
			filepath.Join(exeDir, "..", "libexec", "rewit", "librewit_trace.dylib"),
		)
	}

	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			abs, err := filepath.Abs(p)
			if err == nil {
				return abs, nil
			}
			return p, nil
		}
	}
	return "", errors.New("causal: librewit_trace.dylib not found (run `just install` or set REWIT_TRACE_LIB)")
}

// ParseTraceFile parses an NDJSON trace file emitted by librewit_trace.dylib,
// normalizes paths relative to workspaceRoot, and hashes workspace read files.
func ParseTraceFile(tracePath, workspaceRoot string) (*RuntimeCausality, error) {
	f, err := os.Open(tracePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &RuntimeCausality{}, nil
		}
		return nil, fmt.Errorf("causal: open trace %s: %w", tracePath, err)
	}
	defer func() { _ = f.Close() }()

	var absRoot, resolvedRoot string
	if workspaceRoot != "" {
		if a, err := filepath.Abs(workspaceRoot); err == nil {
			absRoot = filepath.Clean(a)
			if r, err := filepath.EvalSymlinks(absRoot); err == nil {
				resolvedRoot = filepath.Clean(r)
			}
		}
	}

	reads := make(map[string]FileAccess)
	writes := make(map[string]FileAccess)
	envs := make(map[string]EnvAccess)
	spawns := make(map[string]bool)
	nets := make(map[string]bool)
	eventCount := 0

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev rawEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		eventCount++

		switch ev.Kind {
		case "f":
			if ev.Path == "" {
				continue
			}
			fa, skip := normalizeFileAccess(ev.Path, absRoot, resolvedRoot, ev.Op == "r")
			if skip {
				continue
			}
			if ev.Op == "w" {
				writes[fa.Path] = fa
			} else {
				if _, exists := reads[fa.Path]; !exists {
					reads[fa.Path] = fa
				}
			}
		case "e":
			if ev.Name == "" {
				continue
			}
			envs[ev.Name] = EnvAccess{
				Name:    ev.Name,
				Present: ev.Present,
				ValHash: ev.ValHash,
			}
		case "s":
			if ev.Path != "" {
				spawns[ev.Path] = true
			}
		case "n":
			if ev.Addr != "" {
				nets[ev.Addr] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("causal: read trace %s: %w", tracePath, err)
	}

	rc := &RuntimeCausality{EventCount: eventCount}
	for _, fa := range reads {
		rc.FilesRead = append(rc.FilesRead, fa)
	}
	sort.Slice(rc.FilesRead, func(i, j int) bool { return rc.FilesRead[i].Path < rc.FilesRead[j].Path })

	for _, fa := range writes {
		rc.FilesWritten = append(rc.FilesWritten, fa)
	}
	sort.Slice(rc.FilesWritten, func(i, j int) bool { return rc.FilesWritten[i].Path < rc.FilesWritten[j].Path })

	for _, ea := range envs {
		rc.EnvRead = append(rc.EnvRead, ea)
	}
	sort.Slice(rc.EnvRead, func(i, j int) bool { return rc.EnvRead[i].Name < rc.EnvRead[j].Name })

	for s := range spawns {
		rc.Subprocesses = append(rc.Subprocesses, s)
	}
	sort.Strings(rc.Subprocesses)

	for n := range nets {
		rc.NetConnects = append(rc.NetConnects, n)
	}
	sort.Strings(rc.NetConnects)

	return rc, nil
}

func normalizeFileAccess(rawPath, absRoot, resolvedRoot string, computeHash bool) (FileAccess, bool) {
	cleaned := filepath.Clean(rawPath)
	resolved := cleaned
	if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}

	inWorkspace := false
	relPath := cleaned
	for _, root := range []string{resolvedRoot, absRoot} {
		if root == "" {
			continue
		}
		for _, cand := range []string{resolved, cleaned} {
			if cand == root {
				return FileAccess{}, true // root dir itself
			}
			prefix := root + string(filepath.Separator)
			if strings.HasPrefix(cand, prefix) {
				rel := filepath.ToSlash(strings.TrimPrefix(cand, prefix))
				if rel == ".git" || strings.HasPrefix(rel, ".git/") || rel == ".rewit" || strings.HasPrefix(rel, ".rewit/") {
					return FileAccess{}, true
				}
				inWorkspace = true
				relPath = rel
				break
			}
		}
		if inWorkspace {
			break
		}
	}

	fa := FileAccess{
		Path:      relPath,
		Workspace: inWorkspace,
	}
	if computeHash && inWorkspace {
		fi, err := os.Stat(cleaned)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fa.Missing = true
			}
		} else if fi.Mode().IsRegular() {
			if h, err := hashFile(cleaned); err == nil {
				fa.SHA256 = h
			}
		} else if fi.IsDir() {
			return FileAccess{}, true // directory open (e.g., readdir), not file content read
		}
	}
	return fa, false
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Compare diffs two RuntimeCausality snapshots and selects the highest-signal
// FirstDivergence (env -> file_read -> subprocess -> net).
func Compare(left, right *RuntimeCausality) *CausalityDiff {
	if left == nil && right == nil {
		return nil
	}
	if left == nil {
		left = &RuntimeCausality{}
	}
	if right == nil {
		right = &RuntimeCausality{}
	}

	out := &CausalityDiff{}

	// 1. Compare queried env vars.
	lEnv := make(map[string]EnvAccess, len(left.EnvRead))
	rEnv := make(map[string]EnvAccess, len(right.EnvRead))
	envKeys := make(map[string]bool)
	for _, e := range left.EnvRead {
		lEnv[e.Name] = e
		envKeys[e.Name] = true
	}
	for _, e := range right.EnvRead {
		rEnv[e.Name] = e
		envKeys[e.Name] = true
	}
	for _, k := range sortedKeys(envKeys) {
		le, lOK := lEnv[k]
		re, rOK := rEnv[k]
		if lOK && rOK {
			if le.Present != re.Present || le.ValHash != re.ValHash {
				d := Divergence{
					Kind:    "env",
					Key:     k,
					Left:    formatEnv(le),
					Right:   formatEnv(re),
					Summary: fmt.Sprintf("env %s differed (%s -> %s)", k, formatEnv(le), formatEnv(re)),
				}
				out.EnvDiffs = append(out.EnvDiffs, d)
			}
		} else if lOK && le.Present {
			d := Divergence{
				Kind:    "env",
				Key:     k,
				Left:    formatEnv(le),
				Right:   "<not queried>",
				Summary: fmt.Sprintf("env %s only queried on left (%s)", k, formatEnv(le)),
			}
			out.EnvDiffs = append(out.EnvDiffs, d)
		} else if rOK && re.Present {
			d := Divergence{
				Kind:    "env",
				Key:     k,
				Left:    "<not queried>",
				Right:   formatEnv(re),
				Summary: fmt.Sprintf("env %s only queried on right (%s)", k, formatEnv(re)),
			}
			out.EnvDiffs = append(out.EnvDiffs, d)
		}
	}

	// 2. Compare files read.
	lFile := make(map[string]FileAccess, len(left.FilesRead))
	rFile := make(map[string]FileAccess, len(right.FilesRead))
	fileKeys := make(map[string]bool)
	for _, f := range left.FilesRead {
		lFile[f.Path] = f
		fileKeys[f.Path] = true
	}
	for _, f := range right.FilesRead {
		rFile[f.Path] = f
		fileKeys[f.Path] = true
	}
	for _, p := range sortedKeys(fileKeys) {
		lf, lOK := lFile[p]
		rf, rOK := rFile[p]
		switch {
		case lOK && !rOK:
			out.FileReadDiffs = append(out.FileReadDiffs, Divergence{
				Kind:    "file_read",
				Key:     p,
				Left:    formatFile(lf),
				Right:   "<not read>",
				Summary: fmt.Sprintf("file %s only read on left", p),
			})
		case !lOK && rOK:
			out.FileReadDiffs = append(out.FileReadDiffs, Divergence{
				Kind:    "file_read",
				Key:     p,
				Left:    "<not read>",
				Right:   formatFile(rf),
				Summary: fmt.Sprintf("file %s only read on right", p),
			})
		case lf.SHA256 != rf.SHA256 || lf.Missing != rf.Missing:
			out.FileReadDiffs = append(out.FileReadDiffs, Divergence{
				Kind:    "file_read",
				Key:     p,
				Left:    formatFile(lf),
				Right:   formatFile(rf),
				Summary: fmt.Sprintf("file %s read with different content (%s -> %s)", p, formatFile(lf), formatFile(rf)),
			})
		}
	}

	// 3. Compare subprocesses.
	out.SubprocessDiffs = diffStringSet("subprocess", left.Subprocesses, right.Subprocesses)

	// 4. Compare network/unix connects.
	out.NetDiffs = diffStringSet("net", left.NetConnects, right.NetConnects)

	// Select FirstDivergence by causal priority: env -> file_read -> subprocess -> net.
	switch {
	case len(out.EnvDiffs) > 0:
		d := out.EnvDiffs[0]
		out.FirstDivergence = &d
	case len(out.FileReadDiffs) > 0:
		d := out.FileReadDiffs[0]
		out.FirstDivergence = &d
	case len(out.SubprocessDiffs) > 0:
		d := out.SubprocessDiffs[0]
		out.FirstDivergence = &d
	case len(out.NetDiffs) > 0:
		d := out.NetDiffs[0]
		out.FirstDivergence = &d
	}

	return out
}

func diffStringSet(kind string, left, right []string) []Divergence {
	lSet := make(map[string]bool, len(left))
	rSet := make(map[string]bool, len(right))
	all := make(map[string]bool, len(left)+len(right))
	for _, s := range left {
		lSet[s] = true
		all[s] = true
	}
	for _, s := range right {
		rSet[s] = true
		all[s] = true
	}
	var diffs []Divergence
	for _, k := range sortedKeys(all) {
		if lSet[k] && !rSet[k] {
			diffs = append(diffs, Divergence{
				Kind:    kind,
				Key:     k,
				Left:    "present",
				Right:   "absent",
				Summary: fmt.Sprintf("%s %s only on left", kind, k),
			})
		} else if !lSet[k] && rSet[k] {
			diffs = append(diffs, Divergence{
				Kind:    kind,
				Key:     k,
				Left:    "absent",
				Right:   "present",
				Summary: fmt.Sprintf("%s %s only on right", kind, k),
			})
		}
	}
	return diffs
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatEnv(e EnvAccess) string {
	if !e.Present {
		return "<unset>"
	}
	if len(e.ValHash) > 8 {
		return "hash:" + e.ValHash[:8]
	}
	return "hash:" + e.ValHash
}

func formatFile(f FileAccess) string {
	if f.Missing {
		return "<missing>"
	}
	if len(f.SHA256) > 8 {
		return "sha256:" + f.SHA256[:8]
	}
	if f.SHA256 != "" {
		return "sha256:" + f.SHA256
	}
	return "read"
}
