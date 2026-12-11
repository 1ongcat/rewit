#!/usr/bin/env bash
# Antigravity / Agent lifecycle hook wrapper for rewit.
# Reads hook JSON payload from stdin and records an APFS snapshot + DAG step.

set -euo pipefail

if ! command -v rewit >/dev/null 2>&1 || ! command -v jaq >/dev/null 2>&1; then
	exit 0
fi

payload="$(cat)"
if [[ -z "$payload" ]]; then
	exit 0
fi

cwd="$(printf '%s' "$payload" | jaq -r '.cwd // .workspacePaths[0] // ""')"
if [[ -z "$cwd" || ! -d "$cwd" ]]; then
	exit 0
fi

conv_id="$(printf '%s' "$payload" | jaq -r '.conversationId // ""')"
event_name="$(printf '%s' "$payload" | jaq -r '.hookEventName // "hook"')"
tool_name="$(printf '%s' "$payload" | jaq -r '.toolCall.name // ""')"
tool_id="$(printf '%s' "$payload" | jaq -r '.toolCall.id // ""')"

note="$event_name"
if [[ -n "$tool_name" ]]; then
	note="${event_name}:${tool_name}"
fi

rewit step \
	-C "$cwd" \
	-conv "$conv_id" \
	-trace "$tool_id" \
	-note "$note" >/dev/null 2>&1 || true
