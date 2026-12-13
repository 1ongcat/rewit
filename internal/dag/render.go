package dag

import (
	"fmt"
	"strings"
)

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
	if n.Seq > 0 {
		fmt.Fprintf(&b, " #%d", n.Seq)
	}
	if n.AgentStepIdx != nil {
		fmt.Fprintf(&b, " agent_step=%d", *n.AgentStepIdx)
	}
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
