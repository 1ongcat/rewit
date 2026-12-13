package dag

import (
	"errors"
	"strings"
	"testing"
)

func TestFileStore_StepForkRewindAndReload(t *testing.T) {
	ws := t.TempDir()

	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	// Empty store has no head.
	if _, ok := store.Head(); ok {
		t.Fatal("expected no head in empty store")
	}

	// Step 1 on main.
	n1, err := store.AppendNode(StepNode{
		ID:             "s1",
		SnapshotID:     "snap_1",
		ConversationID: "conv_abc",
		SessionID:      "sess_1",
		TraceID:        "trace_1",
		Note:           "initial edit",
	})
	if err != nil {
		t.Fatalf("AppendNode s1 failed: %v", err)
	}
	if n1.Branch != DefaultBranch || n1.ParentID != "" {
		t.Fatalf("unexpected n1: %+v", n1)
	}

	// Step 2 auto-links ParentID -> s1.
	n2, err := store.AppendNode(StepNode{
		ID:         "s2",
		SnapshotID: "snap_2",
	})
	if err != nil {
		t.Fatalf("AppendNode s2 failed: %v", err)
	}
	if n2.ParentID != "s1" || n2.Branch != DefaultBranch {
		t.Fatalf("unexpected n2: %+v", n2)
	}

	// Fork from s1 into branch "alt".
	forkNode, err := store.Fork("s1", "alt")
	if err != nil {
		t.Fatalf("Fork failed: %v", err)
	}
	if forkNode.ParentID != "s1" || forkNode.SnapshotID != "snap_1" || forkNode.Branch != "alt" {
		t.Fatalf("unexpected forkNode: %+v", forkNode)
	}
	if forkNode.ConversationID != "conv_abc" {
		t.Fatalf("expected fork to inherit ConversationID, got %q", forkNode.ConversationID)
	}

	// Step 3 on active branch "alt".
	n3, err := store.AppendNode(StepNode{
		ID:         "s3",
		SnapshotID: "snap_3",
	})
	if err != nil {
		t.Fatalf("AppendNode s3 failed: %v", err)
	}
	if n3.Branch != "alt" || n3.ParentID != forkNode.ID {
		t.Fatalf("unexpected n3: %+v", n3)
	}

	// Rewind back to s1 on main.
	rewound, err := store.Rewind("s1")
	if err != nil {
		t.Fatalf("Rewind failed: %v", err)
	}
	if rewound.ID != "s1" {
		t.Fatalf("rewound = %q, want s1", rewound.ID)
	}
	head, ok := store.Head()
	if !ok || head.ID != "s1" || head.Branch != DefaultBranch {
		t.Fatalf("unexpected head after rewind: ok=%v, head=%+v", ok, head)
	}

	// Step 4 after rewind on main should have ParentID == s1.
	n4, err := store.AppendNode(StepNode{
		ID:         "s4",
		SnapshotID: "snap_4",
	})
	if err != nil {
		t.Fatalf("AppendNode s4 failed: %v", err)
	}
	if n4.ParentID != "s1" {
		t.Fatalf("expected s4 ParentID=s1, got %q", n4.ParentID)
	}

	// Reload from disk and verify full state matches.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload NewFileStore failed: %v", err)
	}
	reloadedHead, ok := reloaded.Head()
	if !ok || reloadedHead.ID != "s4" {
		t.Fatalf("reloaded head = %+v (ok=%v), want s4", reloadedHead, ok)
	}

	mainLog, err := reloaded.Log(DefaultBranch)
	if err != nil {
		t.Fatalf("Log(main) failed: %v", err)
	}
	if len(mainLog) != 2 || mainLog[0].ID != "s1" || mainLog[1].ID != "s4" {
		t.Fatalf("unexpected main log after rewind: %+v", mainLog)
	}

	allLog, err := reloaded.Log("")
	if err != nil {
		t.Fatalf("Log(\"\") failed: %v", err)
	}
	if len(allLog) != 5 {
		t.Fatalf("expected 5 total nodes in oplog, got %d", len(allLog))
	}

	children, err := reloaded.Children("s1")
	if err != nil {
		t.Fatalf("Children(s1) failed: %v", err)
	}
	if len(children) != 3 {
		t.Fatalf("expected 3 children of s1 (s2, forkNode, s4), got %d", len(children))
	}
}

func TestFileStore_ValidationAndErrors(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Append(StepNode{ID: "s1", SnapshotID: "snap_1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(StepNode{ID: "s1", SnapshotID: "snap_2"}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("expected ErrDuplicateID, got: %v", err)
	}
	if err := store.Append(StepNode{ID: "s2", ParentID: "missing", SnapshotID: "snap_2"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing parent, got: %v", err)
	}
	if _, err := store.Fork("missing", "b2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for fork source, got: %v", err)
	}
	if _, err := store.Fork("s1", DefaultBranch); !errors.Is(err, ErrBranchExists) {
		t.Fatalf("expected ErrBranchExists, got: %v", err)
	}
	if _, err := store.Fork("s1", "bad/branch"); !errors.Is(err, ErrInvalidBranch) {
		t.Fatalf("expected ErrInvalidBranch, got: %v", err)
	}
	if _, err := store.Rewind("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for rewind, got: %v", err)
	}
}

func TestFileStore_RenderTree(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.AppendNode(StepNode{ID: "s1", SnapshotID: "snap_1", Note: "init"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s2", SnapshotID: "snap_2", Note: "broken"}); err != nil {
		t.Fatal(err)
	}
	forkNode, err := store.Fork("s1", "alt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s3", SnapshotID: "snap_3", Note: "alt fix"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Rewind("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s4", SnapshotID: "snap_4", Note: "clean fix"}); err != nil {
		t.Fatal(err)
	}

	ascii, err := store.RenderTree(TreeASCII)
	if err != nil {
		t.Fatalf("RenderTree(ascii) failed: %v", err)
	}
	for _, want := range []string{"s1 [main]", "|-- s2 [main]", forkNode.ID + " [alt]", "`-- s3 [alt]", "`-- s4 [main] *HEAD", "|\n"} {
		if !strings.Contains(ascii, want) {
			t.Fatalf("ascii tree missing %q:\n%s", want, ascii)
		}
	}

	mermaid, err := store.RenderTree(TreeMermaid)
	if err != nil {
		t.Fatalf("RenderTree(mermaid) failed: %v", err)
	}
	if !strings.HasPrefix(mermaid, "flowchart TD\n") || !strings.Contains(mermaid, "s1 --> s4") {
		t.Fatalf("unexpected mermaid output:\n%s", mermaid)
	}
}

func TestFileStore_RenderTreeFromCheckpoint(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "old1", SnapshotID: "snap_old1", Note: "before commit"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "cp1", SnapshotID: "snap_cp1", Note: "post-commit"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "cur1", SnapshotID: "snap_cur1", Note: "after commit"}); err != nil {
		t.Fatal(err)
	}

	cpID := store.LatestCheckpointID()
	if cpID != "cp1" {
		t.Fatalf("LatestCheckpointID() = %q, want cp1", cpID)
	}

	ascii, err := store.RenderTreeFrom(TreeASCII, cpID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ascii, "old1") || !strings.Contains(ascii, "cp1") || !strings.Contains(ascii, "cur1") {
		t.Fatalf("expected tree rooted at cp1 without old1:\n%s", ascii)
	}

	mermaid, err := store.RenderTreeFrom(TreeMermaid, cpID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mermaid, "old1") || !strings.Contains(mermaid, "cp1 --> cur1") {
		t.Fatalf("expected mermaid rooted at cp1 without old1:\n%s", mermaid)
	}
}

func TestFileStore_MarkVerifiedAndLastVerifiedID(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.AppendNode(StepNode{ID: "s1", SnapshotID: "snap_1", Note: "init"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkVerified(s1.ID, "go test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s2", SnapshotID: "snap_2", Note: "wip-broken"}); err != nil {
		t.Fatal(err)
	}

	if got := store.LastVerifiedID(); got != "s1" {
		t.Fatalf("LastVerifiedID() = %q, want s1", got)
	}

	// Reload from disk to verify OpVerify persistence.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.LastVerifiedID(); got != "s1" {
		t.Fatalf("reloaded LastVerifiedID() = %q, want s1", got)
	}
	ascii, err := reloaded.RenderTree(TreeASCII)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ascii, "[green]") {
		t.Fatalf("expected [green] badge in tree output:\n%s", ascii)
	}
}

func TestFileStore_Status(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "old", SnapshotID: "snap_0", Note: "pre"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "cp1", SnapshotID: "snap_1", Note: "post-commit"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s1", SnapshotID: "snap_2", Note: "edit", Verified: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendNode(StepNode{ID: "s2", SnapshotID: "snap_3", Note: "wip"}); err != nil {
		t.Fatal(err)
	}

	st := store.Status()
	if st.ActiveBranch != "main" || st.HeadID != "s2" || st.LatestCheckpointID != "cp1" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.StepsSinceCheckpoint != 2 || st.LastGreenID != "s1" {
		t.Fatalf("expected steps_since_checkpoint=2 and last_green_id=s1, got %+v", st)
	}
}

func TestFileStore_DecisionsPersistenceAndScoping(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	s1, err := store.AppendNode(StepNode{
		ID:         "s1",
		SnapshotID: "snap_1",
		Note:       "baseline",
		Decision: &Decision{
			Question:  "CGO policy",
			Choice:    "Keep core pure Go without CGO",
			Rejected:  []string{"mattn/go-sqlite3"},
			Rationale: "Zero external runtime dependency on darwin/arm64",
			Scope:     DecisionScopeGlobal,
		},
	})
	if err != nil {
		t.Fatalf("AppendNode with global decision failed: %v", err)
	}
	if s1.Decision == nil || s1.Decision.DecidedBy != "user" || s1.Decision.Scope != DecisionScopeGlobal {
		t.Fatalf("unexpected normalized decision: %+v", s1.Decision)
	}

	// Invalid scope should fail.
	if _, err := store.AppendNode(StepNode{
		ID:         "s_bad",
		SnapshotID: "snap_bad",
		Decision:   &Decision{Choice: "x", Scope: "invalid"},
	}); !errors.Is(err, ErrInvalidDecisionScope) {
		t.Fatalf("expected ErrInvalidDecisionScope, got %v", err)
	}

	cp, err := store.AppendNode(StepNode{ID: "cp1", SnapshotID: "snap_cp", Note: "post-commit"})
	if err != nil {
		t.Fatal(err)
	}

	forkNode, err := store.ForkWithDecision(cp.ID, "exp-a", &Decision{
		Choice:    "Use JSONL oplog",
		Rejected:  []string{"embedded kv"},
		Rationale: "Human-readable and append-only",
		Scope:     DecisionScopeBranch,
	})
	if err != nil {
		t.Fatalf("ForkWithDecision failed: %v", err)
	}

	if _, err := store.RewindWithDecision(cp.ID, &Decision{
		Choice:    "Drop exp-a and return to baseline",
		Rationale: "Simpler patch on main",
		Scope:     DecisionScopeBranch,
	}); err != nil {
		t.Fatalf("RewindWithDecision failed: %v", err)
	}

	sMain, err := store.AppendNode(StepNode{
		ID:         "s_main",
		Branch:     DefaultBranch,
		SnapshotID: "snap_main",
		Note:       "main impl",
		Decision: &Decision{
			Choice:    "Attach Decision as first-class field on StepNode",
			Rejected:  []string{"reuse Claim only"},
			Rationale: "Direct causal provenance on tree and commit summary",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reload from disk and verify decisions survive round-trip.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	all := reloaded.Decisions("")
	if len(all) != 4 {
		t.Fatalf("expected 4 total decisions after reload, got %d: %+v", len(all), all)
	}

	// Branch query on exp-a should include global s1 + exp-a fork decision, but not s_main.
	expDecisions := reloaded.Decisions("exp-a")
	if len(expDecisions) != 2 {
		t.Fatalf("expected 2 decisions for exp-a (global + fork), got %d: %+v", len(expDecisions), expDecisions)
	}
	if expDecisions[0].StepID != s1.ID || expDecisions[1].StepID != forkNode.ID {
		t.Fatalf("unexpected exp-a decisions: %+v", expDecisions)
	}

	// Range query for commit summary (includeGlobal=false) excludes pre-checkpoint s1.
	commitRange := reloaded.DecisionsInRange(cp.ID, sMain.ID, false)
	if len(commitRange) != 2 {
		t.Fatalf("expected 2 decisions in commit range (rewind + s_main), got %d: %+v", len(commitRange), commitRange)
	}

	// Range query for handoff (includeGlobal=true) retains pre-checkpoint global decision s1.
	handoffRange := reloaded.DecisionsInRange(cp.ID, sMain.ID, true)
	if len(handoffRange) != 3 {
		t.Fatalf("expected 3 decisions in handoff range (global + rewind + s_main), got %d: %+v", len(handoffRange), handoffRange)
	}

	ascii, err := reloaded.RenderTree(TreeASCII)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ascii, "[decision/global:") || !strings.Contains(ascii, "[decision:") {
		t.Fatalf("expected decision badges in ASCII tree:\n%s", ascii)
	}
}

func TestFileStore_DecisionIntentAndOpinions(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	n, err := store.AppendNode(StepNode{
		ID:         "s_intent",
		SnapshotID: "snap_intent",
		Note:       "design-archive",
		Decision: &Decision{
			Intent:      "  keep LLM context under 64KiB per archive  ",
			Constraints: []string{" zero-CGO ", "", "append-only"},
			Choice:      "Rotate pre-checkpoint oplog to dated 64KiB chunks",
			Opinions: []Opinion{
				{
					Author:      " reviewer-a ",
					Role:        " architect ",
					Stance:      "SUGGEST",
					Suggestion:  "Keep active oplog.jsonl unsharded ",
					Reasoning:   " Avoid breaking flock and watch ",
					EvidenceRef: "internal/dag/oplog.go",
					Adopted:     true,
				},
				{}, // empty opinion should be dropped
			},
		},
	})
	if err != nil {
		t.Fatalf("AppendNode: %v", err)
	}
	if n.Decision.Intent != "keep LLM context under 64KiB per archive" {
		t.Fatalf("unexpected intent: %q", n.Decision.Intent)
	}
	if len(n.Decision.Constraints) != 2 || n.Decision.Constraints[0] != "zero-CGO" {
		t.Fatalf("unexpected constraints: %+v", n.Decision.Constraints)
	}
	if len(n.Decision.Opinions) != 1 || n.Decision.Opinions[0].Stance != "suggest" || !n.Decision.Opinions[0].Adopted {
		t.Fatalf("unexpected opinions: %+v", n.Decision.Opinions)
	}

	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	recs := reloaded.Decisions("")
	if len(recs) != 1 {
		t.Fatalf("expected 1 decision, got %d", len(recs))
	}
	if recs[0].Decision.Intent != "keep LLM context under 64KiB per archive" ||
		len(recs[0].Decision.Opinions) != 1 ||
		recs[0].Decision.Opinions[0].Author != "reviewer-a" {
		t.Fatalf("unexpected reloaded decision: %+v", recs[0].Decision)
	}

	// Mutating returned slice must not affect internal store state.
	recs[0].Decision.Opinions[0].Author = "mutated"
	recs2 := reloaded.Decisions("")
	if recs2[0].Decision.Opinions[0].Author != "reviewer-a" {
		t.Fatalf("expected deep-cloned opinions, got %q", recs2[0].Decision.Opinions[0].Author)
	}
}

func TestFileStore_SeqAndAgentStepIdx(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	idx0 := 0
	n1, err := store.AppendNode(StepNode{
		ID:           "s1",
		SnapshotID:   "snap_1",
		AgentStepIdx: &idx0,
		Verified:     true,
		Note:         "green base",
	})
	if err != nil {
		t.Fatal(err)
	}
	if n1.Seq != 1 || n1.AgentStepIdx == nil || *n1.AgentStepIdx != 0 {
		t.Fatalf("unexpected n1 seq/agent_step_idx: %+v", n1)
	}

	idx19 := 19
	n2, err := store.AppendNode(StepNode{
		ID:           "s2",
		SnapshotID:   "snap_2",
		AgentStepIdx: &idx19,
		Note:         "edit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if n2.Seq != 2 || n2.AgentStepIdx == nil || *n2.AgentStepIdx != 19 {
		t.Fatalf("unexpected n2 seq/agent_step_idx: %+v", n2)
	}

	forkNode, err := store.Fork("s1", "alt")
	if err != nil {
		t.Fatal(err)
	}
	if forkNode.Seq != 2 {
		t.Fatalf("expected forkNode.Seq=2, got %d", forkNode.Seq)
	}
	if _, err := store.Rewind("s2"); err != nil {
		t.Fatal(err)
	}

	st := store.Status()
	if st.HeadSeq != 2 || st.HeadAgentStepIdx == nil || *st.HeadAgentStepIdx != 19 || st.LastGreenSeq != 1 {
		t.Fatalf("unexpected status seq fields: %+v", st)
	}
}
