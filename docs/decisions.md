# Architectural Decisions & Why-NOT Log (`rewit`)

Record of non-obvious architectural choices and **rejected alternatives**.
Add a one-line `// WHY: ...` comment above counter-intuitive code.

## DEC-001: Pure Go Core (`CGO_ENABLED=0`) with Direct Darwin/XNU Syscalls

- **Context**: `rewit` needs fast static builds, zero C toolchain friction,
  and native macOS APFS/FSEvents/LZFSE capabilities.
- **Decision**: Keep `cmd/rewit` and `internal/*` pure Go (`CGO_ENABLED=0`),
  invoking XNU syscalls (`clonefile`, `getattrlistbulk`, `F_LOG2PHYS_EXT`,
  `kqueue`) and zero-CGO `libcompression` / CoreServices FSEvents (`e1b7239`,
  `1028f60`).
- **Rejected**:
  - Enabling CGO or embedding external runtime dependencies (Python/Node) in
    the core engine.

## DEC-002: Unconditional Protection of Top-Level `.git` and `.rewit`

- **Context**: APFS `clonefile(2)` snapshot/restore/fork operations operate
  at workspace root granularity.
- **Decision**: Never overwrite or mutate top-level `.git` or `.rewit` during
  any snapshot/restore/rewind, and preserve ignored build/cache trees
  (`target/`, `node_modules/`, `.build/`, etc.).
- **Rejected**:
  - Allowing `.rewitignore` `!pattern` rules to override `.git`/`.rewit`
    protection.

## DEC-003: Same-Volume APFS `clonefile(2)` Semantics (Fail Fast on `EXDEV`)

- **Context**: Cross-volume copies silently lose O(1) CoW guarantees and
  explode disk usage.
- **Decision**: Require snapshot source and destination on the same APFS
  volume and surface `EXDEV` explicitly.
- **Rejected**:
  - Silent fallback to full deep-copy on cross-volume paths.

## DEC-004: Versioned `.githooks/` + `just preflight` Gate

- **Context**: Keep `gofmt`, `go vet`, `staticcheck`, `go test`,
  `shfmt`/`shellcheck`, and `typos` enforced automatically at commit time.
- **Decision**: Track `.githooks/pre-commit` (`core.hooksPath`) delegating to
  changed-only `just preflight` (`SKIP_PREFLIGHT=1` bypass).
- **Rejected**:
  - Manual-only `just check` or unversioned `.git/hooks/` scripts.

## DEC-005: Read-Only Stateless Blackbox Timeline & `trace`/`diff -session` Surface

- **Context**: Route A2 adds flight-blackbox diagnosis and session replay
  diffing (`internal/blackbox/`) across Antigravity (default auto-discovery),
  Grok/xAI JSONL, `geminy --events`, `agy-pcp`, and `rewit` steps.
- **Decision**:
  1. Extend `rewit trace` (`-transcript`, `-geminy`, `-diagnose`,
     `-export-agent-data`) and `rewit diff -session` (`-geminy-a`, `-geminy-b`)
     plus MCP `rewit_trace` / `rewit_session_diff` instead of adding a new
     top-level subcommand.
  2. Default to Antigravity `transcript.jsonl` auto-discovery (workspace
     `ConversationID` -> `ANTIGRAVITY_CONVERSATION_ID` -> newest brain
     transcript) and support Grok/xAI + generic JSONL fallback in one pure-Go
     streaming ingestor.
  3. Keep blackbox analysis strictly read-only and stateless (do not create
     `.rewit/` or write caches under `.rewit/blackbox/`).
- **Rejected**:
  - Adding a separate `rewit blackbox` subcommand, supporting unused third-party
    CLI schemas (Claude Code / Codex), or persisting derived timeline caches
    inside `.rewit/blackbox/`.
