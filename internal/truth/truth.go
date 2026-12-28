// Package truth handles epistemic claim provenance, invalidation, and snapshot GC.
package truth

import (
	"bufio"
	"crypto/rand"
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
	"sync"
	"time"

	"rewit/internal/causal"
	"rewit/internal/dag"
	"rewit/internal/flock"
	"rewit/internal/snapshot"
	"rewit/internal/xnu"
)

const (
	storeDirName    = ".rewit"
	claimsFileName  = "claims.jsonl"
	lessonsFileName = "lessons.md"
)

// ErrNotFound is returned when a requested claim ID does not exist.
var ErrNotFound = errors.New("truth: claim not found")

// ClaimStatus represents the validity state of a recorded epistemic claim.
type ClaimStatus string

const (
	ClaimActive     ClaimStatus = "active"
	ClaimStale      ClaimStatus = "stale"
	ClaimSuperseded ClaimStatus = "superseded"
)

// FileEvidence binds a claim to the exact content state of a workspace file
// at the time the claim was recorded.
type FileEvidence struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}

// EvidenceFromCausality converts workspace files read during a traced execution
// into FileEvidence entries so ReconcileWithSnapshots automatically invalidates
// the claim if any runtime dependency drifts.
func EvidenceFromCausality(rc *causal.RuntimeCausality) []FileEvidence {
	if rc == nil || len(rc.FilesRead) == 0 {
		return nil
	}
	ev := make([]FileEvidence, 0, len(rc.FilesRead))
	for _, f := range rc.FilesRead {
		if !f.Workspace || f.Path == "" {
			continue
		}
		ev = append(ev, FileEvidence{
			Path:    f.Path,
			SHA256:  f.SHA256,
			Missing: f.Missing,
		})
	}
	return ev
}

// Claim binds a derived fact or memory to the causal step that produced it.
type Claim struct {
	ID           string         `json:"id"`
	StepID       string         `json:"step_id"`
	SnapshotID   string         `json:"snapshot_id,omitempty"`
	Branch       string         `json:"branch,omitempty"`
	Summary      string         `json:"summary"`
	Status       ClaimStatus    `json:"status"`
	Pinned       bool           `json:"pinned,omitempty"`
	Tags         []string       `json:"tags,omitempty"`
	Evidence     []FileEvidence `json:"evidence,omitempty"`
	SupersedesID string         `json:"supersedes_id,omitempty"`
	Reason       string         `json:"reason,omitempty"`
	CreatedAt    time.Time      `json:"created_at,omitempty"`
	UpdatedAt    time.Time      `json:"updated_at,omitempty"`
}

// ReconcileReport summarizes causal truth maintenance updates.
type ReconcileReport struct {
	HeadID       string              `json:"head_id"`
	Active       int                 `json:"active"`
	Stale        int                 `json:"stale"`
	Superseded   int                 `json:"superseded"`
	UpdatedIDs   []string            `json:"updated_ids,omitempty"`
	DriftedPaths map[string][]string `json:"drifted_paths,omitempty"`
}

// GCOptions configures reachability-based snapshot garbage collection.
type GCOptions struct {
	KeepActiveOnly bool
	KeepBranches   []string
	DryRun         bool
	ArchiveDir     string
}

// GCReport summarizes snapshot reachability and cleanup results.
type GCReport struct {
	Reachable []string `json:"reachable,omitempty"`
	Collected []string `json:"collected,omitempty"`
	Archived  []string `json:"archived,omitempty"`
	DryRun    bool     `json:"dry_run"`
}

// FileStore persists epistemic claims in <workspaceRoot>/.rewit/claims.jsonl.
type FileStore struct {
	mu     sync.RWMutex
	Path   string
	claims map[string]Claim
	order  []string
}

// NewFileStore opens or initializes a FileStore at <workspaceRoot>/.rewit/claims.jsonl.
func NewFileStore(workspaceRoot string) (*FileStore, error) {
	if workspaceRoot == "" {
		return nil, errors.New("truth: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("truth: resolve workspace root: %w", err)
	}
	fs := &FileStore{
		Path:   filepath.Join(absRoot, storeDirName, claimsFileName),
		claims: make(map[string]Claim),
	}
	if err := fs.load(); err != nil {
		return nil, err
	}
	return fs, nil
}

// Add records a new epistemic claim (defaulting Status to ClaimActive).
func (s *FileStore) Add(c Claim) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if c.StepID == "" && !c.Pinned {
		return Claim{}, errors.New("truth: step_id must be non-empty")
	}
	if strings.TrimSpace(c.Summary) == "" {
		return Claim{}, errors.New("truth: summary must be non-empty")
	}
	if c.ID == "" {
		id, err := generateID("claim")
		if err != nil {
			return Claim{}, err
		}
		c.ID = id
	}
	if _, exists := s.claims[c.ID]; exists {
		return Claim{}, fmt.Errorf("truth: duplicate claim id %s", c.ID)
	}
	if c.Status == "" {
		c.Status = ClaimActive
	}
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}

	if err := s.writeRecord(c); err != nil {
		return Claim{}, err
	}
	s.applyRecord(c)
	return c, nil
}

// Get returns the claim identified by id.
func (s *FileStore) Get(id string) (Claim, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	c, ok := s.claims[id]
	if !ok {
		return Claim{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return c, nil
}

// List returns recorded claims in creation order, optionally filtered by status.
func (s *FileStore) List(status ClaimStatus) []Claim {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []Claim
	for _, id := range s.order {
		c := s.claims[id]
		if status != "" && c.Status != status {
			continue
		}
		out = append(out, c)
	}
	return out
}

// SetPinned updates the pinned flag on a claim. Pinning a stale claim
// reactivates it so it persists across commits, rewinds, and branch switches.
func (s *FileStore) SetPinned(id string, pinned bool) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.claims[id]
	if !ok {
		return Claim{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	c.Pinned = pinned
	if pinned && c.Status == ClaimStale {
		c.Status = ClaimActive
		c.Reason = "pinned lesson"
	}
	c.UpdatedAt = time.Now().UTC()

	if err := s.writeRecord(c); err != nil {
		return Claim{}, err
	}
	s.applyRecord(c)
	return c, nil
}

// PinnedClaims returns active pinned claims in creation order.
func (s *FileStore) PinnedClaims() []Claim {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []Claim
	for _, id := range s.order {
		c := s.claims[id]
		if c.Pinned && c.Status == ClaimActive {
			out = append(out, c)
		}
	}
	return out
}

// FormatLessonsMarkdown renders active pinned claims as a concise Markdown list
// suitable for cross-commit agent context.
func (s *FileStore) FormatLessonsMarkdown() string {
	pinned := s.PinnedClaims()
	if len(pinned) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# rewit Lessons\n\n")
	for _, c := range pinned {
		fmt.Fprintf(&b, "- **[%s]** %s", c.ID, c.Summary)
		if len(c.Tags) > 0 {
			fmt.Fprintf(&b, " _(tags: %s)_", strings.Join(c.Tags, ", "))
		}
		if c.StepID != "" {
			fmt.Fprintf(&b, " _(step: %s)_", c.StepID)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// SyncLessonsFile writes active pinned lessons to <workspaceRoot>/.rewit/lessons.md
// (or removes the file if there are no active pinned lessons).
func (s *FileStore) SyncLessonsFile(workspaceRoot string) (string, int, error) {
	if workspaceRoot == "" {
		return "", 0, errors.New("truth: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", 0, fmt.Errorf("truth: resolve workspace root: %w", err)
	}
	lessonsPath := filepath.Join(absRoot, storeDirName, lessonsFileName)
	pinned := s.PinnedClaims()
	if len(pinned) == 0 {
		if err := os.Remove(lessonsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", 0, fmt.Errorf("truth: remove lessons file: %w", err)
		}
		return lessonsPath, 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(lessonsPath), 0o755); err != nil {
		return "", 0, fmt.Errorf("truth: create lessons dir: %w", err)
	}
	content := s.FormatLessonsMarkdown()
	if err := xnu.AtomicWriteFile(lessonsPath, []byte(content), 0o644); err != nil {
		return "", 0, fmt.Errorf("truth: write lessons file: %w", err)
	}
	return lessonsPath, len(pinned), nil
}

// UpdateStatus appends an updated claim status record to claims.jsonl.
func (s *FileStore) UpdateStatus(id string, status ClaimStatus, reason string) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.updateStatusLocked(id, status, reason)
}

func (s *FileStore) updateStatusLocked(id string, status ClaimStatus, reason string) (Claim, error) {
	c, ok := s.claims[id]
	if !ok {
		return Claim{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	c.Status = status
	c.Reason = reason
	c.UpdatedAt = time.Now().UTC()

	if err := s.writeRecord(c); err != nil {
		return Claim{}, err
	}
	s.applyRecord(c)
	return c, nil
}

// CaptureEvidence snapshots the content SHA-256 (or absence) of each relative path
// from snapshotID (or from snapStore.WorkspaceRoot when snapshotID is empty).
func CaptureEvidence(snapStore *snapshot.Store, snapshotID string, paths []string) ([]FileEvidence, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if snapStore == nil {
		return nil, errors.New("truth: snapStore is nil")
	}

	var manifest snapshot.Manifest
	var hasManifest bool
	if snapshotID != "" {
		m, err := snapStore.LoadManifest(snapshotID)
		if err != nil {
			return nil, fmt.Errorf("truth: load manifest %s: %w", snapshotID, err)
		}
		manifest = m
		hasManifest = true
	}

	seen := make(map[string]bool, len(paths))
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		rel, err := normalizeEvidencePath(raw)
		if err != nil {
			return nil, err
		}
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		normalized = append(normalized, rel)
	}
	sort.Strings(normalized)

	out := make([]FileEvidence, 0, len(normalized))
	for _, rel := range normalized {
		ev, err := resolveEvidence(snapStore, manifest, hasManifest, rel)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

func normalizeEvidencePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "./")
	if p == "." || p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") || p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("truth: evidence path must be workspace-relative: %q", raw)
	}
	return p, nil
}

func resolveEvidence(snapStore *snapshot.Store, manifest snapshot.Manifest, hasManifest bool, rel string) (FileEvidence, error) {
	if hasManifest {
		entry, ok := manifest.Files[rel]
		if !ok {
			return FileEvidence{Path: rel, Missing: true}, nil
		}
		if entry.SHA256 != "" {
			return FileEvidence{Path: rel, SHA256: entry.SHA256}, nil
		}
		if entry.Symlink != "" {
			sum := sha256.Sum256([]byte("symlink:" + entry.Symlink))
			return FileEvidence{Path: rel, SHA256: hex.EncodeToString(sum[:])}, nil
		}
		fullPath, err := snapStore.ResolveFilePath(entry.SourceID, rel)
		if err != nil {
			return FileEvidence{}, err
		}
		hash, err := hashFileSHA256(fullPath)
		if err != nil {
			return FileEvidence{}, err
		}
		return FileEvidence{Path: rel, SHA256: hash}, nil
	}

	fullPath := filepath.Join(snapStore.WorkspaceRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return FileEvidence{Path: rel, Missing: true}, nil
	}
	if err != nil {
		return FileEvidence{}, fmt.Errorf("truth: stat evidence %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(fullPath)
		if err != nil {
			return FileEvidence{}, fmt.Errorf("truth: readlink evidence %s: %w", rel, err)
		}
		sum := sha256.Sum256([]byte("symlink:" + target))
		return FileEvidence{Path: rel, SHA256: hex.EncodeToString(sum[:])}, nil
	}
	hash, err := hashFileSHA256(fullPath)
	if err != nil {
		return FileEvidence{}, err
	}
	return FileEvidence{Path: rel, SHA256: hash}, nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("truth: open evidence file %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("truth: hash evidence file %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Reconcile walks the causal timeline from activeHeadID (defaulting to dagStore.Head())
// and marks claims off the active causal chain as stale, and claims superseded by
// newer active claims as superseded.
func (s *FileStore) Reconcile(dagStore *dag.FileStore, activeHeadID string) (ReconcileReport, error) {
	return s.ReconcileWithSnapshots(dagStore, nil, activeHeadID)
}

// ReconcileWithSnapshots performs causal timeline reconciliation plus fine-grained
// file provenance verification against the active head snapshot (when snapStore != nil).
func (s *FileStore) ReconcileWithSnapshots(dagStore *dag.FileStore, snapStore *snapshot.Store, activeHeadID string) (ReconcileReport, error) {
	if dagStore == nil {
		return ReconcileReport{}, errors.New("truth: dagStore is nil")
	}
	if activeHeadID == "" {
		head, ok := dagStore.Head()
		if !ok {
			return ReconcileReport{}, nil
		}
		activeHeadID = head.ID
	}

	ancestors, err := dagStore.Ancestors(activeHeadID)
	if err != nil {
		return ReconcileReport{}, err
	}
	activeSteps := make(map[string]bool, len(ancestors))
	for _, n := range ancestors {
		activeSteps[n.ID] = true
	}

	var headManifest snapshot.Manifest
	var hasHeadManifest bool
	if snapStore != nil {
		if headNode, err := dagStore.Get(activeHeadID); err == nil && headNode.SnapshotID != "" {
			if m, err := snapStore.LoadManifest(headNode.SnapshotID); err == nil {
				headManifest = m
				hasHeadManifest = true
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	supersededBy := make(map[string]string)
	for _, id := range s.order {
		c := s.claims[id]
		if activeSteps[c.StepID] && c.SupersedesID != "" {
			supersededBy[c.SupersedesID] = c.ID
		}
	}

	report := ReconcileReport{HeadID: activeHeadID}
	for _, id := range s.order {
		c := s.claims[id]
		if !activeSteps[c.StepID] {
			if c.Status == ClaimActive && !c.Pinned {
				updated, err := s.updateStatusLocked(id, ClaimStale, "off active causal timeline")
				if err != nil {
					return ReconcileReport{}, err
				}
				c = updated
				report.UpdatedIDs = append(report.UpdatedIDs, id)
			}
		} else if newerID, ok := supersededBy[id]; ok {
			if c.Status != ClaimSuperseded {
				updated, err := s.updateStatusLocked(id, ClaimSuperseded, "superseded by "+newerID)
				if err != nil {
					return ReconcileReport{}, err
				}
				c = updated
				report.UpdatedIDs = append(report.UpdatedIDs, id)
			}
		} else if c.Status == ClaimActive && !c.Pinned && len(c.Evidence) > 0 && snapStore != nil {
			drifted, err := checkEvidenceDrift(snapStore, headManifest, hasHeadManifest, c.Evidence)
			if err != nil {
				return ReconcileReport{}, err
			}
			if len(drifted) > 0 {
				reason := "evidence changed: " + strings.Join(drifted, ", ")
				updated, err := s.updateStatusLocked(id, ClaimStale, reason)
				if err != nil {
					return ReconcileReport{}, err
				}
				c = updated
				report.UpdatedIDs = append(report.UpdatedIDs, id)
				if report.DriftedPaths == nil {
					report.DriftedPaths = make(map[string][]string)
				}
				report.DriftedPaths[id] = drifted
			}
		}

		switch c.Status {
		case ClaimActive:
			report.Active++
		case ClaimStale:
			report.Stale++
		case ClaimSuperseded:
			report.Superseded++
		}
	}

	return report, nil
}

func checkEvidenceDrift(snapStore *snapshot.Store, manifest snapshot.Manifest, hasManifest bool, evidence []FileEvidence) ([]string, error) {
	var drifted []string
	for _, ev := range evidence {
		curr, err := resolveEvidence(snapStore, manifest, hasManifest, ev.Path)
		if err != nil {
			return nil, err
		}
		if curr.Missing != ev.Missing || curr.SHA256 != ev.SHA256 {
			drifted = append(drifted, ev.Path)
		}
	}
	return drifted, nil
}

// GC removes (or optionally archives before removing) snapshots that are no longer
// reachable from the kept causal branches or active claims.
func (s *FileStore) GC(dagStore *dag.FileStore, snapStore *snapshot.Store, opts GCOptions) (GCReport, error) {
	if dagStore == nil || snapStore == nil {
		return GCReport{}, errors.New("truth: dagStore and snapStore must be non-nil")
	}

	branches, activeBranch := dagStore.Branches()
	var heads []string
	switch {
	case len(opts.KeepBranches) > 0:
		for _, b := range opts.KeepBranches {
			if headID, ok := branches[b]; ok {
				heads = append(heads, headID)
			}
		}
	case opts.KeepActiveOnly:
		if headID, ok := branches[activeBranch]; ok {
			heads = append(heads, headID)
		}
	default:
		for _, headID := range branches {
			heads = append(heads, headID)
		}
	}

	reachable := make(map[string]bool)
	for _, headID := range heads {
		ancestors, err := dagStore.Ancestors(headID)
		if err != nil {
			return GCReport{}, err
		}
		for _, n := range ancestors {
			if n.SnapshotID != "" {
				reachable[n.SnapshotID] = true
			}
		}
	}

	if s != nil {
		for _, c := range s.List(ClaimActive) {
			if c.SnapshotID != "" {
				reachable[c.SnapshotID] = true
			}
		}
	}

	allSnaps, err := snapStore.List()
	if err != nil {
		return GCReport{}, err
	}

	report := GCReport{DryRun: opts.DryRun}
	for _, snap := range allSnaps {
		if reachable[snap.ID] {
			report.Reachable = append(report.Reachable, snap.ID)
			continue
		}
		if !opts.DryRun {
			if opts.ArchiveDir != "" {
				aarPath := filepath.Join(opts.ArchiveDir, snap.ID+".aar")
				if err := snapStore.Archive(snap.ID, aarPath); err != nil {
					return GCReport{}, err
				}
				report.Archived = append(report.Archived, aarPath)
			}
			if err := snapStore.Delete(snap.ID); err != nil {
				return GCReport{}, err
			}
		}
		report.Collected = append(report.Collected, snap.ID)
	}
	return report, nil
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
			return fmt.Errorf("truth: open claims: %w", err)
		}
		defer f.Close()

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		lineNum := 0
		for scanner.Scan() {
			lineNum++
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var c Claim
			if err := json.Unmarshal([]byte(line), &c); err != nil {
				return fmt.Errorf("truth: parse claims line %d: %w", lineNum, err)
			}
			s.applyRecord(c)
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("truth: scan claims: %w", err)
		}
		return nil
	})
}

func (s *FileStore) writeRecord(c Claim) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return fmt.Errorf("truth: create claims dir: %w", err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("truth: marshal claim: %w", err)
	}
	data = append(data, '\n')

	return flock.WithLock(s.Path+".lock", func() error {
		f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("truth: open claims for append: %w", err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("truth: append claim: %w", err)
		}
		return f.Close()
	})
}

func (s *FileStore) applyRecord(c Claim) {
	if _, exists := s.claims[c.ID]; !exists {
		s.order = append(s.order, c.ID)
	}
	s.claims[c.ID] = c
}

func generateID(prefix string) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("truth: generate id: %w", err)
	}
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(b[:])), nil
}
