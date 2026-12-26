// Package reconcile implements Edge-triggered wakeup (kqueue VNODE) +
// Level-triggered full-state convergence + Precise Deadline scheduling
// for background maintenance of a .rewit store without polling.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
	"rewit/internal/xnu"
)

const (
	// DefaultColdAfter is the default age after which non-HEAD snapshots are
	// transparently APFS-compressed (ditto --hfsCompression).
	DefaultColdAfter = 30 * time.Minute
	// DefaultOrphanTTL is the default age after which leftover .rewit/tmp/*
	// worktrees are cleaned up.
	DefaultOrphanTTL = 10 * time.Minute
	// DefaultDebounce coalesces bursts of Edge wakeup events into one Level pass.
	DefaultDebounce = 500 * time.Millisecond
)

// Options configures a single Level-triggered convergence pass.
type Options struct {
	Workspace             string
	Now                   time.Time     // optional; defaults to time.Now().UTC()
	KeepSnapshots         int           // 0 disables rolling snapshot pruning
	ColdAfter             time.Duration // <=0 disables transparent APFS cold compression
	OrphanTTL             time.Duration // <=0 disables .rewit/tmp orphan cleanup
	DryRun                bool
	BackgroundQoS         bool // when true, applies XNU PRIO_DARWIN_BG + IOPOL_THROTTLE (E-core)
	CompactTokenThreshold int  // >0 enables non-destructive token-based compaction planning
	CompactRetentionSize  int  // tail events retained verbatim during compaction
}

// Report summarizes all actions taken by a single Level convergence pass,
// plus the exact NextDeadline when time-based work will next become due.
type Report struct {
	Workspace           string                 `json:"workspace"`
	Timestamp           time.Time              `json:"timestamp"`
	DryRun              bool                   `json:"dry_run,omitempty"`
	Reconciled          *truth.ReconcileReport `json:"reconciled,omitempty"`
	LessonsCount        int                    `json:"lessons_count"`
	CleanedOrphans      []string               `json:"cleaned_orphans,omitempty"`
	PrunedSnapshots     []string               `json:"pruned_snapshots,omitempty"`
	CompressedSnapshots []string               `json:"compressed_snapshots,omitempty"`
	CompressedArchives  []string               `json:"compressed_archives,omitempty"`
	PurgedTombstones    []string               `json:"purged_tombstones,omitempty"`
	Compaction          *CompactionPlan        `json:"compaction,omitempty"`
	NextDeadline        *time.Time             `json:"next_deadline,omitempty"`
}

// Changed reports whether this convergence pass mutated (or would mutate) any state.
func (r Report) Changed() bool {
	if r.Reconciled != nil && len(r.Reconciled.UpdatedIDs) > 0 {
		return true
	}
	return len(r.CleanedOrphans) > 0 || len(r.PrunedSnapshots) > 0 || len(r.CompressedSnapshots) > 0 || len(r.CompressedArchives) > 0 || len(r.PurgedTombstones) > 0
}

// Converge performs a full, idempotent Level-triggered state reconciliation on
// opts.Workspace and computes the earliest precise future deadline (if any).
func Converge(ctx context.Context, opts Options) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if opts.BackgroundQoS {
		if restore, err := xnu.ApplyBackgroundQoS(); err == nil {
			defer restore()
		}
	}
	ws := strings.TrimSpace(opts.Workspace)
	if ws == "" {
		ws = "."
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: resolve workspace: %w", err)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rep := Report{
		Workspace: absWS,
		Timestamp: now,
		DryRun:    opts.DryRun,
	}

	storeDir := filepath.Join(absWS, snapshot.DefaultStoreDir)
	if st, err := os.Stat(storeDir); errors.Is(err, os.ErrNotExist) || (err == nil && !st.IsDir()) {
		// Workspace has not been initialized with .rewit yet; nothing to converge.
		return rep, nil
	} else if err != nil {
		return rep, fmt.Errorf("reconcile: stat %s: %w", storeDir, err)
	}

	snapStore, err := snapshot.NewStore(absWS)
	if err != nil {
		return rep, err
	}
	dagStore, err := dag.NewFileStore(absWS)
	if err != nil {
		return rep, err
	}
	truthStore, err := truth.NewFileStore(absWS)
	if err != nil {
		return rep, err
	}

	var nextDeadline time.Time
	considerDeadline := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if nextDeadline.IsZero() || t.Before(nextDeadline) {
			nextDeadline = t
		}
	}

	// 1. Causal + file-evidence truth reconciliation.
	if !opts.DryRun {
		recRep, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, "")
		if err != nil {
			return rep, fmt.Errorf("reconcile: truth: %w", err)
		}
		rep.Reconciled = &recRep

		// 2. Sync .rewit/lessons.md with active pinned claims.
		_, lessonsCount, err := truthStore.SyncLessonsFile(absWS)
		if err != nil {
			return rep, fmt.Errorf("reconcile: sync lessons: %w", err)
		}
		rep.LessonsCount = lessonsCount
	} else {
		rep.LessonsCount = len(truthStore.PinnedClaims())
	}

	// 3. Clean up expired orphan worktrees in .rewit/tmp/.
	if opts.OrphanTTL > 0 {
		cleaned, nextOrphanDue, err := cleanOrphanTmp(filepath.Join(storeDir, "tmp"), now, opts.OrphanTTL, opts.DryRun)
		if err != nil {
			return rep, err
		}
		rep.CleanedOrphans = cleaned
		considerDeadline(nextOrphanDue)
	}

	// 4. Enforce rolling snapshot window (if configured).
	if opts.KeepSnapshots > 0 {
		pruned, err := snapStore.PruneKeep(opts.KeepSnapshots, opts.DryRun)
		if err != nil {
			return rep, fmt.Errorf("reconcile: prune keep: %w", err)
		}
		for _, snapID := range pruned {
			rep.PrunedSnapshots = append(rep.PrunedSnapshots, snapID)
			if !opts.DryRun {
				_ = os.Remove(compressedMarkerPath(snapStore.SnapshotsDir, snapID))
			}
		}
	}

	// 5. Transparent APFS compression for cold non-HEAD snapshots.
	if opts.ColdAfter > 0 {
		headSnapID := ""
		if head, ok := dagStore.Head(); ok {
			headSnapID = head.SnapshotID
		}
		snaps, err := snapStore.List()
		if err != nil {
			return rep, fmt.Errorf("reconcile: list snapshots: %w", err)
		}
		for _, snap := range snaps {
			if err := ctx.Err(); err != nil {
				return rep, err
			}
			if snap.ID == headSnapID {
				continue
			}
			marker := compressedMarkerPath(snapStore.SnapshotsDir, snap.ID)
			if _, err := os.Stat(marker); err == nil {
				continue
			}
			dueAt := snap.CreatedAt.Add(opts.ColdAfter)
			if !now.Before(dueAt) {
				if !opts.DryRun {
					if err := snapStore.Compress(snap.ID); err != nil {
						return rep, fmt.Errorf("reconcile: compress %s: %w", snap.ID, err)
					}
					if err := os.WriteFile(marker, []byte(now.Format(time.RFC3339)+"\n"), 0o644); err != nil {
						return rep, fmt.Errorf("reconcile: write compressed marker %s: %w", snap.ID, err)
					}
				}
				rep.CompressedSnapshots = append(rep.CompressedSnapshots, snap.ID)
			} else {
				considerDeadline(dueAt)
			}
		}

		// Compress cold rotated oplog archives with native Apple LZFSE (libcompression.dylib).
		compArchives, nextArchiveDue, err := dagStore.CompressColdArchives(opts.ColdAfter, now, opts.DryRun)
		if err != nil {
			return rep, fmt.Errorf("reconcile: compress cold archives: %w", err)
		}
		rep.CompressedArchives = compArchives
		if nextArchiveDue != nil {
			considerDeadline(*nextArchiveDue)
		}
	}

	// 5. Two-phase 48h tombstone retention cleanup (dry-run aware).
	if revStore, err := truth.NewRevisionStore(absWS); err == nil {
		if tRep, err := revStore.PurgeExpiredTombstones(now, opts.DryRun); err == nil {
			if opts.DryRun {
				rep.PurgedTombstones = tRep.Expired
			} else {
				rep.PurgedTombstones = tRep.Purged
			}
		}
	}

	if opts.CompactTokenThreshold > 0 {
		if nodes, err := dagStore.Log(""); err == nil && len(nodes) > 0 {
			evs := make([]IngestEvent, 0, len(nodes))
			for _, n := range nodes {
				evs = append(evs, IngestEvent{
					EventID:   n.ID,
					Scope:     absWS,
					StreamID:  n.Branch,
					Branch:    n.Branch,
					Payload:   n.Note,
					Tokens:    len(n.Note)/4 + 16,
					Timestamp: n.CreatedAt,
				})
			}
			plan := PlanCompaction(evs, opts.CompactTokenThreshold, opts.CompactRetentionSize)
			rep.Compaction = &plan
		}
	}

	if !nextDeadline.IsZero() {
		t := nextDeadline.UTC()
		rep.NextDeadline = &t
	}
	return rep, nil
}

func compressedMarkerPath(snapshotsDir, snapID string) string {
	return filepath.Join(snapshotsDir, "."+snapID+".compressed")
}

func cleanOrphanTmp(tmpDir string, now time.Time, ttl time.Duration, dryRun bool) ([]string, time.Time, error) {
	entries, err := os.ReadDir(tmpDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("reconcile: read tmp dir: %w", err)
	}

	var cleaned []string
	var nextDue time.Time
	for _, entry := range entries {
		full := filepath.Join(tmpDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		dueAt := info.ModTime().UTC().Add(ttl)
		if !now.Before(dueAt) {
			if !dryRun {
				if err := os.RemoveAll(full); err != nil {
					return nil, time.Time{}, fmt.Errorf("reconcile: remove orphan %s: %w", entry.Name(), err)
				}
			}
			cleaned = append(cleaned, entry.Name())
		} else if nextDue.IsZero() || dueAt.Before(nextDue) {
			nextDue = dueAt
		}
	}
	sort.Strings(cleaned)
	return cleaned, nextDue, nil
}

// FormatReport renders a concise single-line or multi-line summary for CLI/watch logs.
func FormatReport(rep Report) string {
	var parts []string
	if rep.Reconciled != nil {
		parts = append(parts, fmt.Sprintf("claims(active=%d,stale=%d,updated=%d)",
			rep.Reconciled.Active, rep.Reconciled.Stale, len(rep.Reconciled.UpdatedIDs)))
	}
	parts = append(parts, fmt.Sprintf("lessons=%d", rep.LessonsCount))
	if len(rep.CleanedOrphans) > 0 {
		parts = append(parts, fmt.Sprintf("orphans_cleaned=%d", len(rep.CleanedOrphans)))
	}
	if len(rep.PrunedSnapshots) > 0 {
		parts = append(parts, fmt.Sprintf("pruned=%d", len(rep.PrunedSnapshots)))
	}
	if len(rep.CompressedSnapshots) > 0 {
		parts = append(parts, fmt.Sprintf("compressed=%d", len(rep.CompressedSnapshots)))
	}
	if len(rep.CompressedArchives) > 0 {
		parts = append(parts, fmt.Sprintf("compressed_archives=%d", len(rep.CompressedArchives)))
	}
	if rep.NextDeadline != nil {
		parts = append(parts, fmt.Sprintf("next_deadline=%s", rep.NextDeadline.Format(time.RFC3339)))
	} else {
		parts = append(parts, "next_deadline=idle")
	}
	return strings.Join(parts, " ")
}
