package causal

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestParseTraceFile_NormalizesAndHashesWorkspaceReads(t *testing.T) {
	ws := t.TempDir()
	cfgPath := filepath.Join(ws, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("mode = 'fast'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
	lines := fmt.Sprintf(
		"{\"k\":\"f\",\"op\":\"r\",\"p\":%q,\"pid\":1}\n"+
			"{\"k\":\"f\",\"op\":\"r\",\"p\":%q,\"pid\":1}\n"+
			"{\"k\":\"f\",\"op\":\"w\",\"p\":%q,\"pid\":1}\n"+
			"{\"k\":\"e\",\"n\":\"RUSTFLAGS\",\"ok\":true,\"vh\":\"1122334455667788\",\"pid\":1}\n"+
			"{\"k\":\"s\",\"p\":\"/usr/local/bin/rustc\",\"pid\":1}\n"+
			"{\"k\":\"n\",\"a\":\"127.0.0.1:8080\",\"pid\":1}\n",
		cfgPath,
		filepath.Join(ws, ".git", "HEAD"),
		filepath.Join(ws, "out.txt"),
	)
	if err := os.WriteFile(tracePath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	rc, err := ParseTraceFile(tracePath, ws)
	if err != nil {
		t.Fatalf("ParseTraceFile failed: %v", err)
	}
	if rc.EventCount != 6 {
		t.Fatalf("expected EventCount=6, got %d", rc.EventCount)
	}
	if len(rc.FilesRead) != 1 || rc.FilesRead[0].Path != "config.toml" || !rc.FilesRead[0].Workspace || rc.FilesRead[0].SHA256 == "" {
		t.Fatalf("unexpected FilesRead: %+v", rc.FilesRead)
	}
	if len(rc.FilesWritten) != 1 || rc.FilesWritten[0].Path != "out.txt" {
		t.Fatalf("unexpected FilesWritten: %+v", rc.FilesWritten)
	}
	if len(rc.EnvRead) != 1 || rc.EnvRead[0].Name != "RUSTFLAGS" || !rc.EnvRead[0].Present {
		t.Fatalf("unexpected EnvRead: %+v", rc.EnvRead)
	}
	if len(rc.Subprocesses) != 1 || rc.Subprocesses[0] != "/usr/local/bin/rustc" {
		t.Fatalf("unexpected Subprocesses: %+v", rc.Subprocesses)
	}
	if len(rc.NetConnects) != 1 || rc.NetConnects[0] != "127.0.0.1:8080" {
		t.Fatalf("unexpected NetConnects: %+v", rc.NetConnects)
	}
}

func TestCompare_FirstDivergencePriority(t *testing.T) {
	left := &RuntimeCausality{
		EnvRead:   []EnvAccess{{Name: "RUSTFLAGS", Present: true, ValHash: "aaaa1111bbbb2222"}},
		FilesRead: []FileAccess{{Path: "Cargo.toml", Workspace: true, SHA256: "11111111"}},
	}
	right := &RuntimeCausality{
		EnvRead:   []EnvAccess{{Name: "RUSTFLAGS", Present: true, ValHash: "cccc3333dddd4444"}},
		FilesRead: []FileAccess{{Path: "Cargo.toml", Workspace: true, SHA256: "22222222"}},
	}

	cd := Compare(left, right)
	if cd == nil || cd.FirstDivergence == nil {
		t.Fatalf("expected non-nil FirstDivergence")
	}
	if cd.FirstDivergence.Kind != "env" || cd.FirstDivergence.Key != "RUSTFLAGS" {
		t.Fatalf("expected env RUSTFLAGS first divergence, got %+v", cd.FirstDivergence)
	}
	if len(cd.FileReadDiffs) != 1 || cd.FileReadDiffs[0].Key != "Cargo.toml" {
		t.Fatalf("expected Cargo.toml file_read diff, got %+v", cd.FileReadDiffs)
	}
}
