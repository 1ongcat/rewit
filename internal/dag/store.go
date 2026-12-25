package dag

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FileStore is a zero-CGO append-only JSONL DAG store backed by .rewit/oplog.jsonl.
type FileStore struct {
	mu           sync.RWMutex
	OplogPath    string
	nodes        map[string]StepNode
	children     map[string][]string
	branches     map[string]string
	order        []string
	decisions    []DecisionRecord
	activeBranch string
}

// NewFileStore opens or initializes a FileStore at <workspaceRoot>/.rewit/oplog.jsonl
// and replays existing entries into the in-memory index.
func NewFileStore(workspaceRoot string) (*FileStore, error) {
	if workspaceRoot == "" {
		return nil, errors.New("dag: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("dag: resolve workspace root: %w", err)
	}
	fs := &FileStore{
		OplogPath:    filepath.Join(absRoot, storeDirName, oplogFileName),
		nodes:        make(map[string]StepNode),
		children:     make(map[string][]string),
		branches:     make(map[string]string),
		activeBranch: DefaultBranch,
	}
	if err := fs.load(); err != nil {
		return nil, err
	}
	return fs, nil
}

// Append records a new causal StepNode on its branch (defaulting to activeBranch)
// and persists an OpStep entry to oplog.jsonl.
func (s *FileStore) Append(node StepNode) error {
	_, err := s.AppendNode(node)
	return err
}

// AppendNode is like Append but returns the normalized StepNode (with generated ID/CreatedAt/ParentID).
func (s *FileStore) AppendNode(node StepNode) (StepNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if node.SnapshotID == "" {
		return StepNode{}, errors.New("dag: snapshot_id must be non-empty")
	}
	if node.Branch == "" {
		node.Branch = s.activeBranch
	}
	if err := validateBranch(node.Branch); err != nil {
		return StepNode{}, err
	}
	if node.ID == "" {
		id, err := generateID("step")
		if err != nil {
			return StepNode{}, err
		}
		node.ID = id
	}
	if _, exists := s.nodes[node.ID]; exists {
		return StepNode{}, fmt.Errorf("%w: %s", ErrDuplicateID, node.ID)
	}
	if node.ParentID == "" {
		if headID, ok := s.branches[node.Branch]; ok {
			node.ParentID = headID
		}
	} else if _, ok := s.nodes[node.ParentID]; !ok {
		return StepNode{}, fmt.Errorf("%w: parent %s", ErrNotFound, node.ParentID)
	}
	if node.Seq <= 0 {
		node.Seq = s.nextSeqLocked(node.ParentID)
	}
	if node.CreatedAt.IsZero() {
		node.CreatedAt = time.Now().UTC()
	}
	if node.ArtifactState == "" {
		node.ArtifactState = ArtifactLive
	}
	if node.ExecutionState == "" {
		node.ExecutionState = ExecutionComplete
	}
	normDecision, err := normalizeDecision(node.Decision, node.CreatedAt)
	if err != nil {
		return StepNode{}, err
	}
	node.Decision = normDecision

	entry := OplogEntry{
		Op:        OpStep,
		Node:      &node,
		Decision:  normDecision,
		Branch:    node.Branch,
		Timestamp: node.CreatedAt,
	}
	if err := s.writeEntry(entry); err != nil {
		return StepNode{}, err
	}
	s.applyEntry(entry)
	return node, nil
}

// Get returns the StepNode identified by id.
func (s *FileStore) Get(id string) (StepNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	node, ok := s.nodes[id]
	if !ok {
		return StepNode{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return node, nil
}

// Fork creates a new branch rooted at fromID (sharing its SnapshotID) and switches activeBranch.
func (s *FileStore) Fork(fromID, newBranch string) (StepNode, error) {
	return s.ForkWithDecision(fromID, newBranch, nil)
}

// ForkWithDecision creates a new branch rooted at fromID with an optional Decision record.
func (s *FileStore) ForkWithDecision(fromID, newBranch string, decision *Decision) (StepNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validateBranch(newBranch); err != nil {
		return StepNode{}, err
	}
	if _, exists := s.branches[newBranch]; exists {
		return StepNode{}, fmt.Errorf("%w: %s", ErrBranchExists, newBranch)
	}
	parent, ok := s.nodes[fromID]
	if !ok {
		return StepNode{}, fmt.Errorf("%w: %s", ErrNotFound, fromID)
	}

	id, err := generateID("step")
	if err != nil {
		return StepNode{}, err
	}
	now := time.Now().UTC()
	normDecision, err := normalizeDecision(decision, now)
	if err != nil {
		return StepNode{}, err
	}
	forkNode := StepNode{
		ID:             id,
		Seq:            s.nextSeqLocked(parent.ID),
		ParentID:       parent.ID,
		Branch:         newBranch,
		SnapshotID:     parent.SnapshotID,
		ConversationID: parent.ConversationID,
		SessionID:      parent.SessionID,
		TraceID:        parent.TraceID,
		Note:           fmt.Sprintf("forked from %s (%s)", parent.ID, parent.Branch),
		Decision:       normDecision,
		CreatedAt:      now,
	}

	entry := OplogEntry{
		Op:        OpFork,
		Node:      &forkNode,
		Decision:  normDecision,
		TargetID:  parent.ID,
		Branch:    newBranch,
		Timestamp: now,
	}
	if err := s.writeEntry(entry); err != nil {
		return StepNode{}, err
	}
	s.applyEntry(entry)
	return forkNode, nil
}

// Rewind moves the active branch head to targetID and appends an OpRewind entry to oplog.jsonl.
func (s *FileStore) Rewind(targetID string) (StepNode, error) {
	return s.RewindWithDecision(targetID, nil)
}

// RewindWithDecision moves the active branch head to targetID and optionally records
// the user decision that triggered the rewind in oplog.jsonl.
func (s *FileStore) RewindWithDecision(targetID string, decision *Decision) (StepNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target, ok := s.nodes[targetID]
	if !ok {
		return StepNode{}, fmt.Errorf("%w: %s", ErrNotFound, targetID)
	}

	now := time.Now().UTC()
	normDecision, err := normalizeDecision(decision, now)
	if err != nil {
		return StepNode{}, err
	}

	entry := OplogEntry{
		Op:        OpRewind,
		Decision:  normDecision,
		TargetID:  target.ID,
		Branch:    target.Branch,
		Timestamp: now,
	}
	if err := s.writeEntry(entry); err != nil {
		return StepNode{}, err
	}
	s.applyEntry(entry)
	return target, nil
}

// Head returns the current head node of the active branch.
func (s *FileStore) Head() (StepNode, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	headID, ok := s.branches[s.activeBranch]
	if !ok {
		return StepNode{}, false
	}
	node, exists := s.nodes[headID]
	return node, exists
}

// Branches returns a copy of branch->headID map and the current active branch name.
func (s *FileStore) Branches() (map[string]string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]string, len(s.branches))
	for k, v := range s.branches {
		out[k] = v
	}
	return out, s.activeBranch
}

// Log returns timeline nodes. If branch is non-empty, it walks the causal chain
// from that branch's head to root (returned oldest-first). If branch is empty,
// all recorded nodes are returned in append order.
func (s *FileStore) Log(branch string) ([]StepNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if branch == "" {
		out := make([]StepNode, 0, len(s.order))
		for _, id := range s.order {
			out = append(out, s.nodes[id])
		}
		return out, nil
	}

	headID, ok := s.branches[branch]
	if !ok {
		return nil, nil
	}
	return s.ancestorsLocked(headID)
}

// Ancestors returns the causal path from the root node down to id.
func (s *FileStore) Ancestors(id string) ([]StepNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ancestorsLocked(id)
}

// Children returns direct child nodes of id in append order.
func (s *FileStore) Children(id string) ([]StepNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, ok := s.nodes[id]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	childIDs := s.children[id]
	out := make([]StepNode, 0, len(childIDs))
	for _, cid := range childIDs {
		out = append(out, s.nodes[cid])
	}
	return out, nil
}

// Decisions returns recorded decisions in chronological order. If branch is
// non-empty, only decisions on that branch's ancestor chain (plus any global
// decisions) are returned.
func (s *FileStore) Decisions(branch string) []DecisionRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if branch == "" {
		out := make([]DecisionRecord, len(s.decisions))
		for i, rec := range s.decisions {
			out[i] = cloneDecisionRecord(rec)
		}
		return out
	}

	ancSet := make(map[string]bool)
	if headID, ok := s.branches[branch]; ok {
		if anc, err := s.ancestorsLocked(headID); err == nil {
			for _, n := range anc {
				ancSet[n.ID] = true
			}
		}
	}

	var out []DecisionRecord
	for _, rec := range s.decisions {
		if rec.Decision.Scope == DecisionScopeGlobal {
			out = append(out, cloneDecisionRecord(rec))
			continue
		}
		if rec.Op == OpRewind {
			if rec.Branch == branch {
				out = append(out, cloneDecisionRecord(rec))
			}
			continue
		}
		if ancSet[rec.StepID] {
			out = append(out, cloneDecisionRecord(rec))
		}
	}
	return out
}

// DecisionsInRange returns decisions recorded along the causal path from baseID
// (exclusive) to targetID (inclusive), including rewinds touching that range.
// When includeGlobal is true, all global-scoped decisions are also included so
// downstream handoffs retain cross-branch user constraints.
func (s *FileStore) DecisionsInRange(baseID, targetID string, includeGlobal bool) []DecisionRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rangeSet := make(map[string]bool)
	var targetBranch string
	if targetID != "" {
		if tn, ok := s.nodes[targetID]; ok {
			targetBranch = tn.Branch
		}
		if anc, err := s.ancestorsLocked(targetID); err == nil {
			counting := baseID == ""
			for _, n := range anc {
				if n.ID == baseID {
					counting = true
					continue
				}
				if counting {
					rangeSet[n.ID] = true
				}
			}
		}
	}

	var baseTime time.Time
	if baseID != "" {
		if bn, ok := s.nodes[baseID]; ok {
			baseTime = bn.CreatedAt
		}
	}

	var out []DecisionRecord
	for _, rec := range s.decisions {
		if includeGlobal && rec.Decision.Scope == DecisionScopeGlobal {
			out = append(out, cloneDecisionRecord(rec))
			continue
		}
		if rec.Op == OpRewind {
			if (targetBranch == "" || rec.Branch == targetBranch) &&
				(rangeSet[rec.StepID] || (baseID != "" && rec.StepID == baseID)) &&
				(baseTime.IsZero() || !rec.Timestamp.Before(baseTime)) {
				out = append(out, cloneDecisionRecord(rec))
			}
			continue
		}
		if rangeSet[rec.StepID] {
			out = append(out, cloneDecisionRecord(rec))
		}
	}
	return out
}

// LatestCheckpointID returns the ID of the most recent post-commit/checkpoint
// node, or "" if no checkpoint node exists.
func (s *FileStore) LatestCheckpointID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for i := len(s.order) - 1; i >= 0; i-- {
		id := s.order[i]
		if isCheckpointNote(s.nodes[id].Note) {
			return id
		}
	}
	return ""
}

// MarkVerified marks an existing step node as verified/green (e.g. tests passed)
// and appends an OpVerify entry to oplog.jsonl.
func (s *FileStore) MarkVerified(stepID, verifiedBy string) (StepNode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.nodes[stepID]
	if !ok {
		return StepNode{}, fmt.Errorf("%w: %s", ErrNotFound, stepID)
	}
	n.Verified = true
	if verifiedBy != "" {
		n.VerifiedBy = verifiedBy
	}
	entry := OplogEntry{
		Op:        OpVerify,
		Node:      &n,
		TargetID:  stepID,
		Branch:    n.Branch,
		Timestamp: time.Now().UTC(),
	}
	if err := s.writeEntry(entry); err != nil {
		return StepNode{}, err
	}
	s.applyEntry(entry)
	return s.nodes[stepID], nil
}

// LastVerifiedID returns the most recent verified/green step ID along the
// active branch's ancestor chain, or "" if none exists.
func (s *FileStore) LastVerifiedID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	headID := s.branches[s.activeBranch]
	if headID == "" {
		return ""
	}
	anc, err := s.ancestorsLocked(headID)
	if err != nil {
		return ""
	}
	for i := len(anc) - 1; i >= 0; i-- {
		if anc[i].Verified {
			return anc[i].ID
		}
	}
	return ""
}

// Status returns a TimelineStatus snapshot of the active branch and checkpoint epoch.
func (s *FileStore) Status() TimelineStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	branches := make(map[string]string, len(s.branches))
	for k, v := range s.branches {
		branches[k] = v
	}
	headID := s.branches[s.activeBranch]
	st := TimelineStatus{
		ActiveBranch: s.activeBranch,
		HeadID:       headID,
		Branches:     branches,
	}
	if head, ok := s.nodes[headID]; ok {
		st.HeadSeq = head.Seq
		st.HeadAgentStepIdx = head.AgentStepIdx
		st.HeadSnapshotID = head.SnapshotID
		st.HeadGitRef = head.GitRef
	}

	var cpID string
	for i := len(s.order) - 1; i >= 0; i-- {
		id := s.order[i]
		if isCheckpointNote(s.nodes[id].Note) {
			cpID = id
			break
		}
	}
	st.LatestCheckpointID = cpID

	if headID != "" {
		if anc, err := s.ancestorsLocked(headID); err == nil {
			if st.HeadSeq == 0 {
				st.HeadSeq = len(anc)
			}
			counting := cpID == ""
			for _, n := range anc {
				if n.ID == cpID {
					counting = true
					continue
				}
				if counting {
					st.StepsSinceCheckpoint++
				}
			}
			for i := len(anc) - 1; i >= 0; i-- {
				if anc[i].Verified {
					st.LastGreenID = anc[i].ID
					if anc[i].Seq > 0 {
						st.LastGreenSeq = anc[i].Seq
					} else {
						st.LastGreenSeq = i + 1
					}
					break
				}
			}
		}
	}
	return st
}

func (s *FileStore) nextSeqLocked(parentID string) int {
	if parentID == "" {
		return 1
	}
	if parent, ok := s.nodes[parentID]; ok && parent.Seq > 0 {
		return parent.Seq + 1
	}
	if anc, err := s.ancestorsLocked(parentID); err == nil {
		return len(anc) + 1
	}
	return 1
}

func (s *FileStore) ancestorsLocked(id string) ([]StepNode, error) {
	if _, ok := s.nodes[id]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	var rev []StepNode
	cur := id
	for cur != "" {
		n, ok := s.nodes[cur]
		if !ok {
			break
		}
		rev = append(rev, n)
		cur = n.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

func isCheckpointNote(note string) bool {
	return note == "post-commit" || note == "checkpoint" ||
		strings.HasPrefix(note, "post-commit:") || strings.HasPrefix(note, "checkpoint:")
}

func validateBranch(branch string) error {
	if strings.TrimSpace(branch) == "" || strings.ContainsAny(branch, " \t\r\n/\\") {
		return fmt.Errorf("%w: %q", ErrInvalidBranch, branch)
	}
	return nil
}

func generateID(prefix string) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("dag: generate id: %w", err)
	}
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(b[:])), nil
}
