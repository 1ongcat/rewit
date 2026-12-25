//go:build darwin

package matrix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"rewit/internal/xnu"
)

// SandboxOptions configures macOS XNU native sandboxing (Seatbelt + PGID isolation)
// for zero-Docker Harbor-style counterfactual execution.
type SandboxOptions struct {
	EnableSeatbelt bool          `json:"enable_seatbelt,omitempty"`
	DenyNetwork    bool          `json:"deny_network,omitempty"`
	Timeout        time.Duration `json:"timeout,omitempty"`
}

// BuildSeatbeltProfile constructs a minimal macOS Seatbelt (.sb) profile that
// confines writes to workDir (and /tmp, /dev/null) and optionally blocks outbound network.
func BuildSeatbeltProfile(workDir string, denyNetwork bool) (string, error) {
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absDir); err == nil {
		absDir = resolved
	}
	escaped := strings.ReplaceAll(absDir, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	b.WriteString("(deny file-write*)\n")
	fmt.Fprintf(&b, "(allow file-write* (subpath %q) (subpath \"/tmp\") (subpath \"/private/tmp\") (literal \"/dev/null\") (literal \"/dev/tty\"))\n", escaped)
	if denyNetwork {
		b.WriteString("(deny network-outbound)\n")
	}
	return b.String(), nil
}

// ExecSandboxed runs command in workDir inside an isolated process group (Setpgid),
// optionally wrapped with macOS Seatbelt (sandbox-exec -p), kills the entire process
// group on timeout/cancellation, and returns resource usage telemetry.
func ExecSandboxed(ctx context.Context, workDir, command string, sb SandboxOptions) (string, int, *xnu.ProcRusage, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if sb.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, sb.Timeout)
		defer cancel()
	}

	var cmd *exec.Cmd
	if sb.EnableSeatbelt {
		profile, err := BuildSeatbeltProfile(workDir, sb.DenyNetwork)
		if err != nil {
			return "", -1, nil, err
		}
		cmd = exec.Command("sandbox-exec", "-p", profile, "zsh", "-c", command)
	} else {
		cmd = exec.Command("zsh", "-c", command)
	}
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	if err := cmd.Start(); err != nil {
		return "", -1, nil, fmt.Errorf("matrix: start command: %w", err)
	}

	pgid := cmd.Process.Pid
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		// Terminate the entire process group so no orphan descendants survive.
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		waitErr = <-waitCh
		if waitErr == nil {
			waitErr = runCtx.Err()
		}
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	var ru *xnu.ProcRusage
	if cmd.ProcessState != nil {
		if sysRU, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && sysRU != nil {
			ru = &xnu.ProcRusage{
				UserTimeNs:    uint64(sysRU.Utime.Nano()),
				SystemTimeNs:  uint64(sysRU.Stime.Nano()),
				PhysFootprint: uint64(sysRU.Maxrss), // On Darwin, ru_maxrss is in bytes.
			}
		}
	}
	return buf.String(), exitCode, ru, waitErr
}

// ComputeReward returns a Harbor-compatible deterministic binary reward (1.0 on exit 0, else 0.0).
func ComputeReward(exitCode int, errMsg string) float64 {
	if exitCode == 0 && errMsg == "" {
		return 1.0
	}
	return 0.0
}

// SeatbeltAvailable reports whether /usr/bin/sandbox-exec exists on this host.
func SeatbeltAvailable() bool {
	_, err := os.Stat("/usr/bin/sandbox-exec")
	return err == nil
}
