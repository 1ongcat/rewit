package dag

import (
	"errors"
	"fmt"
	"strings"
)

// ArtifactState models Vertex AI MLMD Artifact lifecycle (PENDING -> LIVE).
type ArtifactState string

const (
	ArtifactPending ArtifactState = "PENDING"
	ArtifactLive    ArtifactState = "LIVE"
)

// ExecutionState models Vertex AI MLMD Execution lifecycle.
type ExecutionState string

const (
	ExecutionNew       ExecutionState = "NEW"
	ExecutionRunning   ExecutionState = "RUNNING"
	ExecutionComplete  ExecutionState = "COMPLETE"
	ExecutionFailed    ExecutionState = "FAILED"
	ExecutionCached    ExecutionState = "CACHED"
	ExecutionCancelled ExecutionState = "CANCELLED"
)

// EdgeType models simplified MLMD bipartite Event edge direction.
type EdgeType string

const (
	EdgeInput  EdgeType = "INPUT"
	EdgeOutput EdgeType = "OUTPUT"
)

// DefaultMaxLineageNodes mirrors MLMD queryArtifactLineageSubgraph's 1,000-node hard cap.
const DefaultMaxLineageNodes = 1000

// ErrLineageLimitExceeded is returned when a lineage subgraph query exceeds maxNodes.
var ErrLineageLimitExceeded = errors.New("dag: lineage subgraph node limit exceeded (FAILED_PRECONDITION)")

// LineageEdge connects an Execution (StepNode) and an Artifact (SnapshotID or artifact URI).
type LineageEdge struct {
	Type        EdgeType `json:"type"`
	ExecutionID string   `json:"execution_id"`
	ArtifactID  string   `json:"artifact_id"`
}

// LineageSubgraph is the bounded result of QueryLineageSubgraph.
type LineageSubgraph struct {
	RootID     string        `json:"root_id"`
	MaxHops    int           `json:"max_hops"`
	Nodes      []StepNode    `json:"nodes"`
	Artifacts  []string      `json:"artifacts"`
	Edges      []LineageEdge `json:"edges"`
	HopsWalked int           `json:"hops_walked"`
}

// ParentBranch returns the parent segment of a dot-separated branch path
// (e.g. "main.try_a.sub1" -> "main.try_a"), or "" if top-level.
func ParentBranch(branch string) string {
	idx := strings.LastIndex(branch, ".")
	if idx <= 0 {
		return ""
	}
	return branch[:idx]
}

// IsChildBranch reports whether child is strictly nested under parent
// using dot-separated ADK eventMetadata.branch semantics.
func IsChildBranch(parent, child string) bool {
	if parent == "" || child == "" || parent == child {
		return false
	}
	return strings.HasPrefix(child, parent+".")
}

// BranchAncestors returns all dot-separated ancestor prefixes from root to branch.
func BranchAncestors(branch string) []string {
	if branch == "" {
		return nil
	}
	parts := strings.Split(branch, ".")
	out := make([]string, 0, len(parts))
	for i := range parts {
		out = append(out, strings.Join(parts[:i+1], "."))
	}
	return out
}

// NodesInBranchScope returns nodes belonging to branch, optionally including
// dot-separated sub-agent child branches (e.g. "main.try_a.*").
func (s *FileStore) NodesInBranchScope(branch string, includeChildren bool) []StepNode {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []StepNode
	for _, id := range s.order {
		n, ok := s.nodes[id]
		if !ok {
			continue
		}
		if n.Branch == branch || (includeChildren && IsChildBranch(branch, n.Branch)) {
			out = append(out, n)
		}
	}
	return out
}

// QueryLineageSubgraph performs a bounded bidirectional BFS from startID up to maxHops,
// returning ErrLineageLimitExceeded if the discovered node set exceeds maxNodes
// (defaulting to DefaultMaxLineageNodes = 1000).
func (s *FileStore) QueryLineageSubgraph(startID string, maxHops, maxNodes int) (LineageSubgraph, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, ok := s.nodes[startID]; !ok {
		return LineageSubgraph{}, fmt.Errorf("%w: %s", ErrNotFound, startID)
	}
	if maxHops < 0 {
		maxHops = 0
	}
	if maxNodes <= 0 {
		maxNodes = DefaultMaxLineageNodes
	}

	type queueItem struct {
		id  string
		hop int
	}
	visited := map[string]bool{startID: true}
	queue := []queueItem{{id: startID, hop: 0}}

	var nodes []StepNode
	artifactSeen := make(map[string]bool)
	var artifacts []string
	var edges []LineageEdge
	maxHopSeen := 0

	addArtifact := func(artID string) {
		if artID == "" || artifactSeen[artID] {
			return
		}
		artifactSeen[artID] = true
		artifacts = append(artifacts, artID)
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		node, ok := s.nodes[cur.id]
		if !ok {
			continue
		}
		if len(nodes)+1 > maxNodes {
			return LineageSubgraph{}, fmt.Errorf("%w: limit=%d", ErrLineageLimitExceeded, maxNodes)
		}
		nodes = append(nodes, node)
		if cur.hop > maxHopSeen {
			maxHopSeen = cur.hop
		}

		// Synthesize bipartite INPUT/OUTPUT edges for this execution node.
		if node.ParentID != "" {
			if p, ok := s.nodes[node.ParentID]; ok && p.SnapshotID != "" {
				addArtifact(p.SnapshotID)
				edges = append(edges, LineageEdge{
					Type:        EdgeInput,
					ExecutionID: node.ID,
					ArtifactID:  p.SnapshotID,
				})
			}
		}
		for _, inArt := range node.InputArtifacts {
			addArtifact(inArt)
			edges = append(edges, LineageEdge{
				Type:        EdgeInput,
				ExecutionID: node.ID,
				ArtifactID:  inArt,
			})
		}
		if node.SnapshotID != "" {
			addArtifact(node.SnapshotID)
			edges = append(edges, LineageEdge{
				Type:        EdgeOutput,
				ExecutionID: node.ID,
				ArtifactID:  node.SnapshotID,
			})
		}
		for _, outArt := range node.OutputArtifacts {
			addArtifact(outArt)
			edges = append(edges, LineageEdge{
				Type:        EdgeOutput,
				ExecutionID: node.ID,
				ArtifactID:  outArt,
			})
		}

		if cur.hop >= maxHops {
			continue
		}
		// Walk parent and children.
		if node.ParentID != "" && !visited[node.ParentID] {
			visited[node.ParentID] = true
			queue = append(queue, queueItem{id: node.ParentID, hop: cur.hop + 1})
		}
		for _, childID := range s.children[node.ID] {
			if !visited[childID] {
				visited[childID] = true
				queue = append(queue, queueItem{id: childID, hop: cur.hop + 1})
			}
		}
	}

	return LineageSubgraph{
		RootID:     startID,
		MaxHops:    maxHops,
		Nodes:      nodes,
		Artifacts:  artifacts,
		Edges:      edges,
		HopsWalked: maxHopSeen,
	}, nil
}
