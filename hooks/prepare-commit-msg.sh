#!/usr/bin/env bash
# Git prepare-commit-msg hook for rewit.
# Generates a draft commit message from the intra-commit causal micro-history
# when opening an interactive commit editor (no -m / -F / merge / squash).
#
# Install into a repo:
#   cp hooks/prepare-commit-msg.sh .git/hooks/prepare-commit-msg && chmod +x .git/hooks/prepare-commit-msg

set -euo pipefail

commit_msg_file="${1:-}"
commit_source="${2:-}"

if [ -z "$commit_msg_file" ] || [ ! -f "$commit_msg_file" ]; then
	exit 0
fi

# Skip if message was already provided (-m/-F), or during merge/squash/amend.
case "$commit_source" in
message | merge | squash | commit)
	exit 0
	;;
esac

if ! command -v rewit >/dev/null 2>&1; then
	exit 0
fi

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
draft="$(rewit summarize -C "$repo_root" -format commit 2>/dev/null || true)"
if [ -z "$draft" ]; then
	exit 0
fi

tmp_file="$(mktemp)"
{
	printf '%s\n\n' "$draft"
	cat "$commit_msg_file"
} >"$tmp_file"
mv "$tmp_file" "$commit_msg_file"
