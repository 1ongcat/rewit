---
name: rewit
description: Operates the rewit Causal Epistemic Runtime (APFS COW snapshots, intra-commit timeline, parallel counterfactual try with -warm-cache and -causal runtime tracing, First Divergence diff, file-backed truth claims, user decision records, and agy-pcp token/cache trace) via CLI or MCP. Use when the user asks to rewind/fork/diff workspace states, run parallel fix experiments, diagnose runtime First Divergence, record architectural decisions or pinned lessons, check intra-commit status/summarize, initialize rewit hooks, or inspect agy-pcp token/cache attribution.
---

# `rewit` Operating Playbook

`rewit` manages **intra-commit micro-history** (between the previous `git commit` baseline and the next commit) without touching `.git`. Prefer `rewit` MCP tools when the `rewit` MCP server is connected; otherwise run the `rewit` CLI directly.

## 1. Zero-Friction Onboarding

```sh
rewit init -C <ws>     # initializes .rewit, git exclude, git hooks, and .agents/hooks.json
rewit doctor -C <ws>   # verifies APFS clonefile(2), hooks, companion tools, and agy-pcp telemetry
```

## 2. When to Call Which Operation (High-Signal Rules)

| Situation | CLI / MCP Action | Why |
| :--- | :--- | :--- |
| Starting a risky refactor | `rewit step -C <ws> -note "before <task>"` (`rewit_step`) | Zero-copy APFS rollback anchor |
| Tests / build just passed | `rewit step -C <ws> -green -note "tests green"` (`rewit_step` with `green: true`) | Moves `-last-green` safe-point forward |
| Stuck or broken edit | `rewit rewind -C <ws> -last-green` (`rewit_rewind` with `last_green: true`) | Instant workspace restore without touching `.git` |
| 2–3 competing fix ideas | `rewit try -C <ws> -warm-cache -promote auto -case a="..." -case b="..."` (`rewit_try` with `warm_cache: true`) | Parallel APFS COW worktrees with O(1) cloned build caches (`target/`, `.build/`, `node_modules/`, etc.); auto-promotes first green variant |
| Why did run A pass and run B fail? | `rewit try -C <ws> -warm-cache -causal -case a="..." -case b="..."` or `rewit diff -C <ws> -causal <a> <b>` | Captures runtime `open`/`getenv`/`spawn`/`connect` via zero-CGO `librewit_trace.dylib`, reports **First Divergence**, and auto-binds read files into `truth.Claim` evidence on `-promote` |
| User makes a design choice | Pass `-decision`, `-rejected`, `-rationale`, `-decision-scope branch\|global` on `step`/`fork`/`rewind`/`apply` | Preserves "why" in tree, handoff, SessionStart, and commit drafts |
| Recording a fragile fact | `rewit truth add -C <ws> -evidence path1,path2 -summary "..."` (`rewit_truth_add`) | Auto-marks `stale` on `reconcile` if evidence file hashes drift |
| Cross-commit gotcha/invariant | `rewit truth add -C <ws> -pin -tags ... -summary "..."` (`rewit_truth_add` with `pin: true`) | Survives `checkpoint`, `rewind`, and syncs to `.rewit/lessons.md` |
| Delegating to a subagent | `rewit handoff -C <ws>` (`rewit_handoff`) | Compact AST/symbol delta + decisions + active claims (saves tokens) |
| Preparing a commit / PR | `rewit summarize -C <ws> -format commit\|pr` (`rewit_summarize`) | Distills intra-commit steps + decisions into commit/PR text |
| Auditing token/cache burn or session anomalies | `rewit trace -C <ws> -diagnose` (`-transcript` auto-discovers Antigravity; also supports Grok JSONL/`-geminy`) (`rewit_trace`) | Correlates steps, Antigravity/Grok transcripts, `geminy --events`, and `agy-pcp` telemetry; detects `loop_thrashing`, `cache_cliff`, `token_spike`, `failed_chain` |
| Comparing two agent runs (Replay Diff) | `rewit diff -session <run_a|conv_id> <run_b|conv_id|latest>` (`rewit_session_diff`) | Pure read-only trajectory metrics (`EvaluateTrajectory`), **First Trajectory Divergence**, and token/anomaly deltas |

## 3. Guardrails

- **Same APFS volume**: `rewit` snapshots and `fork -dir` must reside on the same APFS volume (`EXDEV` otherwise).
- **Never edit `.rewit/` manually**: always use `rewit` CLI/MCP so `oplog.jsonl`, `claims.jsonl`, and `lessons.md` stay consistent.
- **Keep noise low**: do not call `rewit_step` after every trivial read-only command; snapshot at meaningful milestones, before risky edits, and after green verifications.
