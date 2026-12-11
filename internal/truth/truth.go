// Package truth handles epistemic claim provenance, invalidation, and snapshot GC.
package truth

// ClaimStatus represents the validity state of a recorded epistemic claim.
type ClaimStatus string

const (
	ClaimActive     ClaimStatus = "active"
	ClaimStale      ClaimStatus = "stale"
	ClaimSuperseded ClaimStatus = "superseded"
)

// Claim binds a derived fact or memory to the causal step that produced it.
type Claim struct {
	ID         string      `json:"id"`
	StepID     string      `json:"step_id"`
	SnapshotID string      `json:"snapshot_id"`
	Summary    string      `json:"summary"`
	Status     ClaimStatus `json:"status"`
}
