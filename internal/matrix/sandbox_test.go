//go:build darwin

package matrix

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExecSandboxed_SeatbeltWriteBoundaryAndRusage(t *testing.T) {
	if !SeatbeltAvailable() {
		t.Skip("sandbox-exec unavailable")
	}
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "escape.txt")

	// Writing inside workDir must succeed and report Rusage.
	_, code, ru, err := ExecSandboxed(context.Background(), workDir, "echo ok > inside.txt", SandboxOptions{
		EnableSeatbelt: true,
		DenyNetwork:    true,
	})
	if err != nil || code != 0 {
		t.Fatalf("expected inside write to succeed: code=%d err=%v", code, err)
	}
	if ru == nil {
		t.Fatalf("expected non-nil ProcRusage telemetry")
	}
	if ru.LifetimeMaxPhysFootprint == 0 && ru.PhysFootprint == 0 {
		t.Fatalf("expected non-zero memory footprint in ProcRusage, got %+v", ru)
	}
	if _, err := os.Stat(filepath.Join(workDir, "inside.txt")); err != nil {
		t.Fatalf("inside.txt not created: %v", err)
	}

	// Writing outside workDir must be blocked by Seatbelt.
	_, code2, _, err2 := ExecSandboxed(context.Background(), workDir, "echo escape > "+outsideFile, SandboxOptions{
		EnableSeatbelt: true,
		DenyNetwork:    true,
	})
	if err2 == nil && code2 == 0 {
		t.Fatalf("expected outside write to be denied by Seatbelt")
	}
	if _, err := os.Stat(outsideFile); err == nil {
		t.Fatalf("Seatbelt failed to block write to %s", outsideFile)
	}
}

func TestExecSandboxed_PGIDTimeoutKillsChildren(t *testing.T) {
	workDir := t.TempDir()
	start := time.Now()
	_, code, _, err := ExecSandboxed(context.Background(), workDir, "sleep 10 & sleep 10", SandboxOptions{
		Timeout: 80 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil && code == 0 {
		t.Fatalf("expected timeout failure")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("PGID timeout took too long (%v), child may have leaked", elapsed)
	}
}
