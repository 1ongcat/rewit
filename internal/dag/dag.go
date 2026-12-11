// Package dag models the causal timeline tree (steps, branches, rewind, fork).
package dag

import "time"

// StepNode represents a single causal node in the rewit timeline DAG.
type StepNode struct {
	ID         string    `json:"id"`
	ParentID   string    `json:"parent_id,omitempty"`
	Branch     string    `json:"branch"`
	SnapshotID string    `json:"snapshot_id"`
	TraceID    string    `json:"trace_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Store persists and queries causal timeline nodes.
type Store interface {
	Append(node StepNode) error
	Get(id string) (StepNode, error)
	Fork(fromID, newBranch string) (StepNode, error)
}
