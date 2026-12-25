// Package dag models the causal timeline tree (steps, branches, rewind, fork).
package dag

import (
	"errors"
	"fmt"
	"strings"
	"time"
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

// Opinion records a collaborator's (human reviewer, subagent, or peer agent)
// advice, stance, and underlying reasoning on a Decision.
type Opinion struct {
	Author      string `json:"author"`
	Role        string `json:"role,omitempty"`
	Stance      string `json:"stance,omitempty"`
	Suggestion  string `json:"suggestion"`
	Reasoning   string `json:"reasoning,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
	Adopted     bool   `json:"adopted,omitempty"`
}

// Decision records an explicit user (or agent) architectural/workflow choice
// attached to a causal step or timeline transition (step, fork, rewind, apply),
// including the user's underlying intent and any collaborator opinions.
type Decision struct {
	Intent      string        `json:"intent,omitempty"`
	Constraints []string      `json:"constraints,omitempty"`
	Question    string        `json:"question,omitempty"`
	Choice      string        `json:"choice"`
	Rejected    []string      `json:"rejected,omitempty"`
	Rationale   string        `json:"rationale,omitempty"`
	Opinions    []Opinion     `json:"opinions,omitempty"`
	Scope       DecisionScope `json:"scope,omitempty"`
	DecidedBy   string        `json:"decided_by,omitempty"`
	DecidedAt   time.Time     `json:"decided_at,omitempty"`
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
	ID              string         `json:"id"`
	Seq             int            `json:"seq,omitempty"`
	ParentID        string         `json:"parent_id,omitempty"`
	Branch          string         `json:"branch"`
	SnapshotID      string         `json:"snapshot_id"`
	GitRef          string         `json:"git_ref,omitempty"`
	ConversationID  string         `json:"conversation_id,omitempty"`
	SessionID       string         `json:"session_id,omitempty"`
	TraceID         string         `json:"trace_id,omitempty"`
	AgentStepIdx    *int           `json:"agent_step_idx,omitempty"`
	Note            string         `json:"note,omitempty"`
	Verified        bool           `json:"verified,omitempty"`
	VerifiedBy      string         `json:"verified_by,omitempty"`
	Decision        *Decision      `json:"decision,omitempty"`
	ArtifactState   ArtifactState  `json:"artifact_state,omitempty"`
	ExecutionState  ExecutionState `json:"execution_state,omitempty"`
	InputArtifacts  []string       `json:"input_artifacts,omitempty"`
	OutputArtifacts []string       `json:"output_artifacts,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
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

// TreeFormat selects the output format for RenderTree.
type TreeFormat string

const (
	TreeASCII   TreeFormat = "ascii"
	TreeMermaid TreeFormat = "mermaid"
)

// TimelineStatus summarizes the current intra-commit causal timeline state.
type TimelineStatus struct {
	ActiveBranch         string            `json:"active_branch"`
	HeadID               string            `json:"head_id,omitempty"`
	HeadSeq              int               `json:"head_seq,omitempty"`
	HeadAgentStepIdx     *int              `json:"head_agent_step_idx,omitempty"`
	HeadSnapshotID       string            `json:"head_snapshot_id,omitempty"`
	HeadGitRef           string            `json:"head_git_ref,omitempty"`
	LatestCheckpointID   string            `json:"latest_checkpoint_id,omitempty"`
	StepsSinceCheckpoint int               `json:"steps_since_checkpoint"`
	LastGreenID          string            `json:"last_green_id,omitempty"`
	LastGreenSeq         int               `json:"last_green_seq,omitempty"`
	Branches             map[string]string `json:"branches,omitempty"`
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
	var constraints []string
	for _, c := range d.Constraints {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			constraints = append(constraints, trimmed)
		}
	}
	var opinions []Opinion
	for _, op := range d.Opinions {
		normOp := Opinion{
			Author:      strings.TrimSpace(op.Author),
			Role:        strings.TrimSpace(op.Role),
			Stance:      strings.ToLower(strings.TrimSpace(op.Stance)),
			Suggestion:  strings.TrimSpace(op.Suggestion),
			Reasoning:   strings.TrimSpace(op.Reasoning),
			EvidenceRef: strings.TrimSpace(op.EvidenceRef),
			Adopted:     op.Adopted,
		}
		if normOp.Author == "" && normOp.Suggestion == "" && normOp.Reasoning == "" {
			continue
		}
		if normOp.Author == "" {
			normOp.Author = "collaborator"
		}
		opinions = append(opinions, normOp)
	}
	decidedAt := d.DecidedAt
	if decidedAt.IsZero() {
		decidedAt = fallbackTime
	}
	out := &Decision{
		Intent:      strings.TrimSpace(d.Intent),
		Constraints: constraints,
		Question:    strings.TrimSpace(d.Question),
		Choice:      choice,
		Rejected:    rejected,
		Rationale:   strings.TrimSpace(d.Rationale),
		Opinions:    opinions,
		Scope:       scope,
		DecidedBy:   decidedBy,
		DecidedAt:   decidedAt,
	}
	return out, nil
}

func cloneDecision(d Decision) Decision {
	if len(d.Constraints) > 0 {
		con := make([]string, len(d.Constraints))
		copy(con, d.Constraints)
		d.Constraints = con
	}
	if len(d.Rejected) > 0 {
		rej := make([]string, len(d.Rejected))
		copy(rej, d.Rejected)
		d.Rejected = rej
	}
	if len(d.Opinions) > 0 {
		ops := make([]Opinion, len(d.Opinions))
		copy(ops, d.Opinions)
		d.Opinions = ops
	}
	return d
}

func cloneDecisionRecord(rec DecisionRecord) DecisionRecord {
	rec.Decision = cloneDecision(rec.Decision)
	return rec
}
