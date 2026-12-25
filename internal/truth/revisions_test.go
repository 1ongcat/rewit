package truth

import (
	"errors"
	"testing"
	"time"
)

func TestRevisionStore_LifecycleRollbackAndExactMatch(t *testing.T) {
	dir := t.TempDir()
	rs, err := NewRevisionStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	scopeMain := map[string]string{"env": "dev"}
	r1, err := rs.RecordCreate("c1", "clonefile requires same APFS volume", "main", scopeMain, nil)
	if err != nil {
		t.Fatalf("RecordCreate: %v", err)
	}

	// REQUIRE_EXACT_MATCH must reject cross-branch update.
	if _, err := rs.RecordUpdate("c1", "wrong branch", "test", "exp", scopeMain, nil, MergeRequireExactMatch); !errors.Is(err, ErrProvenanceMismatch) {
		t.Fatalf("expected ErrProvenanceMismatch, got %v", err)
	}

	// Same branch + scope succeeds.
	r2, err := rs.RecordUpdate("c1", "clonefile requires same APFS volume (EXDEV otherwise)", "clarified", "main", scopeMain, nil, MergeRequireExactMatch)
	if err != nil {
		t.Fatalf("RecordUpdate: %v", err)
	}
	if r2.PreviousRevision != r1.RevisionID {
		t.Fatalf("expected previous_revision=%s, got %s", r1.RevisionID, r2.PreviousRevision)
	}

	// Tombstone delete with 48h window.
	r3, err := rs.RecordDelete("c1", "refuted temporarily", DefaultTombstoneRetention)
	if err != nil {
		t.Fatalf("RecordDelete: %v", err)
	}
	if !r3.Tombstone || r3.Fact != "" {
		t.Fatalf("expected tombstone with empty fact: %+v", r3)
	}

	// Rollback within 48h restores fact.
	r4, err := rs.Rollback("c1", r2.RevisionID, time.Now().UTC())
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if r4.Fact != r2.Fact || r4.Status != ClaimActive {
		t.Fatalf("unexpected rollback result: %+v", r4)
	}

	// Reload from disk preserves full 4-revision chain.
	rs2, err := NewRevisionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hist := rs2.History("c1"); len(hist) != 4 {
		t.Fatalf("expected 4 revisions after reload, got %d", len(hist))
	}
}

func TestRevisionStore_DriftGuardAndTombstoneGC(t *testing.T) {
	dir := t.TempDir()
	rs, err := NewRevisionStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Require 2 consecutive drift observations before invalidating.
	if rs.ObserveDrift("c1", true, 2) {
		t.Fatalf("first drift should not invalidate")
	}
	if !rs.ObserveDrift("c1", true, 2) {
		t.Fatalf("second consecutive drift should invalidate")
	}
	// Recovery resets counter.
	if rs.ObserveDrift("c1", false, 2) {
		t.Fatalf("non-drift should not invalidate")
	}
	if rs.ObserveDrift("c1", true, 2) {
		t.Fatalf("first drift after reset should not invalidate")
	}

	// Tombstone GC dry-run vs live.
	_, err = rs.RecordCreate("c2", "ephemeral", "main", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rs.RecordDelete("c2", "obsolete", 1*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(2 * time.Hour)
	dry, err := rs.PurgeExpiredTombstones(future, true)
	if err != nil || len(dry.Expired) != 1 || len(dry.Purged) != 0 {
		t.Fatalf("unexpected dry-run purge: %+v err=%v", dry, err)
	}
	live, err := rs.PurgeExpiredTombstones(future, false)
	if err != nil || len(live.Purged) != 1 {
		t.Fatalf("unexpected live purge: %+v err=%v", live, err)
	}
}
