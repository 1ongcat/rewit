package handoff

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

// CommitSummary distills the intra-commit causal micro-history between Base and
// Target into a commit-ready or PR-ready summary.
type CommitSummary struct {
	Pack             Pack                 `json:"pack"`
	StepsCount       int                  `json:"steps_count"`
	ForkedBranches   []string             `json:"forked_branches,omitempty"`
	PassedTools      []replay.ToolIO      `json:"passed_tools,omitempty"`
	SupersededClaims []truth.Claim        `json:"superseded_claims,omitempty"`
	StaleClaims      []truth.Claim        `json:"stale_claims,omitempty"`
	Decisions        []dag.DecisionRecord `json:"decisions,omitempty"`
	SuggestedSubject string               `json:"suggested_subject"`
}

// SummarizeOptions configures BuildSummary.
type SummarizeOptions struct {
	BaseNode       dag.StepNode
	TargetNode     dag.StepNode
	DAGStore       *dag.FileStore
	SnapStore      *snapshot.Store
	ReplayStore    *replay.FileStore
	TruthStore     *truth.FileStore
	Ignore         map[string]bool
	WithStructural bool
	Title          string
}

// BuildSummary constructs a CommitSummary from the causal timeline between
// BaseNode and TargetNode.
func BuildSummary(ctx context.Context, opts SummarizeOptions) (CommitSummary, error) {
	pack, err := Build(ctx, BuildOptions{
		BaseNode:       opts.BaseNode,
		TargetNode:     opts.TargetNode,
		DAGStore:       opts.DAGStore,
		SnapStore:      opts.SnapStore,
		ReplayStore:    opts.ReplayStore,
		TruthStore:     opts.TruthStore,
		Ignore:         opts.Ignore,
		WithStructural: opts.WithStructural,
	})
	if err != nil {
		return CommitSummary{}, err
	}

	var stepsCount int
	var forkedBranches []string
	stepSet := make(map[string]bool)

	if opts.DAGStore != nil && opts.TargetNode.ID != "" {
		ancestors, err := opts.DAGStore.Ancestors(opts.TargetNode.ID)
		if err == nil {
			counting := opts.BaseNode.ID == ""
			for _, n := range ancestors {
				if n.ID == opts.BaseNode.ID {
					counting = true
					continue
				}
				if counting {
					stepsCount++
					stepSet[n.ID] = true
				}
			}
		}
		branches, _ := opts.DAGStore.Branches()
		activeBranch := opts.TargetNode.Branch
		for b := range branches {
			if b != "" && b != activeBranch {
				forkedBranches = append(forkedBranches, b)
			}
		}
		sort.Strings(forkedBranches)
	}

	var passedTools []replay.ToolIO
	if opts.ReplayStore != nil {
		for _, rec := range opts.ReplayStore.ListAll() {
			if len(stepSet) > 0 && rec.StepID != "" && !stepSet[rec.StepID] {
				continue
			}
			if rec.ExitCode == 0 {
				passedTools = append(passedTools, rec)
			}
		}
	}

	var supersededClaims, staleClaims []truth.Claim
	if opts.TruthStore != nil {
		supersededClaims = opts.TruthStore.List(truth.ClaimSuperseded)
		staleClaims = opts.TruthStore.List(truth.ClaimStale)
	}

	var decisions []dag.DecisionRecord
	if opts.DAGStore != nil {
		decisions = opts.DAGStore.DecisionsInRange(opts.BaseNode.ID, opts.TargetNode.ID, false)
	}

	subject := strings.TrimSpace(opts.Title)
	if subject == "" {
		subject = suggestSubject(pack)
	}

	return CommitSummary{
		Pack:             pack,
		StepsCount:       stepsCount,
		ForkedBranches:   forkedBranches,
		PassedTools:      passedTools,
		SupersededClaims: supersededClaims,
		StaleClaims:      staleClaims,
		Decisions:        decisions,
		SuggestedSubject: subject,
	}, nil
}

// RenderCommitMessage formats a CommitSummary as a concise Git commit message.
func RenderCommitMessage(s CommitSummary) string {
	var b strings.Builder
	b.WriteString(s.SuggestedSubject)
	b.WriteString("\n\n")

	if len(s.Pack.Files) > 0 {
		b.WriteString("Changes:\n")
		limit := len(s.Pack.Files)
		if limit > 12 {
			limit = 12
		}
		for _, f := range s.Pack.Files[:limit] {
			fmt.Fprintf(&b, "- [%s] %s\n", f.Status, f.Path)
		}
		if len(s.Pack.Files) > limit {
			fmt.Fprintf(&b, "- ... and %d more files\n", len(s.Pack.Files)-limit)
		}
		b.WriteByte('\n')
	}

	if len(s.Pack.Symbols) > 0 {
		b.WriteString("Symbols:\n")
		limit := len(s.Pack.Symbols)
		if limit > 10 {
			limit = 10
		}
		for _, sym := range s.Pack.Symbols[:limit] {
			fmt.Fprintf(&b, "- %s %s (%s)\n", sym.Status, sym.Name, sym.File)
		}
		if len(s.Pack.Symbols) > limit {
			fmt.Fprintf(&b, "- ... and %d more symbols\n", len(s.Pack.Symbols)-limit)
		}
		b.WriteByte('\n')
	}

	if len(s.Decisions) > 0 {
		b.WriteString("Decisions:\n")
		for _, rec := range s.Decisions {
			line := rec.Decision.Choice
			if len(rec.Decision.Rejected) > 0 {
				line += fmt.Sprintf(" (rejected: %s)", strings.Join(rec.Decision.Rejected, ", "))
			}
			if rec.Decision.Rationale != "" {
				line += " - " + rec.Decision.Rationale
			}
			fmt.Fprintf(&b, "- %s\n", line)
		}
		b.WriteByte('\n')
	}

	if len(s.PassedTools) > 0 || len(s.Pack.FailedTools) > 0 {
		b.WriteString("Verification:\n")
		for _, t := range dedupeToolCommands(s.PassedTools) {
			fmt.Fprintf(&b, "- PASS: %s\n", t)
		}
		for _, t := range dedupeToolCommands(s.Pack.FailedTools) {
			fmt.Fprintf(&b, "- FAIL: %s\n", t)
		}
		b.WriteByte('\n')
	}

	if s.StepsCount > 0 || len(s.ForkedBranches) > 0 {
		fmt.Fprintf(&b, "Timeline: %d step(s) since %s", s.StepsCount, emptyFallback(s.Pack.Base.NodeID, "root"))
		if len(s.ForkedBranches) > 0 {
			fmt.Fprintf(&b, " (other branches: %s)", strings.Join(s.ForkedBranches, ", "))
		}
		b.WriteByte('\n')
	}

	return strings.TrimRight(b.String(), "\n") + "\n"
}

// RenderPRMarkdown formats a CommitSummary as a structured Markdown PR summary.
func RenderPRMarkdown(s CommitSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\n", s.SuggestedSubject)

	fmt.Fprintf(&b, "- **Timeline**: `%s` -> `%s` (%d step(s))\n",
		emptyFallback(s.Pack.Base.NodeID, "root"),
		s.Pack.Target.NodeID,
		s.StepsCount,
	)
	if len(s.ForkedBranches) > 0 {
		fmt.Fprintf(&b, "- **Other Branches**: `%s`\n", strings.Join(s.ForkedBranches, "`, `"))
	}
	b.WriteByte('\n')

	if len(s.Pack.Files) > 0 {
		b.WriteString("### Files\n")
		for _, f := range s.Pack.Files {
			fmt.Fprintf(&b, "- `%s` (%s)\n", f.Path, f.Status)
		}
		b.WriteByte('\n')
	}

	if len(s.Pack.Symbols) > 0 {
		b.WriteString("### Symbols\n")
		for _, sym := range s.Pack.Symbols {
			fmt.Fprintf(&b, "- `%s` %s in `%s`\n", sym.Name, sym.Status, sym.File)
		}
		b.WriteByte('\n')
	}

	if len(s.Decisions) > 0 {
		b.WriteString("Decisions:\n")
		for _, rec := range s.Decisions {
			line := rec.Decision.Choice
			if len(rec.Decision.Rejected) > 0 {
				line += fmt.Sprintf(" (rejected: %s)", strings.Join(rec.Decision.Rejected, ", "))
			}
			if rec.Decision.Rationale != "" {
				line += " - " + rec.Decision.Rationale
			}
			fmt.Fprintf(&b, "- %s\n", line)
		}
		b.WriteByte('\n')
	}

	if len(s.PassedTools) > 0 || len(s.Pack.FailedTools) > 0 {
		b.WriteString("### Verification\n")
		for _, t := range dedupeToolCommands(s.PassedTools) {
			fmt.Fprintf(&b, "- PASS: `%s`\n", t)
		}
		for _, t := range dedupeToolCommands(s.Pack.FailedTools) {
			fmt.Fprintf(&b, "- FAIL: `%s`\n", t)
		}
		b.WriteByte('\n')
	}

	if len(s.Decisions) > 0 {
		b.WriteString("### Decisions\n")
		for _, rec := range s.Decisions {
			scope := rec.Decision.Scope
			if scope == "" {
				scope = dag.DecisionScopeBranch
			}
			fmt.Fprintf(&b, "- **[%s]** %s", scope, rec.Decision.Choice)
			if rec.Decision.Intent != "" {
				fmt.Fprintf(&b, " [intent: %s]", rec.Decision.Intent)
			}
			if len(rec.Decision.Rejected) > 0 {
				fmt.Fprintf(&b, " (rejected: `%s`)", strings.Join(rec.Decision.Rejected, "`, `"))
			}
			if rec.Decision.Rationale != "" {
				fmt.Fprintf(&b, " — %s", rec.Decision.Rationale)
			}
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}

	if len(s.Pack.ActiveClaims) > 0 {
		b.WriteString("### Active Claims & Lessons\n")
		for _, c := range s.Pack.ActiveClaims {
			pin := ""
			if c.Pinned {
				pin = " [pinned]"
			}
			fmt.Fprintf(&b, "- `%s`%s: %s\n", c.ID, pin, c.Summary)
		}
		b.WriteByte('\n')
	}

	return strings.TrimRight(b.String(), "\n") + "\n"
}

func suggestSubject(p Pack) string {
	if len(p.Files) == 0 {
		if p.Target.Note != "" {
			return "chore: " + p.Target.Note
		}
		return "chore: update workspace"
	}
	if len(p.Files) == 1 {
		f := p.Files[0]
		return fmt.Sprintf("chore: %s %s", f.Status, filepath.Base(f.Path))
	}
	dirs := make(map[string]bool)
	for _, f := range p.Files {
		dir := filepath.Dir(f.Path)
		if dir != "." {
			dirs[filepath.Base(dir)] = true
		}
	}
	if len(dirs) == 1 {
		for d := range dirs {
			return fmt.Sprintf("chore(%s): update %d files", d, len(p.Files))
		}
	}
	return fmt.Sprintf("chore: update %d files (+%d ~%d -%d)",
		len(p.Files), p.Summary.Added, p.Summary.Modified, p.Summary.Deleted)
}

func dedupeToolCommands(recs []replay.ToolIO) []string {
	seen := make(map[string]bool)
	var out []string
	for _, r := range recs {
		cmd := strings.TrimSpace(r.Input)
		if r.ToolName != "" && cmd != "" {
			cmd = r.ToolName + ": " + cmd
		} else if cmd == "" {
			cmd = r.ToolName
		}
		if len(cmd) > 80 {
			cmd = cmd[:77] + "..."
		}
		if cmd == "" || seen[cmd] {
			continue
		}
		seen[cmd] = true
		out = append(out, cmd)
	}
	return out
}

func emptyFallback(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
