package replay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRunner_RecordReloadAndStubReplay(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("NewFileStore failed: %v", err)
	}

	calls := 0
	liveExec := func(_ context.Context, toolName, input string, env map[string]string) (string, int, error) {
		calls++
		return fmt.Sprintf("%s:%s:call-%d:env=%s", toolName, input, calls, env["FOO"]), 0, nil
	}

	recRunner := NewRunner(store, ModeRecord, liveExec)
	ctx := context.Background()

	r1, err := recRunner.Run(ctx, "s1", "shell", "echo hi", map[string]string{"FOO": "bar"})
	if err != nil {
		t.Fatalf("Run s1 failed: %v", err)
	}
	if r1.Stubbed || r1.Output != "shell:echo hi:call-1:env=bar" {
		t.Fatalf("unexpected r1: %+v", r1)
	}

	// Second call with identical input in same step to test sequential stubbing.
	r2, err := recRunner.Run(ctx, "s1", "shell", "echo hi", nil)
	if err != nil {
		t.Fatalf("Run s1 second call failed: %v", err)
	}
	if r2.Output != "shell:echo hi:call-2:env=" {
		t.Fatalf("unexpected r2: %+v", r2)
	}

	// Reload from disk and run in ModeStub; live executor must NOT be called.
	reloaded, err := NewFileStore(ws)
	if err != nil {
		t.Fatalf("reload NewFileStore failed: %v", err)
	}
	stubCalls := 0
	stubRunner := NewRunner(reloaded, ModeStub, func(_ context.Context, _, _ string, _ map[string]string) (string, int, error) {
		stubCalls++
		return "should-not-run", 0, nil
	})

	s1, err := stubRunner.Run(ctx, "s1", "shell", "echo hi", nil)
	if err != nil {
		t.Fatalf("stub Run 1 failed: %v", err)
	}
	if !s1.Stubbed || s1.Output != r1.Output {
		t.Fatalf("unexpected stub 1: %+v", s1)
	}

	s2, err := stubRunner.Run(ctx, "s1", "shell", "echo hi", nil)
	if err != nil {
		t.Fatalf("stub Run 2 failed: %v", err)
	}
	if !s2.Stubbed || s2.Output != r2.Output {
		t.Fatalf("unexpected stub 2: %+v", s2)
	}

	if stubCalls != 0 {
		t.Fatalf("expected 0 live calls in ModeStub, got %d", stubCalls)
	}

	// Unrecorded call in ModeStub returns ErrStubMiss.
	if _, err := stubRunner.Run(ctx, "s1", "shell", "unrecorded", nil); !errors.Is(err, ErrStubMiss) {
		t.Fatalf("expected ErrStubMiss, got: %v", err)
	}

	// Counterfactual live step override: s2 runs live even in ModeStub.
	stubRunner.SetLiveStep("s2", true)
	cf, err := stubRunner.Run(ctx, "s2", "shell", "do(X=x')", nil)
	if err != nil {
		t.Fatalf("counterfactual live run failed: %v", err)
	}
	if cf.Stubbed || cf.Output != "should-not-run" || stubCalls != 1 {
		t.Fatalf("expected counterfactual step s2 to run live once, got cf=%+v stubCalls=%d", cf, stubCalls)
	}
}

func TestExecCommand_CapturesOutputAndExitCode(t *testing.T) {
	ws := t.TempDir()
	store, err := NewFileStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(store, ModeRecord, ExecCommand(ws))
	ctx := context.Background()

	okRec, err := runner.Run(ctx, "s1", "zsh", "echo hello-rewit", nil)
	if err != nil {
		t.Fatalf("ExecCommand echo failed: %v", err)
	}
	if okRec.ExitCode != 0 || strings.TrimSpace(okRec.Output) != "hello-rewit" {
		t.Fatalf("unexpected okRec: %+v", okRec)
	}

	failRec, err := runner.Run(ctx, "s1", "zsh", "echo oops >&2; exit 42", nil)
	if err == nil {
		t.Fatal("expected non-nil error for exit 42")
	}
	if failRec.ExitCode != 42 || strings.TrimSpace(failRec.Output) != "oops" {
		t.Fatalf("unexpected failRec: %+v", failRec)
	}

	if entries := store.ListByStep("s1"); len(entries) != 2 {
		t.Fatalf("expected 2 recorded entries for s1, got %d", len(entries))
	}
}
