package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"rewit/internal/blackbox"
	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/matrix"
	"rewit/internal/mcp"
	"rewit/internal/reconcile"
	"rewit/internal/replay"
	"rewit/internal/search"
	"rewit/internal/setup"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
)

func runTrace(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	stepID := fs.String("step", "", "single step ID to inspect")
	all := fs.Bool("all", false, "include all steps across history (ignore checkpoint boundary)")
	logPath := fs.String("log", "", "path to agy-pcp telemetry.jsonl (defaults to AGY_PCP_TELEMETRY_LOG or ~/.local/state/agy-pcp/telemetry/telemetry.jsonl)")
	matchBranch := fs.Bool("match-git-branch", true, "filter window-matched telemetry records by step git_branch")
	includeRecs := fs.Bool("records", false, "include raw telemetry records in JSON output")
	format := fs.String("format", "text", "output format: text | json | agent-data | experiment")
	jsonOut := fs.Bool("json", false, "output JSON")
	transcriptPath := fs.String("transcript", "", "path to agent transcript JSONL (defaults to Antigravity auto-discovery; also supports Grok JSONL)")
	geminyPath := fs.String("geminy", "", "path to geminy --events JSONL stream")
	diagnose := fs.Bool("diagnose", false, "run deterministic 4-class anomaly diagnosis (loop_thrashing, cache_cliff, token_spike, failed_chain)")
	exportAgentData := fs.String("export-agent-data", "", "export unified OTel GenAI AgentData JSON to file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	blackboxMode := strings.TrimSpace(*transcriptPath) != "" ||
		strings.TrimSpace(*geminyPath) != "" ||
		*diagnose ||
		strings.TrimSpace(*exportAgentData) != ""

	var nodes []dag.StepNode
	loadWorkspaceSteps := func() error {
		dagStore, err := dag.NewFileStore(*ws)
		if err != nil {
			return err
		}
		if *stepID != "" {
			n, err := dagStore.Get(*stepID)
			if err != nil {
				return err
			}
			nodes = []dag.StepNode{n}
			return nil
		}
		targetBranch := *branch
		if *all {
			targetBranch = ""
		} else if targetBranch == "" {
			_, active := dagStore.Branches()
			targetBranch = active
		}
		nodes, err = dagStore.Log(targetBranch)
		if err != nil {
			return err
		}
		if !*all {
			if cpID := dagStore.LatestCheckpointID(); cpID != "" {
				for i, n := range nodes {
					if n.ID == cpID {
						nodes = nodes[i:]
						break
					}
				}
			}
		}
		return nil
	}

	if blackboxMode {
		// WHY: Keep blackbox mode strictly read-only — only open .rewit if it already exists.
		if _, err := os.Stat(filepath.Join(*ws, ".rewit")); err == nil {
			if err := loadWorkspaceSteps(); err != nil {
				return err
			}
		}
	} else {
		if err := loadWorkspaceSteps(); err != nil {
			return err
		}
	}

	resolvedLog := strings.TrimSpace(*logPath)
	if resolvedLog == "" {
		resolvedLog = telemetry.DefaultLogPath()
	}
	records, err := telemetry.Load(resolvedLog)
	if err != nil {
		return err
	}

	if blackboxMode {
		resolvedTranscript := strings.TrimSpace(*transcriptPath)
		if resolvedTranscript == "" || resolvedTranscript == "auto" || resolvedTranscript == "latest" {
			convHint := ""
			for i := len(nodes) - 1; i >= 0; i-- {
				if strings.TrimSpace(nodes[i].ConversationID) != "" {
					convHint = strings.TrimSpace(nodes[i].ConversationID)
					break
				}
			}
			if found := blackbox.DiscoverAntigravityTranscript(convHint); found != "" {
				resolvedTranscript = found
			} else if resolvedTranscript == "auto" || resolvedTranscript == "latest" {
				resolvedTranscript = ""
			}
		} else {
			resolvedTranscript = blackbox.ResolveSessionRef(resolvedTranscript)
		}

		tl, err := blackbox.BuildTimeline(blackbox.MergeOptions{
			TranscriptPath:   resolvedTranscript,
			GeminyPath:       strings.TrimSpace(*geminyPath),
			TelemetryRecords: records,
			Steps:            nodes,
		})
		if err != nil {
			return err
		}
		if *diagnose {
			tl.Anomalies = blackbox.Diagnose(tl, blackbox.DefaultDiagnoseOptions())
		}
		if outPath := strings.TrimSpace(*exportAgentData); outPath != "" {
			ad := tl.ToAgentData(filepath.Base(tl.SessionPath))
			data, err := json.MarshalIndent(ad, "", "  ")
			if err != nil {
				return fmt.Errorf("rewit trace: encode agent-data: %w", err)
			}
			if err := os.WriteFile(outPath, append(data, '\n'), 0o644); err != nil {
				return fmt.Errorf("rewit trace: write %s: %w", outPath, err)
			}
		}

		outFmt := *format
		if *jsonOut && outFmt == "text" {
			outFmt = "json"
		}
		switch outFmt {
		case "json":
			return json.NewEncoder(stdout).Encode(tl)
		case "agent-data":
			return json.NewEncoder(stdout).Encode(tl.ToAgentData(filepath.Base(tl.SessionPath)))
		default:
			fmt.Fprint(stdout, blackbox.FormatTimelineText(tl))
			return nil
		}
	}

	rep := telemetry.CorrelateSteps(nodes, records, telemetry.CorrelateOptions{
		IncludeRecords: *includeRecs,
		MatchGitBranch: *matchBranch,
	})
	rep.LogPath = resolvedLog

	outFmt := *format
	if *jsonOut && outFmt == "text" {
		outFmt = "json"
	}
	switch outFmt {
	case "json":
		return json.NewEncoder(stdout).Encode(rep)
	case "agent-data":
		ad := telemetry.AgentData{
			Agents: map[string]telemetry.AgentSpec{
				"rewit": {AgentType: "causal_runtime"},
			},
		}
		for idx, st := range rep.Steps {
			ev := telemetry.NewTurnEvent("rewit.step", map[string]any{
				"gen_ai.conversation.id": st.StepID,
				"gen_ai.agent.name":      st.Branch,
				"tokens_total":           st.Summary.TotalTokens,
				"cache_hit_ratio":        st.Summary.CacheHitRatio,
				"matched_by":             st.MatchedBy,
			})
			ad.Turns = append(ad.Turns, telemetry.AgentTurn{
				TurnID:    st.StepID,
				TurnIndex: idx,
				Events:    []telemetry.TurnEvent{ev},
			})
		}
		return json.NewEncoder(stdout).Encode(ad)
	case "experiment":
		activeBranch := *branch
		if activeBranch == "" && len(rep.Steps) > 0 {
			activeBranch = rep.Steps[len(rep.Steps)-1].Branch
		}
		run := telemetry.NewExperimentRun("trace_"+activeBranch, activeBranch)
		run.Params["log_path"] = resolvedLog
		for i, st := range rep.Steps {
			run.LogTimeSeriesMetric("total_tokens", i+1, float64(st.Summary.TotalTokens))
			run.LogTimeSeriesMetric("cache_hit_ratio", i+1, st.Summary.CacheHitRatio)
		}
		run.LogSummaryMetric("total_tokens", float64(rep.Total.TotalTokens))
		run.LogSummaryMetric("cache_hit_ratio", rep.Total.CacheHitRatio)
		run.LogSummaryMetric("steps", float64(len(rep.Steps)))
		return json.NewEncoder(stdout).Encode(run)
	default:
		fmt.Fprint(stdout, telemetry.FormatText(rep))
		return nil
	}
}

func runInit(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	gitHooks := fs.Bool("git-hooks", true, "install post-commit and prepare-commit-msg git hooks")
	agentHooks := fs.Bool("agent-hooks", true, "configure .agents/hooks.json for SessionStart/PostToolUse")
	force := fs.Bool("force", false, "overwrite existing rewit hook files/entries")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := setup.Init(setup.InitOptions{
		Workspace:  *ws,
		GitHooks:   *gitHooks,
		AgentHooks: *agentHooks,
		Force:      *force,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprintf(stdout, "initialized rewit in %s\n", rep.Workspace)
	if rep.BaselineStepID != "" {
		fmt.Fprintf(stdout, "  baseline: %s\n", rep.BaselineStepID)
	}
	if rep.GitExcludeAdded {
		fmt.Fprintln(stdout, "  git exclude: added .rewit/")
	}
	for _, h := range rep.InstalledHooks {
		fmt.Fprintf(stdout, "  installed: %s\n", h)
	}
	for _, h := range rep.SkippedHooks {
		fmt.Fprintf(stdout, "  kept:      %s\n", h)
	}
	fmt.Fprintf(stdout, "\nMCP config snippet (mcp_config.json):\n%s\n", rep.MCPSnippet)
	return nil
}

func runDoctor(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := setup.Doctor(*ws)
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprint(stdout, setup.FormatDoctorText(rep))
	return nil
}

func runConverge(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("converge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	keep := fs.Int("keep", 0, "rolling window: keep at most N newest snapshots (0 disables)")
	coldAfter := fs.Duration("cold-after", reconcile.DefaultColdAfter, "APFS-compress non-HEAD snapshots older than this duration (0 disables)")
	orphanTTL := fs.Duration("orphan-ttl", reconcile.DefaultOrphanTTL, "clean leftover .rewit/tmp worktrees older than this duration (0 disables)")
	dryRun := fs.Bool("dry-run", false, "preview convergence actions without modifying state")
	bgQoS := fs.Bool("bg-qos", false, "run convergence under XNU PRIO_DARWIN_BG + IOPOL_THROTTLE (E-core)")
	compactTokens := fs.Int("compact-tokens", 0, "plan non-destructive compaction when estimated tokens exceed threshold (0 disables)")
	compactRetain := fs.Int("compact-retain", 8, "tail events to retain verbatim during compaction")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rep, err := reconcile.Converge(context.Background(), reconcile.Options{
		Workspace:             *ws,
		KeepSnapshots:         *keep,
		ColdAfter:             *coldAfter,
		OrphanTTL:             *orphanTTL,
		DryRun:                *dryRun,
		BackgroundQoS:         *bgQoS,
		CompactTokenThreshold: *compactTokens,
		CompactRetentionSize:  *compactRetain,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprintln(stdout, reconcile.FormatReport(rep))
	return nil
}

func runWatch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	debounce := fs.Duration("debounce", reconcile.DefaultDebounce, "debounce duration for coalescing kqueue Edge events")
	keep := fs.Int("keep", 32, "rolling window: keep at most N newest snapshots (0 disables)")
	coldAfter := fs.Duration("cold-after", reconcile.DefaultColdAfter, "APFS-compress non-HEAD snapshots older than this duration (0 disables)")
	orphanTTL := fs.Duration("orphan-ttl", reconcile.DefaultOrphanTTL, "clean leftover .rewit/tmp worktrees older than this duration (0 disables)")
	gateSocket := fs.String("gate-socket", "", "optional aapl_gate.sock path (or \"auto\" to use AAPL_GATE_SOCKET / default temp path)")
	useFSEvents := fs.Bool("fsevents", true, "use native macOS CoreServices FSEvents for recursive whole-tree watching when gate-socket is unset")
	hookSocket := fs.String("hook-socket", "", "optional AF_UNIX socket path for LOCAL_PEERPID-verified hook event ingestion")
	ingestCount := fs.Int("ingest-count", 16, "flush ingest buffer after N events")
	ingestIdle := fs.Duration("ingest-idle", 30*time.Second, "flush ingest buffer after idle duration")
	ingestOverlap := fs.Int("ingest-overlap", 2, "overlap tail events carried into next ingest window")
	jsonOut := fs.Bool("json", false, "output JSON lines per convergence pass")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedGate := strings.TrimSpace(*gateSocket)
	if resolvedGate == "auto" {
		candidate := reconcile.DefaultGateSocketPath()
		if _, err := os.Stat(candidate); err == nil {
			resolvedGate = candidate
			fmt.Fprintf(stderr, "rewit watch: using aapl_gate socket %s\n", resolvedGate)
		} else {
			fmt.Fprintf(stderr, "rewit watch: %s not found, falling back to local kqueue\n", candidate)
			resolvedGate = ""
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	enc := json.NewEncoder(stdout)
	return reconcile.Watch(ctx, reconcile.WatchOptions{
		Converge: reconcile.Options{
			Workspace:     *ws,
			KeepSnapshots: *keep,
			ColdAfter:     *coldAfter,
			OrphanTTL:     *orphanTTL,
		},
		Debounce:    *debounce,
		GateSocket:  resolvedGate,
		UseFSEvents: *useFSEvents,
		HookSocket:  strings.TrimSpace(*hookSocket),
		IngestConfig: reconcile.IngestConfig{
			EventCountThreshold: *ingestCount,
			IdleDuration:        *ingestIdle,
			OverlapEventCount:   *ingestOverlap,
		},
		OnConverge: func(rep reconcile.Report, err error) {
			if err != nil {
				fmt.Fprintf(stderr, "rewit watch: converge error: %v\n", err)
				return
			}
			if *jsonOut {
				_ = enc.Encode(rep)
				return
			}
			fmt.Fprintf(stdout, "[%s] %s\n", rep.Timestamp.Format(time.RFC3339), reconcile.FormatReport(rep))
		},
	})
}

func runReplay(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stdout, "usage: rewit replay <record|stub|list|cache-key> [flags] [-- command...]")
		return nil
	}

	sub := args[0]
	fs := flag.NewFlagSet("replay "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	stepID := fs.String("step", "", "step ID")
	toolName := fs.String("tool", "shell", "tool name")
	inputFlag := fs.String("input", "", "recorded tool input (passive record mode)")
	outputFlag := fs.String("output", "", "recorded tool output (passive record mode)")
	exitFlag := fs.Int("exit", 0, "recorded exit code (passive record mode)")
	passive := fs.Bool("passive", false, "record provided -input/-output without executing a command")
	verifyFlag := fs.Bool("verify", false, "mark -step as verified/green when exit code is 0")
	injectErr := fs.String("inject-error", "", "Environment Simulation: inject forced error message")
	injectLatency := fs.Duration("inject-latency", 0, "Environment Simulation: inject latency spike before execution")
	injectExit := fs.Int("inject-exit", 0, "Environment Simulation: inject non-zero exit code")
	mockOutput := fs.String("mock-output", "", "Environment Simulation: inject mock stdout/output")
	pipelineName := fs.String("pipeline", "", "pipeline scope name for 4-tuple cache key")
	inputArtifacts := fs.String("input-artifacts", "", "comma-separated upstream input artifact IDs for cascading cache invalidation")
	cacheDir := fs.String("cache-dir", "", "optional directory to fingerprint via APFS getattrlistbulk(2) as an input artifact")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	store, err := replay.NewFileStore(*ws)
	if err != nil {
		return err
	}
	rest := fs.Args()

	switch sub {
	case "cache-key":
		artifacts := splitCSV(*inputArtifacts)
		if *cacheDir != "" {
			digest, derr := replay.DirArtifactDigest(*cacheDir)
			if derr != nil {
				return derr
			}
			artifacts = append(artifacts, digest)
		}
		spec := replay.CacheKeySpec{
			PipelineName:     *pipelineName,
			ToolName:         *toolName,
			OrderedCommands:  rest,
			InputArtifactIDs: artifacts,
		}
		key := replay.HashCacheKey(spec)
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"cache_key": key,
				"spec":      spec,
			})
		}
		fmt.Fprintln(stdout, key)
		return nil

	case "record", "stub":
		if sub == "record" && len(rest) == 0 && (*passive || *inputFlag != "" || *outputFlag != "") {
			rec, recErr := store.Record(replay.ToolIO{
				StepID:   *stepID,
				ToolName: *toolName,
				Input:    *inputFlag,
				Output:   *outputFlag,
				ExitCode: *exitFlag,
			})
			if recErr != nil {
				return recErr
			}
			if *stepID != "" && rec.ExitCode == 0 && (*verifyFlag || isVerificationCommand(*toolName, rec.Input)) {
				if dagStore, err := dag.NewFileStore(*ws); err == nil {
					_, _ = dagStore.MarkVerified(*stepID, rec.ToolName)
				}
			}
			return printReplayRecord(stdout, rec, *jsonOut)
		}
		if len(rest) == 0 {
			return fmt.Errorf("usage: rewit replay %s [-C dir] [-step id] [-tool name] [-input s -output s -exit 0] -- <command...>", sub)
		}
		mode := replay.ModeRecord
		if sub == "stub" {
			mode = replay.ModeStub
		}
		execFn := replay.ExecCommand(*ws)
		if *injectErr != "" || *injectLatency > 0 || *injectExit != 0 || *mockOutput != "" {
			execFn = replay.WrapWithSimulation(execFn, []replay.FaultInjection{{
				ToolName:       *toolName,
				InjectLatency:  *injectLatency,
				InjectError:    *injectErr,
				InjectExitCode: *injectExit,
				MockOutput:     *mockOutput,
			}})
		}
		cmdInput := strings.Join(rest, " ")
		if *pipelineName != "" || *inputArtifacts != "" || *cacheDir != "" {
			artifacts := splitCSV(*inputArtifacts)
			if *cacheDir != "" {
				digest, derr := replay.DirArtifactDigest(*cacheDir)
				if derr != nil {
					return derr
				}
				artifacts = append(artifacts, digest)
			}
			key := replay.HashCacheKey(replay.CacheKeySpec{
				PipelineName:     *pipelineName,
				ToolName:         *toolName,
				OrderedCommands:  rest,
				InputArtifactIDs: artifacts,
			})
			cmdInput = cmdInput + " #cache_key=" + key[:16]
		}
		runner := replay.NewRunner(store, mode, execFn)
		rec, execErr := runner.Run(context.Background(), *stepID, *toolName, cmdInput, nil)
		if execErr == nil && *stepID != "" && rec.ExitCode == 0 && (*verifyFlag || isVerificationCommand(*toolName, rec.Input)) {
			if dagStore, err := dag.NewFileStore(*ws); err == nil {
				_, _ = dagStore.MarkVerified(*stepID, rec.ToolName)
			}
		}
		if rec.ID != "" {
			if err := printReplayRecord(stdout, rec, *jsonOut); err != nil {
				return err
			}
		}
		return execErr

	case "list":
		var entries []replay.ToolIO
		if *stepID != "" {
			entries = store.ListByStep(*stepID)
		} else {
			entries = store.ListAll()
		}
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(entries)
		}
		for _, e := range entries {
			fmt.Fprintf(stdout, "%s\tstep=%s\ttool=%s\texit=%d\tinput=%q\n", e.ID, e.StepID, e.ToolName, e.ExitCode, e.Input)
		}
		return nil

	default:
		return fmt.Errorf("rewit replay: unknown action %q", sub)
	}
}

func printReplayRecord(stdout io.Writer, rec replay.ToolIO, jsonOut bool) error {
	if jsonOut {
		return json.NewEncoder(stdout).Encode(rec)
	}
	fmt.Fprintf(stdout, "%s\tstubbed=%v\texit=%d\t%s", rec.ID, rec.Stubbed, rec.ExitCode, rec.Output)
	if !strings.HasSuffix(rec.Output, "\n") {
		fmt.Fprintln(stdout)
	}
	return nil
}

func runTry(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("try", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	fromRef := fs.String("from", "", "base step ID or branch (defaults to active HEAD)")
	promote := fs.String("promote", "", "promote winning variant: auto or <label>")
	cleanup := fs.Bool("cleanup", true, "remove temporary forked worktrees after snapshotting")
	seatbelt := fs.Bool("seatbelt", false, "run each variant inside a macOS Seatbelt (.sb) workspace sandbox")
	denyNetwork := fs.Bool("deny-network", false, "block outbound network inside Seatbelt sandbox (requires -seatbelt)")
	timeout := fs.Duration("timeout", 0, "per-variant execution timeout (kills entire process group on expiry)")
	warmCache := fs.Bool("warm-cache", false, "APFS COW-clone ignored build/cache dirs (target/, .build/, node_modules/, etc.) into temporary forked worktrees")
	warmCacheDirs := fs.String("warm-cache-dirs", "", "comma-separated workspace-relative cache dirs to warm-clone (implies -warm-cache)")
	causalTrace := fs.Bool("causal", false, "capture runtime causality (files read/written, getenv, spawns, net) via librewit_trace.dylib and compute First Divergence")
	traceLib := fs.String("trace-lib", "", "explicit path to librewit_trace.dylib (defaults to ~/.local/libexec/rewit/librewit_trace.dylib)")
	rubricFile := fs.String("rubric", "", "optional RubricGroup JSON file for Shared-Rubric multi-candidate evaluation")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	jsonOut := fs.Bool("json", false, "output JSON")
	var casesFlag stringSliceFlag
	fs.Var(&casesFlag, "case", "named variant in label=command format (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var variants []matrix.Variant
	for _, raw := range casesFlag {
		parts := strings.SplitN(raw, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return fmt.Errorf("rewit try: invalid -case %q (expected label=command)", raw)
		}
		variants = append(variants, matrix.Variant{
			Label:   strings.TrimSpace(parts[0]),
			Command: strings.TrimSpace(parts[1]),
		})
	}
	for _, cmdStr := range fs.Args() {
		variants = append(variants, matrix.Variant{
			Label:   fmt.Sprintf("try-%d", len(variants)+1),
			Command: cmdStr,
		})
	}
	if len(variants) == 0 {
		return fmt.Errorf("usage: rewit try [-C dir] [-from ref] [-promote auto|label] [-case label=cmd] [-json] -- <cmd1> <cmd2>")
	}

	snapStore, err := snapshot.NewStore(*ws)
	if err != nil {
		return err
	}
	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	replayStore, err := replay.NewFileStore(*ws)
	if err != nil {
		return err
	}
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	var baseNode dag.StepNode
	if *fromRef != "" {
		baseNode, err = resolveNodeRef(dagStore, *fromRef)
		if err != nil {
			return err
		}
	} else {
		var ok bool
		baseNode, ok = dagStore.Head()
		if !ok {
			return fmt.Errorf("rewit try: no active head in %s (run `rewit step` first)", *ws)
		}
	}

	var rubricGroup *diff.RubricGroup
	if *rubricFile != "" {
		raw, rerr := os.ReadFile(*rubricFile)
		if rerr != nil {
			return fmt.Errorf("rewit try: read rubric %s: %w", *rubricFile, rerr)
		}
		var rg diff.RubricGroup
		if uerr := json.Unmarshal(raw, &rg); uerr != nil {
			return fmt.Errorf("rewit try: parse rubric %s: %w", *rubricFile, uerr)
		}
		rubricGroup = &rg
	}

	rep, err := matrix.Run(context.Background(), matrix.Options{
		BaseNode:      baseNode,
		Variants:      variants,
		SnapStore:     snapStore,
		DAGStore:      dagStore,
		ReplayStore:   replayStore,
		TruthStore:    truthStore,
		Ignore:        parseOptions(*ignoreFlag).Ignore,
		WarmCache:     *warmCache,
		WarmCacheDirs: splitCSV(*warmCacheDirs),
		Promote:       *promote,
		Cleanup:       *cleanup,
		Sandbox: matrix.SandboxOptions{
			EnableSeatbelt: *seatbelt,
			DenyNetwork:    *denyNetwork,
			Timeout:        *timeout,
			CausalTrace:    *causalTrace,
			TraceLibPath:   *traceLib,
		},
		RubricGroup: rubricGroup,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(rep)
	}
	fmt.Fprint(stdout, matrix.RenderMarkdown(rep))
	return nil
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "default workspace directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv := &mcp.Server{
		WorkspaceRoot: *ws,
		Version:       gitInfo,
	}
	return srv.Serve(context.Background(), stdin, stdout)
}

func runSearch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("C", ".", "workspace directory")
	kindFlag := fs.String("kind", "", "comma-separated record kinds to search (step,decision,claim,lesson,all)")
	branch := fs.String("branch", "", "filter search to a specific branch")
	includeStale := fs.Bool("include-stale", false, "include stale and superseded claims/lessons")
	limit := fs.Int("limit", 10, "maximum number of results to return")
	minScore := fs.Float64("min-score", 0, "minimum fused score threshold")
	queryFlag := fs.String("q", "", "search query (alternative to positional args)")
	var filterGroupFlags stringSliceFlag
	fs.Var(&filterGroupFlags, "filter-group", "DNF AND-group of metadata predicates (field=val,field!=val; repeatable for OR)")
	lossPattern := fs.String("loss-pattern", "", "filter by one of the 26 standardized Loss Pattern Taxonomy labels")
	listLossPatterns := fs.Bool("loss-patterns", false, "list all 26 standardized Loss Pattern Taxonomy labels and exit")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if *listLossPatterns {
		patterns := search.AllLossPatterns()
		if *jsonOut {
			return json.NewEncoder(stdout).Encode(patterns)
		}
		for _, p := range patterns {
			fmt.Fprintf(stdout, "%s\t[%s]\n", p, search.LossPatternCategory(p))
		}
		return nil
	}

	var filterGroups []search.FilterGroup
	for _, rawGroup := range filterGroupFlags {
		var fg search.FilterGroup
		for _, term := range splitCSV(rawGroup) {
			switch {
			case strings.Contains(term, "!="):
				parts := strings.SplitN(term, "!=", 2)
				fg = append(fg, search.FilterPredicate{Field: strings.TrimSpace(parts[0]), Op: search.OpNeq, Value: strings.TrimSpace(parts[1])})
			case strings.Contains(term, "="):
				parts := strings.SplitN(term, "=", 2)
				fg = append(fg, search.FilterPredicate{Field: strings.TrimSpace(parts[0]), Op: search.OpEq, Value: strings.TrimSpace(parts[1])})
			default:
				return fmt.Errorf("rewit search: invalid -filter-group predicate %q (expected field=val or field!=val)", term)
			}
		}
		if len(fg) > 0 {
			filterGroups = append(filterGroups, fg)
		}
	}
	if *lossPattern != "" {
		if !search.IsValidLossPattern(search.LossPattern(*lossPattern)) {
			return fmt.Errorf("rewit search: unknown -loss-pattern %q (use -loss-patterns to list valid labels)", *lossPattern)
		}
		filterGroups = append(filterGroups, search.FilterGroup{{
			Field: "tags",
			Op:    search.OpContains,
			Value: *lossPattern,
		}})
	}

	query := strings.TrimSpace(*queryFlag)
	if query == "" {
		query = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	if query == "" && *lossPattern != "" {
		query = *lossPattern
	}
	if query == "" {
		return fmt.Errorf("usage: rewit search [-C dir] [-kind step,decision,claim,lesson] [-branch name] [-filter-group k=v] [-loss-pattern label] [-include-stale] [-limit 10] [-json] <query>")
	}

	kinds, err := search.ParseKinds(*kindFlag)
	if err != nil {
		return err
	}

	dagStore, err := dag.NewFileStore(*ws)
	if err != nil {
		return err
	}
	truthStore, err := truth.NewFileStore(*ws)
	if err != nil {
		return err
	}

	res, err := search.Search(dagStore, truthStore, search.Options{
		Query:        query,
		Kinds:        kinds,
		Branch:       *branch,
		FilterGroups: filterGroups,
		IncludeStale: *includeStale,
		Limit:        *limit,
		MinScore:     *minScore,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprint(stdout, search.FormatText(res))
	return nil
}
