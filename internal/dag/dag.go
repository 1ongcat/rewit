// Package dag models the causal timeline tree (steps, branches, rewind, fork).
package dag

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewit/internal/flock"
)

const (
	// DefaultBranch is the initial timeline branch name.
	DefaultBranch = "main"
	storeDirName  = ".rewit"
	oplogFileName = "oplog.jsonl"
)

var (
	// ErrNotFound is returned when a requested step node does not exist.
	ErrNotFound = errors.New("dag: node not found")
	// ErrDuplicateID is returned when appending a node with an existing ID.
	ErrDuplicateID = errors.New("dag: duplicate node id")
	// ErrInvalidBranch is returned when a branch name is empty or invalid.
	ErrInvalidBranch = errors.New("dag: invalid branch name")
	// ErrBranchExists is returned when forking into an already existing branch.
	ErrBranchExists = errors.New("dag: branch already exists")
	// ErrInvalidDecisionScope is returned when a decision scope is unsupported.
	ErrInvalidDecisionScope = errors.New("dag: invalid decision scope")
)

// DecisionScope defines the causal lifetime of a recorded decision.
type DecisionScope string

const (
	DecisionScopeBranch DecisionScope = "branch"
	DecisionScopeGlobal DecisionScope = "global"
)

// Decision records an explicit user (or agent) architectural/workflow choice
// attached to a causal step or timeline transition (step, fork, rewind, apply).
type Decision struct {
	Question  string        `json:"question,omitempty"`
	Choice    string        `json:"choice"`
	Rejected  []string      `json:"rejected,omitempty"`
	Rationale string        `json:"rationale,omitempty"`
	Scope     DecisionScope `json:"scope,omitempty"`
	DecidedBy string        `json:"decided_by,omitempty"`
	DecidedAt time.Time     `json:"decided_at,omitempty"`
}

// IsEmpty reports whether the decision carries no choice.
func (d Decision) IsEmpty() bool {
	return strings.TrimSpace(d.Choice) == ""
}

// DecisionRecord pairs a Decision with its causal timeline context.
type DecisionRecord struct {
	Op        OpKind    `json:"op"`
	StepID    string    `json:"step_id"`
	Branch    string    `json:"branch"`
	Decision  Decision  `json:"decision"`
	Timestamp time.Time `json:"timestamp"`
}

// OpKind identifies an append-only operation in oplog.jsonl.
type OpKind string

const (
	OpStep   OpKind = "step"
	OpRewind OpKind = "rewind"
	OpFork   OpKind = "fork"
	OpVerify OpKind = "verify"
)

// StepNode represents a single causal node in the rewit timeline DAG.
type StepNode struct {
	ID             string    `json:"id"`
	ParentID       string    `json:"parent_id,omitempty"`
	Branch         string    `json:"branch"`
	SnapshotID     string    `json:"snapshot_id"`
	GitRef         string    `json:"git_ref,omitempty"`
	ConversationID string    `json:"conversation_id,omitempty"`
	SessionID      string    `json:"session_id,omitempty"`
	TraceID        string    `json:"trace_id,omitempty"`
	Note           string    `json:"note,omitempty"`
	Verified       bool      `json:"verified,omitempty"`
	VerifiedBy     string    `json:"verified_by,omitempty"`
	Decision       *Decision `json:"decision,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// OplogEntry represents one immutable line in .rewit/oplog.jsonl.
type OplogEntry struct {
	Op        OpKind    `json:"op"`
	Node      *StepNode `json:"node,omitempty"`
	Decision  *Decision `json:"decision,omitempty"`
	TargetID  string    `json:"target_id,omitempty"`
	Branch    string    `json:"branch"`
	Timestamp time.Time `json:"timestamp"`
}

// Store persists and queries causal timeline nodes.
type Store interface {
	Append(node StepNode) error
	Get(id string) (StepNode, error)
	Fork(fromID, newBranch string) (StepNode, error)
}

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
	if node.CreatedAt.IsZero() {
		node.CreatedAt = time.Now().UTC()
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

// TreeFormat selects the output format for RenderTree.
type TreeFormat string

const (
	TreeASCII   TreeFormat = "ascii"
	TreeMermaid TreeFormat = "mermaid"
)

// LatestCheckpointID returns the ID of the most recent post-commit/checkpoint
// node, or "" if no checkpoint node exists.
func (s *FileStore) LatestCheckpointID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for i := len(s.order) - 1; i >= 0; i-- {
		id := s.order[i]
		note := s.nodes[id].Note
		if note == "post-commit" || note == "checkpoint" ||
			strings.HasPrefix(note, "post-commit:") || strings.HasPrefix(note, "checkpoint:") {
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

// TimelineStatus summarizes the current intra-commit causal timeline state.
type TimelineStatus struct {
	ActiveBranch         string            `json:"active_branch"`
	HeadID               string            `json:"head_id,omitempty"`
	HeadSnapshotID       string            `json:"head_snapshot_id,omitempty"`
	HeadGitRef           string            `json:"head_git_ref,omitempty"`
	LatestCheckpointID   string            `json:"latest_checkpoint_id,omitempty"`
	StepsSinceCheckpoint int               `json:"steps_since_checkpoint"`
	LastGreenID          string            `json:"last_green_id,omitempty"`
	Branches             map[string]string `json:"branches,omitempty"`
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
		st.HeadSnapshotID = head.SnapshotID
		st.HeadGitRef = head.GitRef
	}

	var cpID string
	for i := len(s.order) - 1; i >= 0; i-- {
		id := s.order[i]
		note := s.nodes[id].Note
		if note == "post-commit" || note == "checkpoint" ||
			strings.HasPrefix(note, "post-commit:") || strings.HasPrefix(note, "checkpoint:") {
			cpID = id
			break
		}
	}
	st.LatestCheckpointID = cpID

	if headID != "" {
		if anc, err := s.ancestorsLocked(headID); err == nil {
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
					break
				}
			}
		}
	}
	return st
}

// RenderTree renders the causal DAG as a pure 7-bit ASCII tree (with a spacing
// line between steps) or a Mermaid flowchart.
func (s *FileStore) RenderTree(format TreeFormat) (string, error) {
	return s.RenderTreeFrom(format, "")
}

// RenderTreeFrom renders the causal DAG starting from rootID (or all roots when
// rootID is empty).
func (s *FileStore) RenderTreeFrom(format TreeFormat, rootID string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if format == "" {
		format = TreeASCII
	}
	if rootID != "" {
		if _, ok := s.nodes[rootID]; !ok {
			return "", fmt.Errorf("%w: %s", ErrNotFound, rootID)
		}
	}

	headID := s.branches[s.activeBranch]

	switch format {
	case TreeASCII:
		var b strings.Builder
		var roots []string
		if rootID != "" {
			roots = []string{rootID}
		} else {
			for _, id := range s.order {
				if s.nodes[id].ParentID == "" {
					roots = append(roots, id)
				}
			}
		}
		for i, rID := range roots {
			if i > 0 {
				b.WriteByte('\n')
			}
			s.renderASCIINode(&b, rID, "", true, true, headID)
		}
		return b.String(), nil

	case TreeMermaid:
		var b strings.Builder
		b.WriteString("flowchart TD\n")
		var include map[string]bool
		if rootID != "" {
			include = s.subtreeSetLocked(rootID)
		}
		headIncluded := headID != "" && (include == nil || include[headID])
		for _, id := range s.order {
			if include != nil && !include[id] {
				continue
			}
			n := s.nodes[id]
			label := formatNodeLabel(n, id == headID)
			label = strings.ReplaceAll(label, `"`, `'`)
			fmt.Fprintf(&b, "  %s[\"%s\"]\n", id, label)
			if n.ParentID != "" && id != rootID && (include == nil || include[n.ParentID]) {
				fmt.Fprintf(&b, "  %s --> %s\n", n.ParentID, id)
			}
		}
		if headIncluded {
			fmt.Fprintf(&b, "  style %s stroke-width:3px\n", headID)
		}
		return b.String(), nil

	default:
		return "", fmt.Errorf("dag: unsupported tree format %q (use ascii or mermaid)", format)
	}
}

func (s *FileStore) subtreeSetLocked(rootID string) map[string]bool {
	set := map[string]bool{rootID: true}
	queue := []string{rootID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, kid := range s.children[cur] {
			if !set[kid] {
				set[kid] = true
				queue = append(queue, kid)
			}
		}
	}
	return set
}

func (s *FileStore) renderASCIINode(b *strings.Builder, id, prefix string, isRoot, isLast bool, headID string) {
	n := s.nodes[id]
	label := formatNodeLabel(n, id == headID)

	if isRoot {
		b.WriteString(label)
		b.WriteByte('\n')
	} else {
		connector := "|-- "
		if isLast {
			connector = "`-- "
		}
		b.WriteString(prefix)
		b.WriteString(connector)
		b.WriteString(label)
		b.WriteByte('\n')
	}

	childPrefix := prefix
	if !isRoot {
		if isLast {
			childPrefix += "    "
		} else {
			childPrefix += "|   "
		}
	}

	kids := s.children[id]
	for i, kidID := range kids {
		// Spacing line between steps for readability.
		b.WriteString(childPrefix)
		b.WriteString("|\n")
		s.renderASCIINode(b, kidID, childPrefix, false, i == len(kids)-1, headID)
	}
}

func formatNodeLabel(n StepNode, isHead bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s]", n.ID, n.Branch)
	if isHead {
		b.WriteString(" *HEAD")
	}
	if n.Verified {
		b.WriteString(" [green]")
	}
	if n.GitRef != "" {
		fmt.Fprintf(&b, " <%s>", n.GitRef)
	}
	fmt.Fprintf(&b, " (%s)", n.SnapshotID)
	if n.Note != "" {
		fmt.Fprintf(&b, " %q", n.Note)
	}
	if n.Decision != nil && !n.Decision.IsEmpty() {
		tag := "decision"
		if n.Decision.Scope == DecisionScopeGlobal {
			tag = "decision/global"
		}
		fmt.Fprintf(&b, " [%s: %s]", tag, truncateLabel(n.Decision.Choice, 48))
	}
	return b.String()
}

func truncateLabel(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max || max < 4 {
		return string(r)
	}
	return string(r[:max-3]) + "..."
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

func (s *FileStore) load() error {
	if _, err := os.Stat(s.OplogPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return flock.WithRLock(s.OplogPath+".lock", func() error {
		f, err := os.Open(s.OplogPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dag: open oplog: %w", err)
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
			var entry OplogEntry
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				return fmt.Errorf("dag: parse oplog line %d: %w", lineNum, err)
			}
			s.applyEntry(entry)
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("dag: scan oplog: %w", err)
		}
		return nil
	})
}

func (s *FileStore) writeEntry(entry OplogEntry) error {
	if err := os.MkdirAll(filepath.Dir(s.OplogPath), 0o755); err != nil {
		return fmt.Errorf("dag: create oplog dir: %w", err)
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("dag: marshal oplog entry: %w", err)
	}
	data = append(data, '\n')

	return flock.WithLock(s.OplogPath+".lock", func() error {
		f, err := os.OpenFile(s.OplogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("dag: open oplog for append: %w", err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("dag: append oplog: %w", err)
		}
		return f.Close()
	})
}

func (s *FileStore) applyEntry(entry OplogEntry) {
	switch entry.Op {
	case OpStep, OpFork:
		if entry.Node == nil {
			return
		}
		n := *entry.Node
		if n.Decision == nil && entry.Decision != nil {
			d := cloneDecision(*entry.Decision)
			n.Decision = &d
		}
		s.nodes[n.ID] = n
		s.order = append(s.order, n.ID)
		if n.ParentID != "" {
			s.children[n.ParentID] = append(s.children[n.ParentID], n.ID)
		}
		s.branches[n.Branch] = n.ID
		s.activeBranch = n.Branch
		if n.Decision != nil && !n.Decision.IsEmpty() {
			ts := entry.Timestamp
			if ts.IsZero() {
				ts = n.CreatedAt
			}
			s.decisions = append(s.decisions, DecisionRecord{
				Op:        entry.Op,
				StepID:    n.ID,
				Branch:    n.Branch,
				Decision:  cloneDecision(*n.Decision),
				Timestamp: ts,
			})
		}
	case OpRewind:
		if entry.TargetID != "" && entry.Branch != "" {
			s.branches[entry.Branch] = entry.TargetID
			s.activeBranch = entry.Branch
		}
		if entry.Decision != nil && !entry.Decision.IsEmpty() {
			s.decisions = append(s.decisions, DecisionRecord{
				Op:        OpRewind,
				StepID:    entry.TargetID,
				Branch:    entry.Branch,
				Decision:  cloneDecision(*entry.Decision),
				Timestamp: entry.Timestamp,
			})
		}
	case OpVerify:
		if entry.TargetID != "" {
			if n, ok := s.nodes[entry.TargetID]; ok {
				n.Verified = true
				if entry.Node != nil && entry.Node.VerifiedBy != "" {
					n.VerifiedBy = entry.Node.VerifiedBy
				}
				s.nodes[entry.TargetID] = n
			}
		}
	}
}

func normalizeDecision(d *Decision, fallbackTime time.Time) (*Decision, error) {
	if d == nil {
		return nil, nil
	}
	choice := strings.TrimSpace(d.Choice)
	if choice == "" {
		return nil, nil
	}
	scope := DecisionScope(strings.ToLower(strings.TrimSpace(string(d.Scope))))
	if scope == "" {
		scope = DecisionScopeBranch
	}
	if scope != DecisionScopeBranch && scope != DecisionScopeGlobal {
		return nil, fmt.Errorf("%w: %q (expected branch or global)", ErrInvalidDecisionScope, d.Scope)
	}
	decidedBy := strings.TrimSpace(d.DecidedBy)
	if decidedBy == "" {
		decidedBy = "user"
	}
	var rejected []string
	for _, r := range d.Rejected {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			rejected = append(rejected, trimmed)
		}
	}
	decidedAt := d.DecidedAt
	if decidedAt.IsZero() {
		decidedAt = fallbackTime
	}
	out := &Decision{
		Question:  strings.TrimSpace(d.Question),
		Choice:    choice,
		Rejected:  rejected,
		Rationale: strings.TrimSpace(d.Rationale),
		Scope:     scope,
		DecidedBy: decidedBy,
		DecidedAt: decidedAt,
	}
	return out, nil
}

func cloneDecision(d Decision) Decision {
	if len(d.Rejected) > 0 {
		rej := make([]string, len(d.Rejected))
		copy(rej, d.Rejected)
		d.Rejected = rej
	}
	return d
}

func cloneDecisionRecord(rec DecisionRecord) DecisionRecord {
	rec.Decision = cloneDecision(rec.Decision)
	return rec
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
