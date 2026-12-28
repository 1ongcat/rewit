// Package setup implements zero-friction workspace initialization (`rewit init`)
// and environment diagnostics (`rewit doctor`).
package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"rewit/internal/causal"
	"rewit/internal/dag"
	"rewit/internal/snapshot"
	"rewit/internal/telemetry"
	"rewit/internal/truth"
	"rewit/internal/xnu"
)

// CheckStatus represents the result level of a single doctor check.
type CheckStatus string

const (
	StatusOK   CheckStatus = "ok"
	StatusWarn CheckStatus = "warn"
	StatusFail CheckStatus = "fail"
)

// CheckResult is one diagnostic item in a DoctorReport.
type CheckResult struct {
	Name   string      `json:"name"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail"`
	Hint   string      `json:"hint,omitempty"`
}

// DoctorReport summarizes environment and workspace readiness for rewit.
type DoctorReport struct {
	Workspace  string        `json:"workspace"`
	OK         bool          `json:"ok"`
	Checks     []CheckResult `json:"checks"`
	MCPSnippet string        `json:"mcp_snippet,omitempty"`
}

// InitOptions configures `rewit init`.
type InitOptions struct {
	Workspace  string
	GitHooks   bool
	AgentHooks bool
	Force      bool
}

// InitReport summarizes actions taken by `rewit init`.
type InitReport struct {
	Workspace       string   `json:"workspace"`
	StoreDir        string   `json:"store_dir"`
	BaselineStepID  string   `json:"baseline_step_id,omitempty"`
	GitExcludeAdded bool     `json:"git_exclude_added,omitempty"`
	InstalledHooks  []string `json:"installed_hooks,omitempty"`
	SkippedHooks    []string `json:"skipped_hooks,omitempty"`
	MCPSnippet      string   `json:"mcp_snippet"`
}

const postCommitScript = `#!/usr/bin/env bash
# rewit: post-commit baseline checkpoint
set -euo pipefail
if ! command -v rewit >/dev/null 2>&1; then
	exit 0
fi
repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
rewit checkpoint -C "$repo_root" -note "post-commit" >/dev/null 2>&1 || true
`

const prepareCommitMsgScript = `#!/usr/bin/env bash
# rewit: prepare-commit-msg micro-history draft
set -euo pipefail
commit_msg_file="${1:-}"
commit_source="${2:-}"
if [ -z "$commit_msg_file" ] || [ ! -f "$commit_msg_file" ]; then
	exit 0
fi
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
`

// MCPSnippet returns a ready-to-paste mcp_config.json entry for ws.
func MCPSnippet(ws string) string {
	absWS, err := filepath.Abs(ws)
	if err != nil {
		absWS = ws
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"rewit": map[string]any{
				"command": "rewit",
				"args":    []string{"mcp", "-C", absWS},
			},
		},
	}
	data, _ := json.MarshalIndent(cfg, "", "  ")
	return string(data)
}

// Init sets up .rewit, git exclude, git hooks, and .agents/hooks.json idempotently.
func Init(opts InitOptions) (InitReport, error) {
	if strings.TrimSpace(opts.Workspace) == "" {
		opts.Workspace = "."
	}
	absWS, err := filepath.Abs(opts.Workspace)
	if err != nil {
		return InitReport{}, fmt.Errorf("setup: resolve workspace: %w", err)
	}
	info, err := os.Stat(absWS)
	if err != nil || !info.IsDir() {
		return InitReport{}, fmt.Errorf("setup: workspace %q is not a directory", absWS)
	}

	snapStore, err := snapshot.NewStore(absWS)
	if err != nil {
		return InitReport{}, err
	}
	dagStore, err := dag.NewFileStore(absWS)
	if err != nil {
		return InitReport{}, err
	}

	rep := InitReport{
		Workspace:  absWS,
		StoreDir:   filepath.Join(absWS, snapshot.DefaultStoreDir),
		MCPSnippet: MCPSnippet(absWS),
	}

	// Ensure baseline checkpoint exists if timeline is empty.
	if _, ok := dagStore.Head(); !ok {
		snapInfo, err := snapStore.Create("", snapshot.Options{})
		if err != nil {
			return InitReport{}, fmt.Errorf("setup: baseline snapshot: %w", err)
		}
		node, err := dagStore.AppendNode(dag.StepNode{
			SnapshotID: snapInfo.ID,
			GitRef:     snapInfo.GitRef,
			Note:       "checkpoint",
		})
		if err != nil {
			return InitReport{}, fmt.Errorf("setup: baseline checkpoint: %w", err)
		}
		rep.BaselineStepID = node.ID
	}

	// Add .rewit/ to .git/info/exclude if inside a git repo.
	gitDir := filepath.Join(absWS, ".git")
	if st, err := os.Stat(gitDir); err == nil && st.IsDir() {
		added, err := ensureGitExclude(gitDir, ".rewit/")
		if err != nil {
			return InitReport{}, err
		}
		rep.GitExcludeAdded = added

		if opts.GitHooks {
			hooksDir := filepath.Join(gitDir, "hooks")
			if err := os.MkdirAll(hooksDir, 0o755); err != nil {
				return InitReport{}, fmt.Errorf("setup: mkdir git hooks: %w", err)
			}
			for name, body := range map[string]string{
				"post-commit":        postCommitScript,
				"prepare-commit-msg": prepareCommitMsgScript,
			} {
				dst := filepath.Join(hooksDir, name)
				installed, err := installShellHook(dst, body, opts.Force)
				if err != nil {
					return InitReport{}, err
				}
				if installed {
					rep.InstalledHooks = append(rep.InstalledHooks, dst)
				} else {
					rep.SkippedHooks = append(rep.SkippedHooks, dst)
				}
			}
		}
	}

	if opts.AgentHooks {
		hooksPath := filepath.Join(absWS, ".agents", "hooks.json")
		installed, err := installAgentHooks(hooksPath, opts.Force)
		if err != nil {
			return InitReport{}, err
		}
		if installed {
			rep.InstalledHooks = append(rep.InstalledHooks, hooksPath)
		} else {
			rep.SkippedHooks = append(rep.SkippedHooks, hooksPath)
		}
	}

	return rep, nil
}

func ensureGitExclude(gitDir, pattern string) (bool, error) {
	excludePath := filepath.Join(gitDir, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return false, fmt.Errorf("setup: mkdir git info: %w", err)
	}
	existing, err := os.ReadFile(excludePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("setup: read git exclude: %w", err)
	}
	for _, line := range strings.Split(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == pattern || trimmed == ".rewit" {
			return false, nil
		}
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(pattern + "\n")
	if err := os.WriteFile(excludePath, []byte(b.String()), 0o644); err != nil {
		return false, fmt.Errorf("setup: write git exclude: %w", err)
	}
	return true, nil
}

func installShellHook(dst, script string, force bool) (bool, error) {
	existing, err := os.ReadFile(dst)
	if err == nil {
		if !force && strings.Contains(string(existing), "rewit") {
			return false, nil
		}
		if !force {
			// Append rewit invocation to existing non-rewit hook safely.
			trimmed := strings.TrimRight(string(existing), "\n")
			body := strings.TrimPrefix(script, "#!/usr/bin/env bash\n")
			merged := trimmed + "\n\n" + body
			if err := os.WriteFile(dst, []byte(merged), 0o755); err != nil {
				return false, fmt.Errorf("setup: update hook %s: %w", dst, err)
			}
			return true, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("setup: read hook %s: %w", dst, err)
	}
	if err := os.WriteFile(dst, []byte(script), 0o755); err != nil {
		return false, fmt.Errorf("setup: write hook %s: %w", dst, err)
	}
	return true, nil
}

func installAgentHooks(hooksPath string, force bool) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		return false, fmt.Errorf("setup: mkdir .agents: %w", err)
	}

	root := make(map[string]any)
	existing, err := os.ReadFile(hooksPath)
	if err == nil && len(strings.TrimSpace(string(existing))) > 0 {
		if err := json.Unmarshal(existing, &root); err != nil {
			return false, fmt.Errorf("setup: parse existing %s: %w", hooksPath, err)
		}
		if _, exists := root["rewit-timeline"]; exists && !force {
			return false, nil
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("setup: read %s: %w", hooksPath, err)
	}

	root["rewit-timeline"] = map[string]any{
		"SessionStart": []map[string]any{
			{
				"type":    "command",
				"command": "rewit hook -inject-context",
				"timeout": 10,
			},
		},
		"PostToolUse": []map[string]any{
			{
				"matcher": "edit_file|write_file|run_command|call_mcp_tool|term_.*|vtx_.*",
				"hooks": []map[string]any{
					{
						"type":    "command",
						"command": "rewit hook -inject-context",
						"timeout": 10,
					},
				},
			},
		},
	}

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, fmt.Errorf("setup: encode %s: %w", hooksPath, err)
	}
	if err := os.WriteFile(hooksPath, append(data, '\n'), 0o644); err != nil {
		return false, fmt.Errorf("setup: write %s: %w", hooksPath, err)
	}
	return true, nil
}

// Doctor runs readiness checks on workspace and host toolchain.
func Doctor(ws string) (DoctorReport, error) {
	if strings.TrimSpace(ws) == "" {
		ws = "."
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return DoctorReport{}, fmt.Errorf("setup: resolve workspace: %w", err)
	}

	rep := DoctorReport{
		Workspace:  absWS,
		OK:         true,
		MCPSnippet: MCPSnippet(absWS),
	}
	add := func(c CheckResult) {
		if c.Status == StatusFail {
			rep.OK = false
		}
		rep.Checks = append(rep.Checks, c)
	}

	// 1. Read-only APFS volume capability check via getattrlist(ATTR_VOL_CAPABILITIES).
	if detail, err := probeClonefile(absWS); err != nil {
		add(CheckResult{
			Name:   "apfs_clonefile",
			Status: StatusFail,
			Detail: err.Error(),
			Hint:   "workspace must be on an APFS volume supporting clonefile(2)",
		})
	} else {
		add(CheckResult{
			Name:   "apfs_clonefile",
			Status: StatusOK,
			Detail: detail,
		})
	}

	// 2. rewit binary in PATH.
	if p, err := exec.LookPath("rewit"); err != nil {
		add(CheckResult{
			Name:   "rewit_in_path",
			Status: StatusWarn,
			Detail: "rewit not found in PATH",
			Hint:   "run `just install` to install into ~/.local/bin/rewit",
		})
	} else {
		add(CheckResult{
			Name:   "rewit_in_path",
			Status: StatusOK,
			Detail: p,
		})
	}

	// 2b. librewit_trace.dylib causal interposer sidecar.
	if p, err := causal.FindTraceLib(""); err != nil {
		add(CheckResult{
			Name:   "causal_trace_lib",
			Status: StatusWarn,
			Detail: "librewit_trace.dylib not found (optional for `rewit try -causal`)",
			Hint:   "run `just install` in rewit repo to build ~/.local/libexec/rewit/librewit_trace.dylib",
		})
	} else {
		add(CheckResult{
			Name:   "causal_trace_lib",
			Status: StatusOK,
			Detail: p,
		})
	}

	// 3. .rewit store status.
	storeDir := filepath.Join(absWS, snapshot.DefaultStoreDir)
	if st, err := os.Stat(storeDir); err == nil && st.IsDir() {
		dagStore, _ := dag.NewFileStore(absWS)
		snapStore, _ := snapshot.NewStore(absWS)
		truthStore, _ := truth.NewFileStore(absWS)
		var snapCount, lessonsCount int
		var branch string
		if snapStore != nil {
			if snaps, err := snapStore.List(); err == nil {
				snapCount = len(snaps)
			}
		}
		if dagStore != nil {
			branch = dagStore.Status().ActiveBranch
		}
		if truthStore != nil {
			lessonsCount = len(truthStore.PinnedClaims())
		}
		add(CheckResult{
			Name:   "rewit_store",
			Status: StatusOK,
			Detail: fmt.Sprintf("branch=%s snapshots=%d pinned_lessons=%d", branch, snapCount, lessonsCount),
		})
	} else {
		add(CheckResult{
			Name:   "rewit_store",
			Status: StatusWarn,
			Detail: ".rewit not initialized yet",
			Hint:   "run `rewit init -C " + absWS + "`",
		})
	}

	// 4. Git hooks check.
	gitDir := filepath.Join(absWS, ".git")
	if st, err := os.Stat(gitDir); err == nil && st.IsDir() {
		postOK := fileContains(filepath.Join(gitDir, "hooks", "post-commit"), "rewit")
		prepOK := fileContains(filepath.Join(gitDir, "hooks", "prepare-commit-msg"), "rewit")
		if postOK && prepOK {
			add(CheckResult{
				Name:   "git_hooks",
				Status: StatusOK,
				Detail: "post-commit and prepare-commit-msg installed",
			})
		} else {
			add(CheckResult{
				Name:   "git_hooks",
				Status: StatusWarn,
				Detail: fmt.Sprintf("post-commit=%v prepare-commit-msg=%v", postOK, prepOK),
				Hint:   "run `rewit init -C " + absWS + "` to install git hooks",
			})
		}
	}

	// 5. Agent hooks check.
	agentHooks := filepath.Join(absWS, ".agents", "hooks.json")
	if fileContains(agentHooks, "rewit") {
		add(CheckResult{
			Name:   "agent_hooks",
			Status: StatusOK,
			Detail: agentHooks,
		})
	} else {
		add(CheckResult{
			Name:   "agent_hooks",
			Status: StatusWarn,
			Detail: "rewit-timeline not configured in .agents/hooks.json",
			Hint:   "run `rewit init -C " + absWS + "` to configure .agents/hooks.json",
		})
	}

	// 6. Optional companion tools.
	var foundTools, missingTools []string
	for _, tool := range []string{"difft", "ast-grep", "jaq"} {
		if _, err := exec.LookPath(tool); err == nil {
			foundTools = append(foundTools, tool)
		} else {
			missingTools = append(missingTools, tool)
		}
	}
	if len(missingTools) == 0 {
		add(CheckResult{
			Name:   "companion_tools",
			Status: StatusOK,
			Detail: strings.Join(foundTools, ", "),
		})
	} else {
		add(CheckResult{
			Name:   "companion_tools",
			Status: StatusWarn,
			Detail: fmt.Sprintf("found=[%s] missing=[%s]", strings.Join(foundTools, ","), strings.Join(missingTools, ",")),
			Hint:   "optional tools enhance structural diff and AST handoff",
		})
	}

	// 7. agy-pcp telemetry log.
	telPath := telemetry.DefaultLogPath()
	if telPath != "" {
		if st, err := os.Stat(telPath); err == nil && !st.IsDir() {
			add(CheckResult{
				Name:   "agy_pcp_telemetry",
				Status: StatusOK,
				Detail: fmt.Sprintf("%s (%d bytes)", telPath, st.Size()),
			})
		} else {
			add(CheckResult{
				Name:   "agy_pcp_telemetry",
				Status: StatusWarn,
				Detail: "telemetry log not found at " + telPath,
				Hint:   "optional: enables `rewit trace` token/cache attribution",
			})
		}
	}

	return rep, nil
}

func probeClonefile(ws string) (string, error) {
	caps, err := xnu.QueryVolumeCaps(ws)
	if err != nil {
		return "", fmt.Errorf("query volume capabilities: %w", err)
	}
	if !caps.Clone {
		return "", fmt.Errorf("volume %s (%s) does not support VOL_CAP_INT_CLONE", caps.MountPoint, caps.FSType)
	}
	return fmt.Sprintf("%s (%s): clone=%v rename_swap=%v rename_excl=%v decmpfs=%v",
		caps.FSType, caps.MountPoint, caps.Clone, caps.RenameSwap, caps.RenameExcl, caps.DecmpfsCompression), nil
}

func fileContains(path, substr string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), substr)
}

// FormatDoctorText renders a concise human-readable doctor report.
func FormatDoctorText(rep DoctorReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "rewit doctor (%s)\n", rep.Workspace)
	for _, c := range rep.Checks {
		tag := "[OK]  "
		switch c.Status {
		case StatusWarn:
			tag = "[WARN]"
		case StatusFail:
			tag = "[FAIL]"
		}
		fmt.Fprintf(&b, "  %s %-18s %s\n", tag, c.Name, c.Detail)
		if c.Hint != "" {
			fmt.Fprintf(&b, "         hint: %s\n", c.Hint)
		}
	}
	return b.String()
}
