package truth

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewit/internal/flock"
	"rewit/internal/xnu"
)

// RevisionAction mirrors Vertex AI Memory Bank consolidation actions.
type RevisionAction string

const (
	ActionCreated RevisionAction = "CREATED"
	ActionUpdated RevisionAction = "UPDATED"
	ActionDeleted RevisionAction = "DELETED"
)

// MergeStrategy controls cross-branch/provenance consolidation rules.
type MergeStrategy string

const (
	MergeDefault           MergeStrategy = "MERGE"
	MergeOverwrite         MergeStrategy = "OVERWRITE"
	MergeRequireExactMatch MergeStrategy = "REQUIRE_EXACT_MATCH"
)

// DefaultTombstoneRetention is the 48-hour recovery window for deleted memory revisions.
const DefaultTombstoneRetention = 48 * time.Hour

var (
	// ErrRevisionNotFound is returned when a requested revision ID does not exist.
	ErrRevisionNotFound = errors.New("truth: revision not found")
	// ErrProvenanceMismatch is returned under MergeRequireExactMatch when branch/scope differs.
	ErrProvenanceMismatch = errors.New("truth: provenance mismatch under REQUIRE_EXACT_MATCH")
	// ErrTombstoneExpired is returned when attempting to rollback past the tombstone retention window.
	ErrTombstoneExpired = errors.New("truth: tombstone retention window expired")
)

// MemoryRevision is an immutable revision entry in a claim's epistemic history chain.
type MemoryRevision struct {
	RevisionID       string            `json:"revision_id"`
	ClaimID          string            `json:"claim_id"`
	PreviousRevision string            `json:"previous_revision,omitempty"`
	Action           RevisionAction    `json:"action"`
	Fact             string            `json:"fact"`
	Status           ClaimStatus       `json:"status"`
	Reason           string            `json:"reason,omitempty"`
	Branch           string            `json:"branch,omitempty"`
	Scope            map[string]string `json:"scope,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Tombstone        bool              `json:"tombstone,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	ExpiresAt        time.Time         `json:"expires_at,omitempty"`
}

// TombstonePurgeReport summarizes a dry-run or live tombstone GC pass.
type TombstonePurgeReport struct {
	DryRun  bool     `json:"dry_run"`
	Expired []string `json:"expired,omitempty"`
	Purged  []string `json:"purged,omitempty"`
}

// RevisionStore maintains append-only immutable MemoryRevisions and APFS-protected tombstones.
type RevisionStore struct {
	mu            sync.RWMutex
	Path          string
	TombstonesDir string
	revisions     map[string][]MemoryRevision // claimID -> chronological revisions
	byRevID       map[string]MemoryRevision
	driftCounts   map[string]int
}

// NewRevisionStore opens or initializes a RevisionStore under <workspaceRoot>/.rewit/.
func NewRevisionStore(workspaceRoot string) (*RevisionStore, error) {
	if workspaceRoot == "" {
		return nil, errors.New("truth: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("truth: resolve workspace root: %w", err)
	}
	rs := &RevisionStore{
		Path:          filepath.Join(absRoot, storeDirName, "truth_revisions.jsonl"),
		TombstonesDir: filepath.Join(absRoot, storeDirName, "truth", "tombstones"),
		revisions:     make(map[string][]MemoryRevision),
		byRevID:       make(map[string]MemoryRevision),
		driftCounts:   make(map[string]int),
	}
	if err := rs.load(); err != nil {
		return nil, err
	}
	return rs, nil
}

// RecordCreate records the initial CREATED revision for a claim.
func (s *RevisionStore) RecordCreate(claimID, fact, branch string, scope, labels map[string]string) (MemoryRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	revID, err := generateID("rev")
	if err != nil {
		return MemoryRevision{}, err
	}
	rev := MemoryRevision{
		RevisionID: revID,
		ClaimID:    claimID,
		Action:     ActionCreated,
		Fact:       fact,
		Status:     ClaimActive,
		Branch:     branch,
		Scope:      cloneStringMap(scope),
		Labels:     cloneStringMap(labels),
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.appendLocked(rev); err != nil {
		return MemoryRevision{}, err
	}
	return rev, nil
}

// RecordUpdate appends an UPDATED revision, enforcing MergeStrategy provenance isolation.
func (s *RevisionStore) RecordUpdate(claimID, fact, reason, branch string, scope, labels map[string]string, strategy MergeStrategy) (MemoryRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strategy == "" {
		strategy = MergeDefault
	}
	var prevID string
	var mergedScope map[string]string
	hist := s.revisions[claimID]
	if len(hist) > 0 {
		latest := hist[len(hist)-1]
		prevID = latest.RevisionID
		if strategy == MergeRequireExactMatch {
			if latest.Branch != branch || !equalStringMap(latest.Scope, scope) {
				return MemoryRevision{}, fmt.Errorf("%w: claim=%s branch %q!=%q", ErrProvenanceMismatch, claimID, latest.Branch, branch)
			}
		}
		if strategy == MergeDefault {
			mergedScope = cloneStringMap(latest.Scope)
			if mergedScope == nil && len(scope) > 0 {
				mergedScope = make(map[string]string, len(scope))
			}
			for k, v := range scope {
				mergedScope[k] = v
			}
		} else {
			mergedScope = cloneStringMap(scope)
		}
	} else {
		mergedScope = cloneStringMap(scope)
	}

	revID, err := generateID("rev")
	if err != nil {
		return MemoryRevision{}, err
	}
	rev := MemoryRevision{
		RevisionID:       revID,
		ClaimID:          claimID,
		PreviousRevision: prevID,
		Action:           ActionUpdated,
		Fact:             fact,
		Status:           ClaimActive,
		Reason:           reason,
		Branch:           branch,
		Scope:            mergedScope,
		Labels:           cloneStringMap(labels),
		CreatedAt:        time.Now().UTC(),
	}
	if err := s.appendLocked(rev); err != nil {
		return MemoryRevision{}, err
	}
	delete(s.driftCounts, claimID)
	return rev, nil
}

// RecordDelete appends a DELETED tombstone revision (fact="") with a 48h recovery window
// and writes an immutable tombstone record under .rewit/truth/tombstones/.
func (s *RevisionStore) RecordDelete(claimID, reason string, retention time.Duration) (MemoryRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if retention <= 0 {
		retention = DefaultTombstoneRetention
	}
	var prevID, branch string
	var scope map[string]string
	if hist := s.revisions[claimID]; len(hist) > 0 {
		latest := hist[len(hist)-1]
		prevID = latest.RevisionID
		branch = latest.Branch
		scope = cloneStringMap(latest.Scope)
	}

	now := time.Now().UTC()
	revID, err := generateID("rev")
	if err != nil {
		return MemoryRevision{}, err
	}
	rev := MemoryRevision{
		RevisionID:       revID,
		ClaimID:          claimID,
		PreviousRevision: prevID,
		Action:           ActionDeleted,
		Fact:             "",
		Status:           ClaimStale,
		Reason:           reason,
		Branch:           branch,
		Scope:            scope,
		Tombstone:        true,
		CreatedAt:        now,
		ExpiresAt:        now.Add(retention),
	}
	if err := s.appendLocked(rev); err != nil {
		return MemoryRevision{}, err
	}
	if err := s.writeTombstoneFileLocked(rev); err != nil {
		return MemoryRevision{}, err
	}
	return rev, nil
}

// Rollback restores claimID to targetRevisionID by appending a new UPDATED revision
// carrying targetRevisionID's fact/scope (preserving append-only history).
func (s *RevisionStore) Rollback(claimID, targetRevisionID string, now time.Time) (MemoryRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if now.IsZero() {
		now = time.Now().UTC()
	}
	target, ok := s.byRevID[targetRevisionID]
	if !ok || target.ClaimID != claimID {
		return MemoryRevision{}, fmt.Errorf("%w: %s", ErrRevisionNotFound, targetRevisionID)
	}
	hist := s.revisions[claimID]
	if len(hist) > 0 {
		latest := hist[len(hist)-1]
		if latest.Tombstone && !latest.ExpiresAt.IsZero() && now.After(latest.ExpiresAt) {
			return MemoryRevision{}, fmt.Errorf("%w: expired at %s", ErrTombstoneExpired, latest.ExpiresAt.Format(time.RFC3339))
		}
	}

	var prevID string
	if len(hist) > 0 {
		prevID = hist[len(hist)-1].RevisionID
	}
	revID, err := generateID("rev")
	if err != nil {
		return MemoryRevision{}, err
	}
	restored := MemoryRevision{
		RevisionID:       revID,
		ClaimID:          claimID,
		PreviousRevision: prevID,
		Action:           ActionUpdated,
		Fact:             target.Fact,
		Status:           ClaimActive,
		Reason:           fmt.Sprintf("rollback to %s", targetRevisionID),
		Branch:           target.Branch,
		Scope:            cloneStringMap(target.Scope),
		Labels:           cloneStringMap(target.Labels),
		CreatedAt:        now,
	}
	if err := s.appendLocked(restored); err != nil {
		return MemoryRevision{}, err
	}
	// Remove tombstone file if one existed (clearing UF_IMMUTABLE first).
	tombPath := filepath.Join(s.TombstonesDir, claimID+".json")
	_ = xnu.ClearFlags(tombPath, xnu.FlagImmutable)
	_ = os.Remove(tombPath)
	return restored, nil
}

// History returns all immutable revisions for claimID in chronological order.
func (s *RevisionStore) History(claimID string) []MemoryRevision {
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist := s.revisions[claimID]
	out := make([]MemoryRevision, len(hist))
	copy(out, hist)
	return out
}

// Latest returns the most recent revision for claimID.
func (s *RevisionStore) Latest(claimID string) (MemoryRevision, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist := s.revisions[claimID]
	if len(hist) == 0 {
		return MemoryRevision{}, false
	}
	return hist[len(hist)-1], true
}

// ObserveDrift implements multi-revision trend stabilization (revisions_per_candidate_count):
// a claim is only confirmed stale once consecutive drift observations reach minObservations.
func (s *RevisionStore) ObserveDrift(claimID string, drifted bool, minObservations int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if minObservations <= 1 {
		if !drifted {
			delete(s.driftCounts, claimID)
			return false
		}
		return true
	}
	if !drifted {
		delete(s.driftCounts, claimID)
		return false
	}
	s.driftCounts[claimID]++
	return s.driftCounts[claimID] >= minObservations
}

// PurgeExpiredTombstones scans .rewit/truth/tombstones/ and removes tombstones whose
// 48h retention window has elapsed (or previews them when dryRun is true).
func (s *RevisionStore) PurgeExpiredTombstones(now time.Time, dryRun bool) (TombstonePurgeReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if now.IsZero() {
		now = time.Now().UTC()
	}
	rep := TombstonePurgeReport{DryRun: dryRun}
	entries, err := xnu.ReadDirIdentities(s.TombstonesDir)
	if errors.Is(err, os.ErrNotExist) {
		return rep, nil
	}
	if err != nil {
		return rep, fmt.Errorf("truth: read tombstones dir: %w", err)
	}

	for _, de := range entries {
		if de.Identity.IsDir || !strings.HasSuffix(de.Name, ".json") {
			continue
		}
		p := filepath.Join(s.TombstonesDir, de.Name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rev MemoryRevision
		if err := json.Unmarshal(raw, &rev); err != nil {
			continue
		}
		if !rev.ExpiresAt.IsZero() && now.After(rev.ExpiresAt) {
			rep.Expired = append(rep.Expired, rev.ClaimID)
			if !dryRun {
				_ = xnu.ClearFlags(p, xnu.FlagImmutable)
				if err := os.Remove(p); err == nil {
					rep.Purged = append(rep.Purged, rev.ClaimID)
				}
			}
		}
	}
	return rep, nil
}

func (s *RevisionStore) writeTombstoneFileLocked(rev MemoryRevision) error {
	if err := os.MkdirAll(s.TombstonesDir, 0o755); err != nil {
		return fmt.Errorf("truth: create tombstones dir: %w", err)
	}
	data, err := json.MarshalIndent(rev, "", "  ")
	if err != nil {
		return err
	}
	dst := filepath.Join(s.TombstonesDir, rev.ClaimID+".json")
	_ = xnu.ClearFlags(dst, xnu.FlagImmutable)
	_ = os.Remove(dst)

	staging := filepath.Join(s.TombstonesDir, ".tmp-"+rev.RevisionID+".json")
	if err := xnu.AtomicWriteFile(staging, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := xnu.RenameExcl(staging, dst); err != nil {
		_ = os.Remove(staging)
		return err
	}
	_ = xnu.AddFlags(dst, xnu.FlagImmutable)
	return nil
}

func (s *RevisionStore) appendLocked(rev MemoryRevision) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return fmt.Errorf("truth: create revisions dir: %w", err)
	}
	data, err := json.Marshal(rev)
	if err != nil {
		return fmt.Errorf("truth: marshal revision: %w", err)
	}
	data = append(data, '\n')
	if err := flock.WithLock(s.Path+".lock", func() error {
		f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		if err := xnu.BarrierFsync(f); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}); err != nil {
		return err
	}
	s.revisions[rev.ClaimID] = append(s.revisions[rev.ClaimID], rev)
	s.byRevID[rev.RevisionID] = rev
	return nil
}

func (s *RevisionStore) load() error {
	if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return flock.WithRLock(s.Path+".lock", func() error {
		f, err := os.Open(s.Path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()

		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var rev MemoryRevision
			if err := json.Unmarshal([]byte(line), &rev); err != nil {
				return fmt.Errorf("truth: parse revision: %w", err)
			}
			s.revisions[rev.ClaimID] = append(s.revisions[rev.ClaimID], rev)
			s.byRevID[rev.RevisionID] = rev
		}
		return sc.Err()
	})
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
