package main

import (
	"fmt"
	"io"
	"os"
)

// gitInfo is injected at build time via -ldflags "-X main.gitInfo=<branch>@<sha>[-dirty]".
var gitInfo = "unknown"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	return runWithStdin(args, os.Stdin, stdout, stderr)
}

func runWithStdin(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printRootUsage(stdout)
		return nil
	}

	switch args[0] {
	case "snapshot":
		return runSnapshot(args[1:], stdout, stderr)
	case "step":
		return runStep(args[1:], stdout, stderr)
	case "rewind":
		return runRewind(args[1:], stdout, stderr)
	case "fork":
		return runFork(args[1:], stdout, stderr)
	case "log":
		return runLog(args[1:], stdout, stderr)
	case "replay":
		return runReplay(args[1:], stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "truth":
		return runTruth(args[1:], stdout, stderr)
	case "tree":
		return runTree(args[1:], stdout, stderr)
	case "handoff":
		return runHandoff(args[1:], stdout, stderr)
	case "summarize":
		return runSummarize(args[1:], stdout, stderr)
	case "apply":
		return runApply(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "trace":
		return runTrace(args[1:], stdout, stderr)
	case "search":
		return runSearch(args[1:], stdout, stderr)
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "converge":
		return runConverge(args[1:], stdout, stderr)
	case "watch":
		return runWatch(args[1:], stdout, stderr)
	case "checkpoint":
		return runCheckpoint(args[1:], stdout, stderr)
	case "try":
		return runTry(args[1:], stdout, stderr)
	case "hook":
		return runHook(args[1:], stdin, stdout, stderr)
	case "mcp":
		return runMCP(args[1:], stdin, stdout, stderr)
	case "version", "-V", "--version":
		fmt.Fprintf(stdout, "rewit %s\n", gitInfo)
		return nil
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	default:
		return fmt.Errorf("rewit: unknown subcommand %q (available: snapshot, step, rewind, fork, log, replay, diff, truth, tree, handoff, summarize, apply, status, trace, search, init, doctor, converge, watch, checkpoint, try, hook, mcp, version)", args[0])
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, "rewit: causal epistemic runtime")
	fmt.Fprintln(w, "usage: rewit <command> [args]")
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  step        capture APFS snapshot and append a causal DAG node")
	fmt.Fprintln(w, "  rewind      rewind timeline head and restore workspace from snapshot")
	fmt.Fprintln(w, "  fork        fork a new branch from a historical step")
	fmt.Fprintln(w, "  log         inspect causal timeline nodes")
	fmt.Fprintln(w, "  tree        render causal DAG as ASCII tree or Mermaid diagram")
	fmt.Fprintln(w, "  replay      record or stub-replay tool I/O")
	fmt.Fprintln(w, "  diff        compare parallel branches, step snapshots, or agent sessions (-session)")
	fmt.Fprintln(w, "  handoff     generate a typed state handoff pack for subagent delegation")
	fmt.Fprintln(w, "  checkpoint  create a fresh baseline snapshot and prune older snapshots")
	fmt.Fprintln(w, "  try         run parallel counterfactual experiments on forked APFS worktrees")
	fmt.Fprintln(w, "  truth       manage epistemic claims and run snapshot GC")
	fmt.Fprintln(w, "  search      hybrid fuzzy-semantic search over steps, decisions, claims, and lessons")
	fmt.Fprintln(w, "  trace       correlate steps, transcripts, geminy events, and agy-pcp telemetry (-diagnose)")
	fmt.Fprintln(w, "  init        initialize .rewit store, git hooks, and .agents/hooks.json")
	fmt.Fprintln(w, "  doctor      check APFS clonefile, hooks, companion tools, and telemetry")
	fmt.Fprintln(w, "  converge    run one-shot Level-triggered state convergence and cold tiering")
	fmt.Fprintln(w, "  watch       run Edge (FSEvents/kqueue/aapl_gate) + Level + Precise Deadline reconciler loop")
	fmt.Fprintln(w, "  snapshot    manage raw APFS workspace snapshots")
	fmt.Fprintln(w, "  hook        ingest agent lifecycle hook JSON (snapshot + step + tool_io)")
	fmt.Fprintln(w, "  mcp         run pure-Go stdio MCP JSON-RPC 2.0 server")
	fmt.Fprintln(w, "  version     print build version (<branch>@<sha>[-dirty])")
}
