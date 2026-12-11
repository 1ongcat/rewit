// Package diff compares parallel timeline snapshots and typed state deltas.
package diff

// FileDelta summarizes a changed path between two timeline snapshots.
type FileDelta struct {
	Path   string `json:"path"`
	Status string `json:"status"` // added | modified | deleted
}

// TimelineDiff compares two causal nodes across filesystem and tool I/O state.
type TimelineDiff struct {
	LeftNodeID  string      `json:"left_node_id"`
	RightNodeID string      `json:"right_node_id"`
	Files       []FileDelta `json:"files,omitempty"`
}
