package search

import (
	"strings"
	"testing"

	"rewit/internal/dag"
	"rewit/internal/truth"
)

func setupTestStores(t *testing.T) (*dag.FileStore, *truth.FileStore) {
	t.Helper()
	dir := t.TempDir()

	dagStore, err := dag.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore(dag): %v", err)
	}
	truthStore, err := truth.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore(truth): %v", err)
	}

	s1, err := dagStore.AppendNode(dag.StepNode{
		ID:         "step_001",
		Branch:     "main",
		SnapshotID: "snap_001",
		Note:       "implement APFS CloneWorkspace snapshot restore",
		Verified:   true,
		VerifiedBy: "go test",
	})
	if err != nil {
		t.Fatalf("append step_001: %v", err)
	}

	s2, err := dagStore.AppendNode(dag.StepNode{
		ID:         "step_002",
		Branch:     "main",
		SnapshotID: "snap_002",
		Note:       "add cross-process flock locking and three-way merge apply",
		Decision: &dag.Decision{
			Question:  "How to prevent concurrent oplog corruption?",
			Choice:    "Use syscall flock advisory lock without CGO",
			Rejected:  []string{"sqlite WAL", "external daemon"},
			Rationale: "Zero external runtime dependency on macOS",
			Scope:     dag.DecisionScopeGlobal,
		},
	})
	if err != nil {
		t.Fatalf("append step_002: %v", err)
	}

	if _, err := dagStore.AppendNode(dag.StepNode{
		ID:         "step_003",
		Branch:     "main",
		SnapshotID: "snap_003",
		Note:       "新增 kqueue_watch 事件驅動與時間線回溯收斂機制",
	}); err != nil {
		t.Fatalf("append step_003: %v", err)
	}

	// Fork a feature branch with a branch-specific step.
	if _, err := dagStore.Fork(s2.ID, "exp-cache"); err != nil {
		t.Fatalf("fork exp-cache: %v", err)
	}
	if _, err := dagStore.AppendNode(dag.StepNode{
		ID:         "step_004",
		Branch:     "exp-cache",
		SnapshotID: "snap_004",
		Note:       "correlate agy-pcp prompt cache LCP hit ratio",
	}); err != nil {
		t.Fatalf("append step_004: %v", err)
	}

	// Active claim
	if _, err := truthStore.Add(truth.Claim{
		ID:      "claim_active",
		StepID:  s1.ID,
		Branch:  "main",
		Summary: "CloneWorkspace fails with EXDEV across different APFS volumes",
		Status:  truth.ClaimActive,
		Tags:    []string{"apfs", "clonefile"},
		Evidence: []truth.FileEvidence{
			{Path: "internal/snapshot/snapshot.go"},
		},
	}); err != nil {
		t.Fatalf("add claim_active: %v", err)
	}

	// Stale claim (should be hidden by default)
	if _, err := truthStore.Add(truth.Claim{
		ID:      "claim_stale",
		StepID:  s1.ID,
		Branch:  "main",
		Summary: "APFS snapshot uses tar archive fallback by default",
		Status:  truth.ClaimStale,
		Reason:  "superseded after native clonefile rollout",
		Tags:    []string{"apfs", "snapshot"},
	}); err != nil {
		t.Fatalf("add claim_stale: %v", err)
	}

	// Pinned lesson (Traditional Chinese + English)
	if _, err := truthStore.Add(truth.Claim{
		ID:      "lesson_001",
		StepID:  s2.ID,
		Branch:  "main",
		Summary: "快照與還原操作不得覆寫頂層 .git 與 .rewit 目錄",
		Status:  truth.ClaimActive,
		Pinned:  true,
		Tags:    []string{"safety", "apfs"},
	}); err != nil {
		t.Fatalf("add lesson_001: %v", err)
	}

	return dagStore, truthStore
}

func TestSearchHybridAndTypoTolerance(t *testing.T) {
	dagStore, truthStore := setupTestStores(t)

	// Typo query ("flcok lokcing") should still rank the flock step/decision at top.
	res, err := Search(dagStore, truthStore, Options{Query: "flcok lokcing"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("expected hits for typo query, got 0")
	}
	top := res.Hits[0]
	if top.StepID != "step_002" {
		t.Errorf("expected top hit from step_002, got %s (%s: %s)", top.StepID, top.Kind, top.Title)
	}
	if top.Signals.Fuzzy == 0 && top.Signals.NGram == 0 {
		t.Errorf("expected fuzzy or ngram signal > 0 for typo query, got %+v", top.Signals)
	}
}

func TestSearchFuzzySubsequenceAndCamelCase(t *testing.T) {
	dagStore, truthStore := setupTestStores(t)

	// CamelCase / subsequence query should find CloneWorkspace records.
	res, err := Search(dagStore, truthStore, Options{Query: "clnws"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("expected hits for subsequence query 'clnws', got 0")
	}
	found := false
	for _, h := range res.Hits {
		if h.ID == "step_001" || h.ID == "claim_active" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected step_001 or claim_active in hits for 'clnws', got %+v", res.Hits)
	}
}

func TestSearchCrossLingualAndCJK(t *testing.T) {
	dagStore, truthStore := setupTestStores(t)

	// Traditional Chinese query should find both Chinese lesson and English snapshot/restore step.
	res, err := Search(dagStore, truthStore, Options{Query: "快照還原"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Hits) < 2 {
		t.Fatalf("expected at least 2 hits for '快照還原', got %d", len(res.Hits))
	}
	ids := map[string]bool{}
	for _, h := range res.Hits {
		ids[h.ID] = true
	}
	if !ids["lesson_001"] {
		t.Errorf("expected lesson_001 in hits for '快照還原', got %+v", res.Hits)
	}
	if !ids["step_001"] {
		t.Errorf("expected cross-lingual match step_001 in hits for '快照還原', got %+v", res.Hits)
	}

	// English synonym ("rollback") should find Chinese step_003 ("時間線回溯").
	res2, err := Search(dagStore, truthStore, Options{Query: "rollback", Kinds: []Kind{KindStep}})
	if err != nil {
		t.Fatalf("Search rollback error: %v", err)
	}
	foundStep3 := false
	for _, h := range res2.Hits {
		if h.ID == "step_003" {
			foundStep3 = true
			break
		}
	}
	if !foundStep3 {
		t.Errorf("expected cross-lingual match step_003 for 'rollback', got %+v", res2.Hits)
	}
}

func TestSearchEpistemicStaleFiltering(t *testing.T) {
	dagStore, truthStore := setupTestStores(t)

	// Default search hides stale claims.
	res, err := Search(dagStore, truthStore, Options{Query: "tar archive fallback"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if res.FilteredStale != 1 {
		t.Errorf("expected FilteredStale=1, got %d", res.FilteredStale)
	}
	for _, h := range res.Hits {
		if h.ID == "claim_stale" {
			t.Errorf("stale claim should be hidden by default")
		}
	}

	// With IncludeStale=true, stale claim is returned and marked stale.
	resAll, err := Search(dagStore, truthStore, Options{Query: "tar archive fallback", IncludeStale: true})
	if err != nil {
		t.Fatalf("Search(IncludeStale) error: %v", err)
	}
	if len(resAll.Hits) == 0 || resAll.Hits[0].ID != "claim_stale" || resAll.Hits[0].Status != string(truth.ClaimStale) {
		t.Errorf("expected claim_stale as top hit with IncludeStale=true, got %+v", resAll.Hits)
	}
}

func TestSearchFiltersKindsBranchAndFormat(t *testing.T) {
	dagStore, truthStore := setupTestStores(t)

	// Kind filter: decision only.
	res, err := Search(dagStore, truthStore, Options{
		Query: "zero external runtime dependency",
		Kinds: []Kind{KindDecision},
	})
	if err != nil {
		t.Fatalf("Search decision error: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Kind != KindDecision {
		t.Fatalf("expected 1 decision hit, got %+v", res.Hits)
	}

	// Branch filter: exp-cache should find step_004, while main should not.
	resExp, err := Search(dagStore, truthStore, Options{
		Query:  "agy-pcp cache",
		Branch: "exp-cache",
	})
	if err != nil {
		t.Fatalf("Search branch exp-cache error: %v", err)
	}
	if len(resExp.Hits) == 0 || resExp.Hits[0].ID != "step_004" {
		t.Errorf("expected step_004 on exp-cache, got %+v", resExp.Hits)
	}

	resMain, err := Search(dagStore, truthStore, Options{
		Query:  "agy-pcp cache",
		Branch: "main",
	})
	if err != nil {
		t.Fatalf("Search branch main error: %v", err)
	}
	for _, h := range resMain.Hits {
		if h.ID == "step_004" {
			t.Errorf("step_004 from exp-cache should not appear in main branch search")
		}
	}

	text := FormatText(res)
	if !strings.Contains(text, "decision") || !strings.Contains(text, "flock") {
		t.Errorf("unexpected FormatText output:\n%s", text)
	}
}

func TestParseKinds(t *testing.T) {
	kinds, err := ParseKinds("steps,decision,lessons")
	if err != nil {
		t.Fatalf("ParseKinds error: %v", err)
	}
	if len(kinds) != 3 {
		t.Fatalf("expected 3 kinds, got %v", kinds)
	}
	if _, err := ParseKinds("bogus"); err == nil {
		t.Errorf("expected error for unknown kind")
	}
}
