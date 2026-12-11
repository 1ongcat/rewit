package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitAndDoctor(t *testing.T) {
	ws := t.TempDir()
	// Simulate a git repository.
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-existing non-rewit post-commit hook should be preserved and appended to.
	postHook := filepath.Join(ws, ".git", "hooks", "post-commit")
	if err := os.WriteFile(postHook, []byte("#!/usr/bin/env bash\necho custom-hook\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	rep, err := Init(InitOptions{
		Workspace:  ws,
		GitHooks:   true,
		AgentHooks: true,
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if rep.BaselineStepID == "" {
		t.Fatal("expected baseline step ID on fresh workspace")
	}
	if !rep.GitExcludeAdded {
		t.Fatal("expected .rewit/ to be added to .git/info/exclude")
	}
	if len(rep.InstalledHooks) != 3 {
		t.Fatalf("expected 3 installed hooks (post-commit, prepare-commit-msg, .agents/hooks.json), got %v", rep.InstalledHooks)
	}

	// Verify existing custom hook content was preserved.
	postData, err := os.ReadFile(postHook)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(postData), "echo custom-hook") || !strings.Contains(string(postData), "rewit checkpoint") {
		t.Fatalf("unexpected merged post-commit hook:\n%s", string(postData))
	}

	// Second Init call should be idempotent (skip all already-installed hooks).
	rep2, err := Init(InitOptions{
		Workspace:  ws,
		GitHooks:   true,
		AgentHooks: true,
	})
	if err != nil {
		t.Fatalf("second Init failed: %v", err)
	}
	if len(rep2.InstalledHooks) != 0 || len(rep2.SkippedHooks) != 3 {
		t.Fatalf("expected idempotent second Init, got installed=%v skipped=%v", rep2.InstalledHooks, rep2.SkippedHooks)
	}

	// Doctor should pass overall and report OK for clonefile, store, git_hooks, agent_hooks.
	doc, err := Doctor(ws)
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	if !doc.OK {
		t.Fatalf("expected Doctor OK=true, got %+v", doc)
	}
	checkMap := make(map[string]CheckStatus)
	for _, c := range doc.Checks {
		checkMap[c.Name] = c.Status
	}
	for _, name := range []string{"apfs_clonefile", "rewit_store", "git_hooks", "agent_hooks"} {
		if checkMap[name] != StatusOK {
			t.Fatalf("expected check %s to be ok, got %s (all: %+v)", name, checkMap[name], doc.Checks)
		}
	}
	txt := FormatDoctorText(doc)
	if !strings.Contains(txt, "[OK]") || !strings.Contains(txt, "apfs_clonefile") {
		t.Fatalf("unexpected doctor text:\n%s", txt)
	}
}
