#!/usr/bin/env bash
# Antigravity / Agent lifecycle hook wrapper for rewit.
# Streams hook JSON payload from stdin into `rewit hook` to capture:
#   1. APFS COW workspace snapshot
#   2. Causal DAG step node (conversationId / sessionId / traceId / note)
#   3. Tool I/O entry in .rewit/tool_io.jsonl (when toolCall / tool_name is present)

set -euo pipefail

if ! command -v rewit >/dev/null 2>&1; then
	exit 0
fi

exec rewit hook -quiet >/dev/null 2>&1 || true
