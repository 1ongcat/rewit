// Package matrix runs parallel counterfactual experiments on isolated APFS COW
// forked worktrees, records causal branches + tool I/O, and compares outcomes.
package matrix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rewit/internal/causal"
	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
	"rewit/internal/xnu"
)

// Variant defines one counterfactual command to execute on an isolated branch.
type Variant struct {
	Label   string `json:"label"`
	Command string `json:"command"`
}

// VariantResult captures the execution outcome and state diff for one variant.
type VariantResult struct {
	Label      string                   `json:"label"`
	Branch     string                   `json:"branch"`
	Command    string                   `json:"command"`
	WorkDir    string                   `json:"work_dir,omitempty"`
	WarmCaches []string                 `json:"warm_caches,omitempty"`
	Step       dag.StepNode             `json:"step"`
	ToolIO     replay.ToolIO            `json:"tool_io"`
	ExitCode   int                      `json:"exit_code"`
	Reward     float64                  `json:"reward"`
	Duration   time.Duration            `json:"duration"`
	Rusage     *xnu.ProcRusage          `json:"rusage,omitempty"`
	Causality  *causal.RuntimeCausality `json:"causality,omitempty"`
	Output     string                   `json:"output"`
	Diff       diff.TimelineDiff        `json:"diff"`
	Promoted   bool                     `json:"promoted,omitempty"`
	Error      string                   `json:"error,omitempty"`
}

// Report summarizes a parallel counterfactual matrix run.
type Report struct {
	Base             dag.StepNode               `json:"base"`
	Results          []VariantResult            `json:"results"`
	PromotedBranch   string                     `json:"promoted_branch,omitempty"`
	Reconciled       *truth.ReconcileReport     `json:"reconciled,omitempty"`
	RubricComparison *diff.RubricComparison     `json:"rubric_comparison,omitempty"`
	CausalityDiff    *causal.CausalityDiff      `json:"causality_diff,omitempty"`
	Footprint        *telemetry.FootprintSample `json:"footprint,omitempty"`
}

// Options configures a counterfactual matrix execution.
type Options struct {
	BaseNode      dag.StepNode
	Variants      []Variant
	SnapStore     *snapshot.Store
	DAGStore      *dag.FileStore
	ReplayStore   *replay.FileStore
	TruthStore    *truth.FileStore
	Ignore        map[string]bool
	WarmCache     bool
	WarmCacheDirs []string
	Promote       string // "" | "auto" | <label-or-branch>
	Cleanup       bool
	Sandbox       SandboxOptions
	RubricGroup   *diff.RubricGroup
}

// Run executes all variants in parallel on APFS COW forked worktrees.
func Run(ctx context.Context, opts Options) (Report, error) {
	if len(opts.Variants) == 0 {
		return Report{}, errors.New("matrix: at least one variant is required")
	}
	if opts.BaseNode.ID == "" || opts.BaseNode.SnapshotID == "" {
		return Report{}, errors.New("matrix: base node with snapshot_id is required")
	}
	if opts.SnapStore == nil || opts.DAGStore == nil || opts.ReplayStore == nil {
		return Report{}, errors.New("matrix: snapStore, dagStore, and replayStore must be non-nil")
	}

	tmpRoot := filepath.Join(opts.SnapStore.WorkspaceRoot, snapshot.DefaultStoreDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return Report{}, fmt.Errorf("matrix: create tmp root: %w", err)
	}

	existingBranches, _ := opts.DAGStore.Branches()
	branchNames := make([]string, len(opts.Variants))
	used := make(map[string]bool, len(existingBranches)+len(opts.Variants))
	for b := range existingBranches {
		used[b] = true
	}
	for i, v := range opts.Variants {
		label := sanitizeLabel(v.Label)
		if label == "" {
			label = fmt.Sprintf("try-%d", i+1)
		}
		cand := "try-" + label
		if strings.HasPrefix(label, "try-") {
			cand = label
		}
		for used[cand] {
			cand = fmt.Sprintf("%s-%d", cand, time.Now().UnixNano()%10000)
		}
		used[cand] = true
		branchNames[i] = cand
	}

	// WHY: RLIMIT_FOOTPRINT_INTERVAL is process-wide, so bracket the whole
	// matrix.Run call rather than concurrent runVariant goroutines.
	fpScope, fpErr := telemetry.BeginFootprintInterval()

	results := make([]VariantResult, len(opts.Variants))
	var wg sync.WaitGroup
	for i, v := range opts.Variants {
		wg.Add(1)
		go func(idx int, variant Variant, branchName string) {
			defer wg.Done()
			results[idx] = runVariant(ctx, opts, variant, branchName, tmpRoot)
		}(i, v, branchNames[i])
	}
	wg.Wait()

	if opts.Cleanup {
		for i := range results {
			if results[i].WorkDir != "" {
				_ = os.RemoveAll(results[i].WorkDir)
				results[i].WorkDir = ""
			}
		}
	}

	rep := Report{
		Base:    opts.BaseNode,
		Results: results,
	}

	if opts.Sandbox.CausalTrace && len(results) >= 2 {
		leftIdx, rightIdx := selectCausalPair(results)
		if results[leftIdx].Causality != nil || results[rightIdx].Causality != nil {
			rep.CausalityDiff = causal.Compare(results[leftIdx].Causality, results[rightIdx].Causality)
		}
	}

	if opts.RubricGroup != nil {
		verdicts := make(map[string][]diff.RubricVerdict, len(results))
		for _, r := range results {
			var vs []diff.RubricVerdict
			for _, item := range opts.RubricGroup.Items {
				pass := r.Error == "" && r.ExitCode == 0
				reason := fmt.Sprintf("exit=%d", r.ExitCode)
				switch item.ID {
				case "has_changes":
					pass = r.Diff.Summary.Added+r.Diff.Summary.Modified+r.Diff.Summary.Deleted > 0
					reason = fmt.Sprintf("changes=+%d/~%d/-%d", r.Diff.Summary.Added, r.Diff.Summary.Modified, r.Diff.Summary.Deleted)
				case "no_error":
					pass = r.Error == ""
					reason = r.Error
				}
				vs = append(vs, diff.RubricVerdict{
					RubricID:        item.ID,
					EvaluatedRubric: item.Description,
					Verdict:         pass,
					Reasoning:       reason,
				})
			}
			verdicts[r.Label] = vs
		}
		comp := diff.CompareCandidatesByRubric(*opts.RubricGroup, verdicts)
		rep.RubricComparison = &comp
	}

	if opts.Promote != "" {
		winIdx := selectWinner(results, opts.Promote)
		if winIdx < 0 {
			return rep, fmt.Errorf("matrix: no matching passing variant for promote=%q", opts.Promote)
		}
		winner := &rep.Results[winIdx]
		if err := opts.SnapStore.Restore(winner.Step.SnapshotID, snapshot.Options{Ignore: opts.Ignore}); err != nil {
			return rep, fmt.Errorf("matrix: restore winner %s: %w", winner.Branch, err)
		}
		if _, err := opts.DAGStore.Rewind(winner.Step.ID); err != nil {
			return rep, fmt.Errorf("matrix: rewind to winner %s: %w", winner.Step.ID, err)
		}
		winner.Promoted = true
		rep.PromotedBranch = winner.Branch
		if opts.TruthStore != nil {
			if ev := truth.EvidenceFromCausality(winner.Causality); len(ev) > 0 {
				_, _ = opts.TruthStore.Add(truth.Claim{
					StepID:     winner.Step.ID,
					SnapshotID: winner.Step.SnapshotID,
					Branch:     winner.Branch,
					Summary:    fmt.Sprintf("try:%s passed (exit=%d): %s", winner.Label, winner.ExitCode, winner.Command),
					Tags:       []string{"try", "causal"},
					Evidence:   ev,
				})
			}
			recRep, err := opts.TruthStore.ReconcileWithSnapshots(opts.DAGStore, opts.SnapStore, winner.Step.ID)
			if err != nil {
				return rep, fmt.Errorf("matrix: reconcile truth: %w", err)
			}
			rep.Reconciled = &recRep
		}
	}

	if fpErr == nil {
		if sample, err := fpScope.End(); err == nil {
			rep.Footprint = &sample
		}
	}

	return rep, nil
}

func runVariant(ctx context.Context, opts Options, v Variant, branchName, tmpRoot string) VariantResult {
	res := VariantResult{
		Label:   v.Label,
		Branch:  branchName,
		Command: v.Command,
	}
	if res.Label == "" {
		res.Label = branchName
	}

	workDir := filepath.Join(tmpRoot, fmt.Sprintf("%s-%d", branchName, time.Now().UnixNano()))
	if err := opts.SnapStore.Fork(opts.BaseNode.SnapshotID, workDir, snapshot.Options{Ignore: opts.Ignore}); err != nil {
		res.Error = err.Error()
		return res
	}
	res.WorkDir = workDir

	if opts.WarmCache || len(opts.WarmCacheDirs) > 0 {
		cloned, err := opts.SnapStore.CloneWarmCaches(workDir, opts.WarmCacheDirs)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.WarmCaches = cloned
	}

	if _, err := opts.DAGStore.Fork(opts.BaseNode.ID, branchName); err != nil {
		res.Error = err.Error()
		return res
	}

	start := time.Now()
	out, exitCode, ru, rc, execErr := ExecSandboxedWithCausality(ctx, workDir, v.Command, opts.Sandbox)
	dur := time.Since(start)
	res.Output = out
	res.ExitCode = exitCode
	res.Duration = dur
	res.Rusage = ru
	res.Causality = rc
	if execErr != nil && exitCode == 0 {
		res.ExitCode = 1
	}
	res.Reward = ComputeReward(res.ExitCode, res.Error)

	snapInfo, err := opts.SnapStore.Create("", snapshot.Options{
		Ignore:    opts.Ignore,
		ParentID:  opts.BaseNode.SnapshotID,
		SourceDir: workDir,
	})
	if err != nil {
		res.Error = err.Error()
		return res
	}

	stepNode, err := opts.DAGStore.AppendNode(dag.StepNode{
		Branch:     branchName,
		SnapshotID: snapInfo.ID,
		GitRef:     snapInfo.GitRef,
		Note:       "try:" + res.Label,
	})
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Step = stepNode

	rec, err := opts.ReplayStore.Record(replay.ToolIO{
		StepID:    stepNode.ID,
		ToolName:  "try",
		Input:     v.Command,
		Output:    out,
		ExitCode:  res.ExitCode,
		Duration:  dur,
		Causality: rc,
	})
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.ToolIO = rec

	td, err := diff.CompareNodes(opts.BaseNode, stepNode, opts.SnapStore, opts.ReplayStore, diff.CompareOptions{
		Ignore: opts.Ignore,
	})
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Diff = td
	return res
}

func selectCausalPair(results []VariantResult) (int, int) {
	passIdx, failIdx := -1, -1
	for i, r := range results {
		if r.Error == "" && r.ExitCode == 0 {
			if passIdx < 0 {
				passIdx = i
			}
		} else if failIdx < 0 {
			failIdx = i
		}
	}
	if passIdx >= 0 && failIdx >= 0 {
		return passIdx, failIdx
	}
	return 0, 1
}

func selectWinner(results []VariantResult, promote string) int {
	if promote == "auto" {
		for i, r := range results {
			if r.Error == "" && r.ExitCode == 0 {
				return i
			}
		}
		return -1
	}
	for i, r := range results {
		if r.Error == "" && (r.Label == promote || r.Branch == promote) {
			return i
		}
	}
	return -1
}

func sanitizeLabel(s string) string {
	s = strings.TrimSpace(s)
	repl := strings.NewReplacer("/", "-", "\\", "-", " ", "-", "\t", "-")
	return repl.Replace(s)
}

// RenderMarkdown formats a Report as a compact comparison table.
func RenderMarkdown(r Report) string {
	var b strings.Builder
	b.WriteString("# Rewit Counterfactual Matrix\n\n")
	fmt.Fprintf(&b, "- **Base**: `%s` (`%s`, snap=`%s`)\n", r.Base.ID, r.Base.Branch, r.Base.SnapshotID)
	if r.PromotedBranch != "" {
		fmt.Fprintf(&b, "- **Promoted**: `%s`\n", r.PromotedBranch)
	}
	if r.CausalityDiff != nil && r.CausalityDiff.FirstDivergence != nil {
		fmt.Fprintf(&b, "- **First Divergence**: `%s` — %s\n", r.CausalityDiff.FirstDivergence.Kind, r.CausalityDiff.FirstDivergence.Summary)
	}
	if r.Footprint != nil {
		fmt.Fprintf(&b, "- **Phys Footprint**: interval peak %d B, delta %+d B (lifetime max %d B)\n",
			r.Footprint.IntervalMaxPhysFootprint, r.Footprint.DeltaBytes, r.Footprint.LifetimeMaxPhysFootprint)
	}
	b.WriteString("\n| Variant | Branch | Exit | Duration | Files (+/~/-) | Promoted |\n")
	b.WriteString("| :--- | :--- | ---: | ---: | :---: | :---: |\n")
	for _, res := range r.Results {
		promoted := ""
		if res.Promoted {
			promoted = "yes"
		}
		fmt.Fprintf(&b, "| %s | `%s` | %d | %s | +%d/~%d/-%d | %s |\n",
			res.Label, res.Branch, res.ExitCode, res.Duration.Round(time.Millisecond),
			res.Diff.Summary.Added, res.Diff.Summary.Modified, res.Diff.Summary.Deleted, promoted)
	}
	return b.String()
}
