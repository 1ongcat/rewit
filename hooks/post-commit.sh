#!/usr/bin/env bash
# Git post-commit hook for rewit.
# Creates a fresh baseline snapshot tagged with the new <branch>@<commit>
# and prunes all pre-commit snapshots from .rewit/snapshots.
#
# Install into a repo:
#   cp hooks/post-commit.sh .git/hooks/post-commit && chmod +x .git/hooks/post-commit

set -euo pipefail

if ! command -v rewit >/dev/null 2>&1; then
	exit 0
fi

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
rewit checkpoint -C "$repo_root" -note "post-commit" >/dev/null 2>&1 || true
