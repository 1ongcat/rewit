package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/search"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

func runTruth(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stdout, "usage: rewit truth <add|revise|delete|rollback|history|list|pin|unpin|lessons|reconcile|gc> [flags]")
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("truth "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	idFlag := fs.String("id", "", "claim ID (for pin/unpin/revise/delete/rollback/history)")
	revID := fs.String("rev", "", "target revision ID (for rollback)")
	reason := fs.String("reason", "", "reason for revision or deletion")
	branchFlag := fs.String("branch", "", "branch provenance override (for revise)")
	exactMatch := fs.Bool("exact-match", false, "enforce REQUIRE_EXACT_MATCH provenance check on revise")
	retention := fs.Duration("retention", truth.DefaultTombstoneRetention, "tombstone retention window (for delete)")
	driftThreshold := fs.Int("drift-threshold", 1, "consecutive drift observations required before marking stale")
	stepID := fs.String("step", "", "step ID")
	snapID := fs.String("snapshot", "", "snapshot ID")
	summary := fs.String("summary", "", "claim summary")
	supersedes := fs.String("supersedes", "", "older claim ID superseded by this claim")
	statusFilter := fs.String("status", "", "filter claims by status (active|stale|superseded)")
	pin := fs.Bool("pin", false, "pin claim so it persists across commits and rewinds")
	pinnedOnly := fs.Bool("pinned", false, "list only pinned claims")
	tagsFlag := fs.String("tags", "", "comma-separated tags for claim")
	lossPattern := fs.String("loss-pattern", "", "optional standardized Loss Pattern Taxonomy label (validated against 26 classes)")
	evidenceFlag := fs.String("evidence", "", "comma-separated workspace-relative file paths backing this claim")
	headID := fs.String("head", "", "head step ID for reconcile")
	activeOnly := fs.Bool("active-only", false, "GC snapshots unreachable from active branch")
	dryRun := fs.Bool("dry-run", false, "report GC candidates without deleting")
	archiveDir := fs.String("archive-dir", "", "optional directory to archive .aar snapshots before GC deletion")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	switch sub {
	case "add":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		targetStep := *stepID
		targetSnap := *snapID
		var targetBranch string
		if targetStep == "" {
			if head, ok := dagStore.Head(); ok {
				targetStep = head.ID
				if targetSnap == "" {
					targetSnap = head.SnapshotID
				}
				targetBranch = head.Branch
			}
		} else if n, err := dagStore.Get(targetStep); err == nil {
			if targetSnap == "" {
				targetSnap = n.SnapshotID
			}
			targetBranch = n.Branch
		}
		var evidence []truth.FileEvidence
		if evPaths := splitCSV(*evidenceFlag); len(evPaths) > 0 {
			snapStore, err := snapshot.NewStore(*ws)
			if err != nil {
				return err
			}
			evidence, err = truth.CaptureEvidence(snapStore, targetSnap, evPaths)
			if err != nil {
				return err
			}
		}
		tags := splitCSV(*tagsFlag)
		if *lossPattern != "" {
			if !search.IsValidLossPattern(search.LossPattern(*lossPattern)) {
				return fmt.Errorf("rewit truth add: unknown -loss-pattern %q", *lossPattern)
			}
			tags = append(tags, *lossPattern)
		}
		claim, err := truthStore.Add(truth.Claim{
			StepID:       targetStep,
			SnapshotID:   targetSnap,
			Branch:       targetBranch,
			Summary:      *summary,
			Pinned:       *pin,
			Tags:         tags,
			Evidence:     evidence,
			SupersedesID: *supersedes,
		})
		if err != nil {
			return err
		}
		if revStore, rerr := truth.NewRevisionStore(*ws); rerr == nil {
			_, _ = revStore.RecordCreate(claim.ID, claim.Summary, claim.Branch, nil, nil)
		}
		if claim.Pinned {
			if _, _, err := truthStore.SyncLessonsFile(*ws); err != nil {
				return err
			}
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claim)
		}
		pinLabel := ""
		if claim.Pinned {
			pinLabel = "\tpinned=true"
		}
		fmt.Fprintf(stdout, "%s\tstatus=%s\tstep=%s%s\t%s\n", claim.ID, claim.Status, claim.StepID, pinLabel, claim.Summary)
		return nil

	case "revise":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" || strings.TrimSpace(*summary) == "" {
			return fmt.Errorf("rewit truth revise: -id and -summary are required")
		}
		revStore, err := truth.NewRevisionStore(*ws)
		if err != nil {
			return err
		}
		branch := *branchFlag
		if branch == "" {
			if dagStore, derr := dag.NewFileStore(*ws); derr == nil {
				_, branch = dagStore.Branches()
			}
		}
		strategy := truth.MergeDefault
		if *exactMatch {
			strategy = truth.MergeRequireExactMatch
		}
		rev, err := revStore.RecordUpdate(targetID, *summary, *reason, branch, nil, nil, strategy)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rev)
		}
		fmt.Fprintf(stdout, "%s\trev=%s\tprev=%s\tbranch=%s\t%s\n", rev.ClaimID, rev.RevisionID, rev.PreviousRevision, rev.Branch, rev.Fact)
		return nil

	case "delete":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" {
			return fmt.Errorf("rewit truth delete: -id is required")
		}
		revStore, err := truth.NewRevisionStore(*ws)
		if err != nil {
			return err
		}
		rev, err := revStore.RecordDelete(targetID, *reason, *retention)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rev)
		}
		fmt.Fprintf(stdout, "%s\ttombstone=%s\texpires=%s\n", rev.ClaimID, rev.RevisionID, rev.ExpiresAt.Format(time.RFC3339))
		return nil

	case "rollback":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" || *revID == "" {
			return fmt.Errorf("rewit truth rollback: -id and -rev are required")
		}
		revStore, err := truth.NewRevisionStore(*ws)
		if err != nil {
			return err
		}
		rev, err := revStore.Rollback(targetID, *revID, time.Now().UTC())
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rev)
		}
		fmt.Fprintf(stdout, "%s\trolled_back_to=%s\trev=%s\t%s\n", rev.ClaimID, *revID, rev.RevisionID, rev.Fact)
		return nil

	case "history":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" {
			return fmt.Errorf("rewit truth history: -id is required")
		}
		revStore, err := truth.NewRevisionStore(*ws)
		if err != nil {
			return err
		}
		hist := revStore.History(targetID)
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(hist)
		}
		for _, r := range hist {
			fmt.Fprintf(stdout, "%s\t[%s]\tbranch=%s\tprev=%s\t%s\n", r.RevisionID, r.Action, r.Branch, r.PreviousRevision, r.Fact)
		}
		return nil

	case "pin", "unpin":
		targetID := *idFlag
		if targetID == "" && fs.NArg() > 0 {
			targetID = fs.Arg(0)
		}
		if targetID == "" {
			return fmt.Errorf("rewit truth %s: claim ID is required", sub)
		}
		claim, err := truthStore.SetPinned(targetID, sub == "pin")
		if err != nil {
			return err
		}
		if _, _, err := truthStore.SyncLessonsFile(*ws); err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claim)
		}
		fmt.Fprintf(stdout, "%s\tpinned=%v\tstatus=%s\t%s\n", claim.ID, claim.Pinned, claim.Status, claim.Summary)
		return nil

	case "lessons":
		pinned := truthStore.PinnedClaims()
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(pinned)
		}
		fmt.Fprint(stdout, truthStore.FormatLessonsMarkdown())
		return nil

	case "list":
		claims := truthStore.List(truth.ClaimStatus(*statusFilter))
		if *pinnedOnly {
			var filtered []truth.Claim
			for _, c := range claims {
				if c.Pinned {
					filtered = append(filtered, c)
				}
			}
			claims = filtered
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(claims)
		}
		for _, c := range claims {
			pinTag := ""
			if c.Pinned {
				pinTag = "[pinned] "
			}
			evTag := ""
			if len(c.Evidence) > 0 {
				paths := make([]string, len(c.Evidence))
				for i, e := range c.Evidence {
					paths[i] = e.Path
				}
				evTag = fmt.Sprintf("\tevidence=%s", strings.Join(paths, ","))
			}
			fmt.Fprintf(stdout, "%s\t[%s]\t%sstep=%s%s\t%s\n", c.ID, c.Status, pinTag, c.StepID, evTag, c.Summary)
		}
		return nil

	case "reconcile":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		snapStore, err := snapshot.NewStore(*ws)
		if err != nil {
			return err
		}
		rep, err := truthStore.ReconcileWithSnapshots(dagStore, snapStore, *headID)
		if err != nil {
			return err
		}
		if *driftThreshold > 1 {
			if revStore, rerr := truth.NewRevisionStore(*ws); rerr == nil {
				for claimID := range rep.DriftedPaths {
					_ = revStore.ObserveDrift(claimID, true, *driftThreshold)
				}
			}
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rep)
		}
		fmt.Fprintf(stdout, "reconciled head=%s active=%d stale=%d superseded=%d drifted=%d\n",
			rep.HeadID, rep.Active, rep.Stale, rep.Superseded, len(rep.DriftedPaths))
		return nil

	case "gc":
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		snapStore, err := snapshot.NewStore(*ws)
		if err != nil {
			return err
		}
		rep, err := truthStore.GC(dagStore, snapStore, truth.GCOptions{
			KeepActiveOnly: *activeOnly,
			DryRun:         *dryRun,
			ArchiveDir:     *archiveDir,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(rep)
		}
		fmt.Fprintf(stdout, "gc reachable=%d collected=%d archived=%d dry_run=%v\n",
			len(rep.Reachable), len(rep.Collected), len(rep.Archived), rep.DryRun)
		return nil

	default:
		return fmt.Errorf("rewit truth: unknown action %q", sub)
	}
}
