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

	"golang.org/x/sys/unix"

	"rewit/internal/causal"
	"rewit/internal/xnu"
)

// SandboxOptions configures macOS XNU native sandboxing (Seatbelt + PGID isolation)
// for zero-Docker Harbor-style counterfactual execution.
type SandboxOptions struct {
	EnableSeatbelt bool          `json:"enable_seatbelt,omitempty"`
	DenyNetwork    bool          `json:"deny_network,omitempty"`
	Timeout        time.Duration `json:"timeout,omitempty"`
	CausalTrace    bool          `json:"causal_trace,omitempty"`
	TraceLibPath   string        `json:"trace_lib_path,omitempty"`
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
	out, code, ru, _, err := ExecSandboxedWithCausality(ctx, workDir, command, sb)
	return out, code, ru, err
}

// ExecSandboxedWithCausality is like ExecSandboxed and additionally captures
// runtime causality via librewit_trace.dylib when sb.CausalTrace is enabled.
func ExecSandboxedWithCausality(ctx context.Context, workDir, command string, sb SandboxOptions) (string, int, *xnu.ProcRusage, *causal.RuntimeCausality, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if sb.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, sb.Timeout)
		defer cancel()
	}

	var traceFile string
	execCmd := command
	if sb.CausalTrace {
		traceLib, err := causal.FindTraceLib(sb.TraceLibPath)
		if err != nil {
			return "", -1, nil, nil, err
		}
		tf, err := os.CreateTemp("", "rewit-causal-*.jsonl")
		if err != nil {
			return "", -1, nil, nil, fmt.Errorf("matrix: create causal trace file: %w", err)
		}
		traceFile = tf.Name()
		_ = tf.Close()
		defer func() { _ = os.Remove(traceFile) }()

		// WHY: /bin/zsh is SIP-protected so dyld strips DYLD_INSERT_LIBRARIES
		// when exec'ing zsh itself. Exporting it inside zsh passes the env vars
		// intact to all non-SIP child binaries (cargo, go, bun, handmade tools).
		execCmd = fmt.Sprintf("export DYLD_INSERT_LIBRARIES=%s REWIT_TRACE_OUT=%s; %s",
			shellQuote(traceLib), shellQuote(traceFile), command)
	}

	var cmd *exec.Cmd
	if sb.EnableSeatbelt {
		profile, err := BuildSeatbeltProfile(workDir, sb.DenyNetwork)
		if err != nil {
			return "", -1, nil, nil, err
		}
		cmd = exec.Command("sandbox-exec", "-p", profile, "zsh", "-c", execCmd)
	} else {
		cmd = exec.Command("zsh", "-c", execCmd)
	}
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	if err := cmd.Start(); err != nil {
		return "", -1, nil, nil, fmt.Errorf("matrix: start command: %w", err)
	}

	pid := cmd.Process.Pid
	pgid := pid
	sampledRU, timedOut := waitForExitAndSampleRusage(runCtx, pid, pgid)
	waitErr := cmd.Wait()
	if timedOut && waitErr == nil {
		waitErr = runCtx.Err()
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

	ru := mergeProcRusage(sampledRU, cmd.ProcessState)

	var rc *causal.RuntimeCausality
	if traceFile != "" {
		if parsed, perr := causal.ParseTraceFile(traceFile, workDir); perr == nil {
			rc = parsed
		}
	}
	return buf.String(), exitCode, ru, rc, waitErr
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// waitForExitAndSampleRusage uses XNU kqueue(EVFILT_PROC, NOTE_EXIT) to detect
// child exit while the process is still an unreaped zombie, sampling hardware
// telemetry via proc_pid_rusage(rusage_info_v4) before cmd.Wait() reaps it.
// On context cancellation/timeout, it kills the entire process group (-pgid).
func waitForExitAndSampleRusage(ctx context.Context, pid, pgid int) (*xnu.ProcRusage, bool) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, false
	}
	defer func() { _ = unix.Close(kq) }()

	const wakeIdent uint64 = 1
	reg := []unix.Kevent_t{
		{
			Ident:  wakeIdent,
			Filter: unix.EVFILT_USER,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
		},
		{
			Ident:  uint64(pid),
			Filter: unix.EVFILT_PROC,
			Flags:  unix.EV_ADD | unix.EV_ONESHOT,
			Fflags: unix.NOTE_EXIT,
		},
	}
	if _, err := unix.Kevent(kq, reg, nil, nil); err != nil {
		// If the child already exited into zombie state before EVFILT_PROC
		// attached, ESRCH is returned; sample rusage_info_v4 immediately.
		if errors.Is(err, unix.ESRCH) {
			if ru, rerr := xnu.GetProcRusage(pid); rerr == nil {
				return &ru, false
			}
		}
		return nil, false
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			trig := []unix.Kevent_t{{
				Ident:  wakeIdent,
				Filter: unix.EVFILT_USER,
				Fflags: unix.NOTE_TRIGGER,
			}}
			_, _ = unix.Kevent(kq, trig, nil, nil)
		case <-done:
		}
	}()

	events := make([]unix.Kevent_t, 4)
	timedOut := false
	for {
		n, err := unix.Kevent(kq, nil, events, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			break
		}
		exited := false
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.Filter == unix.EVFILT_PROC && int(ev.Ident) == pid {
				exited = true
			}
			if ev.Filter == unix.EVFILT_USER && ev.Ident == wakeIdent {
				timedOut = true
			}
		}
		if exited {
			break
		}
		if timedOut {
			// Terminate the entire process group so no orphan descendants survive.
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			// Wait briefly for the leader to enter zombie state so rusage can be read.
			ts := unix.NsecToTimespec(int64(200 * time.Millisecond))
			_, _ = unix.Kevent(kq, nil, events, &ts)
			break
		}
	}

	if ru, err := xnu.GetProcRusage(pid); err == nil {
		return &ru, timedOut
	}
	return nil, timedOut
}

func mergeProcRusage(sampled *xnu.ProcRusage, ps *os.ProcessState) *xnu.ProcRusage {
	var sysRU *syscall.Rusage
	if ps != nil {
		if r, ok := ps.SysUsage().(*syscall.Rusage); ok {
			sysRU = r
		}
	}
	if sampled == nil {
		if sysRU == nil {
			return nil
		}
		return &xnu.ProcRusage{
			UserTimeNs:               uint64(sysRU.Utime.Nano()),
			SystemTimeNs:             uint64(sysRU.Stime.Nano()),
			PhysFootprint:            uint64(sysRU.Maxrss), // On Darwin, ru_maxrss is in bytes.
			LifetimeMaxPhysFootprint: uint64(sysRU.Maxrss),
		}
	}
	// After exit(), a zombie's current PhysFootprint may drop to 0 while
	// LifetimeMaxPhysFootprint retains the true peak; backfill if needed.
	if sampled.PhysFootprint == 0 {
		if sampled.LifetimeMaxPhysFootprint > 0 {
			sampled.PhysFootprint = sampled.LifetimeMaxPhysFootprint
		} else if sysRU != nil && sysRU.Maxrss > 0 {
			sampled.PhysFootprint = uint64(sysRU.Maxrss)
		}
	}
	if sampled.LifetimeMaxPhysFootprint == 0 && sysRU != nil && sysRU.Maxrss > 0 {
		sampled.LifetimeMaxPhysFootprint = uint64(sysRU.Maxrss)
	}
	if sampled.UserTimeNs == 0 && sysRU != nil {
		sampled.UserTimeNs = uint64(sysRU.Utime.Nano())
	}
	if sampled.SystemTimeNs == 0 && sysRU != nil {
		sampled.SystemTimeNs = uint64(sysRU.Stime.Nano())
	}
	return sampled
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
