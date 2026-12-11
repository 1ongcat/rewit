#!/usr/bin/env bash
# Antigravity / Agent lifecycle hook wrapper for rewit.
# Streams hook JSON payload from stdin into `rewit hook -inject-context` to:
#   1. Capture APFS COW workspace snapshot + causal DAG step node
#   2. Record tool I/O entry in .rewit/tool_io.jsonl (on PostToolUse)
#   3. Inject intra-commit status, user decisions, and pinned lessons (on SessionStart)

set -euo pipefail

if ! command -v rewit >/dev/null 2>&1; then
	printf '{}\n'
	exit 0
fi

rewit hook -inject-context 2>/dev/null || printf '{}\n'
