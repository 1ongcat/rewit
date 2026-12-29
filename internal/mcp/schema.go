package mcp

func toolDefinitions() []toolDef {
	wsProp := map[string]any{"type": "string", "description": "Workspace directory (defaults to server root)"}
	decisionProp := map[string]any{
		"description": "Optional user decision (string shorthand for choice, or object {intent, constraints, question, choice, rejected, rationale, opinions, scope, decided_by})",
		"oneOf": []map[string]any{
			{"type": "string"},
			{
				"type": "object",
				"properties": map[string]any{
					"question":   map[string]any{"type": "string"},
					"choice":     map[string]any{"type": "string"},
					"rejected":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"rationale":  map[string]any{"type": "string"},
					"scope":      map[string]any{"type": "string", "enum": []string{"branch", "global"}},
					"decided_by": map[string]any{"type": "string"},
				},
			},
		},
	}
	return []toolDef{
		{
			Name:        "rewit_step",
			Description: "Capture an incremental APFS COW snapshot and append a causal DAG node.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":  wsProp,
					"branch":     map[string]any{"type": "string"},
					"note":       map[string]any{"type": "string"},
					"conv_id":    map[string]any{"type": "string"},
					"session_id": map[string]any{"type": "string"},
					"trace_id":   map[string]any{"type": "string"},
					"green":      map[string]any{"type": "boolean"},
					"decision":   decisionProp,
				},
			},
		},
		{
			Name:        "rewit_rewind",
			Description: "Rewind active timeline head to target step ID (or last_green safe-point) and restore workspace from its snapshot.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":  wsProp,
					"target":     map[string]any{"type": "string", "description": "Step ID to rewind to"},
					"last_green": map[string]any{"type": "boolean", "description": "Rewind to most recent verified/green step"},
					"decision":   decisionProp,
				},
			},
		},
		{
			Name:        "rewit_fork",
			Description: "Fork a new causal branch from a historical step or branch.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"from", "branch"},
				"properties": map[string]any{
					"workspace": wsProp,
					"from":      map[string]any{"type": "string"},
					"branch":    map[string]any{"type": "string"},
					"decision":  decisionProp,
				},
			},
		},
		{
			Name:        "rewit_diff",
			Description: "Compare two timeline steps or branches (files, optional difft, and tool I/O).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"left", "right"},
				"properties": map[string]any{
					"workspace":  wsProp,
					"left":       map[string]any{"type": "string"},
					"right":      map[string]any{"type": "string"},
					"structural": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_handoff",
			Description: "Build a typed state handoff pack (file deltas, AST symbol deltas, failed tools, active claims).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"base":      map[string]any{"type": "string"},
					"target":    map[string]any{"type": "string"},
					"format":    map[string]any{"type": "string", "enum": []string{"markdown", "json"}},
				},
			},
		},
		{
			Name:        "rewit_try",
			Description: "Run parallel counterfactual experiments on isolated APFS COW forked worktrees.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"cases"},
				"properties": map[string]any{
					"workspace":       wsProp,
					"from":            map[string]any{"type": "string"},
					"cases":           map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					"promote":         map[string]any{"type": "string"},
					"warm_cache":      map[string]any{"type": "boolean"},
					"warm_cache_dirs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"causal":          map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_truth_gc",
			Description: "Run reachability garbage collection on unreachable snapshots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":        wsProp,
					"keep_active_only": map[string]any{"type": "boolean"},
					"dry_run":          map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_tree",
			Description: "Render the causal DAG as an ASCII tree or Mermaid flowchart.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"format":    map[string]any{"type": "string", "enum": []string{"ascii", "mermaid"}},
					"all":       map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_checkpoint",
			Description: "Create a fresh baseline snapshot, prune older pre-checkpoint snapshots, and sync pinned lessons.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"note":      map[string]any{"type": "string"},
					"dry_run":   map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_truth_add",
			Description: "Record an epistemic claim or pinned cross-commit lesson.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"summary"},
				"properties": map[string]any{
					"workspace":  wsProp,
					"summary":    map[string]any{"type": "string"},
					"step_id":    map[string]any{"type": "string"},
					"pin":        map[string]any{"type": "boolean"},
					"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"evidence":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Workspace-relative file paths whose content hashes back this claim"},
					"supersedes": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_truth_pin",
			Description: "Pin or unpin an epistemic claim so it persists across commits and rewinds.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"workspace": wsProp,
					"id":        map[string]any{"type": "string"},
					"pinned":    map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_truth_lessons",
			Description: "List active pinned cross-commit lessons in markdown or json format.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"format":    map[string]any{"type": "string", "enum": []string{"markdown", "json"}},
				},
			},
		},
		{
			Name:        "rewit_truth_reconcile",
			Description: "Reconcile epistemic claims against the active causal timeline and file-level evidence hashes.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"head_id":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_summarize",
			Description: "Distill intra-commit micro-history (since latest checkpoint) into a commit message, PR markdown, or JSON summary.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
					"base":      map[string]any{"type": "string"},
					"target":    map[string]any{"type": "string"},
					"format":    map[string]any{"type": "string", "enum": []string{"commit", "pr", "markdown", "json"}},
					"title":     map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "rewit_apply",
			Description: "Apply the net file diff from a target branch or step (relative to base/LCA) onto the active workspace.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"target"},
				"properties": map[string]any{
					"workspace": wsProp,
					"target":    map[string]any{"type": "string"},
					"base":      map[string]any{"type": "string"},
					"paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"conflict":  map[string]any{"type": "string", "enum": []string{"markers", "fail", "ours", "theirs"}},
					"note":      map[string]any{"type": "string"},
					"decision":  decisionProp,
					"no_step":   map[string]any{"type": "boolean"},
					"dry_run":   map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "rewit_status",
			Description: "Summarize current intra-commit timeline status (active branch, steps since checkpoint, last green step, snapshots, and pinned lessons).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace": wsProp,
				},
			},
		},
		{
			Name:        "rewit_trace",
			Description: "Correlate causal steps with agy-pcp telemetry, agent transcripts, and geminy --events; optionally run deterministic 4-class anomaly diagnosis.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workspace":          wsProp,
					"branch":             map[string]any{"type": "string"},
					"step_id":            map[string]any{"type": "string"},
					"all":                map[string]any{"type": "boolean"},
					"log_path":           map[string]any{"type": "string"},
					"match_git_branch":   map[string]any{"type": "boolean"},
					"include_records":    map[string]any{"type": "boolean"},
					"transcript_path":    map[string]any{"type": "string", "description": "Optional agent transcript JSONL (defaults to Antigravity auto-discovery; also supports Grok JSONL)"},
					"geminy_events_path": map[string]any{"type": "string", "description": "Optional geminy --events JSONL stream"},
					"diagnose":           map[string]any{"type": "boolean", "description": "Run zero-LLM anomaly diagnosis (loop_thrashing, cache_cliff, token_spike, failed_chain)"},
				},
			},
		},
		{
			Name:        "rewit_session_diff",
			Description: "Compare two agent session transcripts (Session A baseline vs Session B candidate) with EvaluateTrajectory metrics, First Trajectory Divergence, and anomaly/token deltas.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"session_a", "session_b"},
				"properties": map[string]any{
					"session_a": map[string]any{"type": "string", "description": "Path to baseline/reference session transcript JSONL"},
					"session_b": map[string]any{"type": "string", "description": "Path to candidate session transcript JSONL"},
					"geminy_a":  map[string]any{"type": "string", "description": "Optional geminy --events JSONL for session A"},
					"geminy_b":  map[string]any{"type": "string", "description": "Optional geminy --events JSONL for session B"},
				},
			},
		},
		{
			Name:        "rewit_search",
			Description: "Hybrid fuzzy-semantic search (BM25 + char n-gram + fuzzy subsequence/edit + RRF) across causal DAG steps, user decisions, epistemic truth claims, and pinned lessons. Excludes stale/superseded claims by default.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"workspace":     wsProp,
					"query":         map[string]any{"type": "string", "description": "Free-text query (supports English, Traditional/Simplified Chinese, typos, camelCase/snake_case, and cross-lingual synonyms)."},
					"kinds":         map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"step", "decision", "claim", "lesson"}}},
					"branch":        map[string]any{"type": "string"},
					"include_stale": map[string]any{"type": "boolean"},
					"limit":         map[string]any{"type": "integer"},
					"min_score":     map[string]any{"type": "number"},
				},
			},
		},
	}
}
