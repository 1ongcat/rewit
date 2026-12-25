package replay

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHashCacheKey_OrderAndCascadingInvalidation(t *testing.T) {
	base := CacheKeySpec{
		PipelineName:        "rewit-ci",
		ToolName:            "shell",
		OrderedCommands:     []string{"go", "test"},
		OrderedArgs:         []string{"-v", "./..."},
		EnvSubset:           map[string]string{"GOOS": "darwin", "GOARCH": "arm64"},
		InputArtifactIDs:    []string{"snap_001"},
		OutputArtifactNames: []string{"coverage.out"},
	}
	h1 := HashCacheKey(base)

	// Reordering args MUST change the cache key.
	reordered := base
	reordered.OrderedArgs = []string{"./...", "-v"}
	if h2 := HashCacheKey(reordered); h2 == h1 {
		t.Fatalf("expected different cache key when arg order changes")
	}

	// Upstream artifact ID change MUST cascade-invalidate downstream key.
	upstreamChanged := base
	upstreamChanged.InputArtifactIDs = []string{"snap_002"}
	if h3 := HashCacheKey(upstreamChanged); h3 == h1 {
		t.Fatalf("expected cascading cache miss when upstream artifact ID changes")
	}

	// Pipeline isolation: different pipeline name MUST NOT share cache pool.
	otherPipe := base
	otherPipe.PipelineName = "other-pipe"
	if h4 := HashCacheKey(otherPipe); h4 == h1 {
		t.Fatalf("expected different cache key for different pipeline name")
	}
}

func TestDirArtifactDigest_DetectsMutation(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "main.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d1, err := DirArtifactDigest(dir)
	if err != nil {
		t.Fatalf("DirArtifactDigest: %v", err)
	}
	if err := os.WriteFile(f, []byte("package main\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d2, err := DirArtifactDigest(dir)
	if err != nil {
		t.Fatalf("DirArtifactDigest after write: %v", err)
	}
	if d1 == d2 {
		t.Fatalf("expected digest change after file edit: %s", d1)
	}
}

func TestWrapWithSimulation_FaultAndLatency(t *testing.T) {
	baseExec := func(_ context.Context, _, _ string, _ map[string]string) (string, int, error) {
		return "live-ok", 0, nil
	}
	simExec := WrapWithSimulation(baseExec, []FaultInjection{
		{
			ToolName:       "http_fetch",
			InjectLatency:  15 * time.Millisecond,
			InjectError:    "HTTP 503 Service Unavailable",
			InjectExitCode: 53,
		},
	})

	start := time.Now()
	out, code, err := simExec(context.Background(), "http_fetch", "https://example.com", nil)
	if time.Since(start) < 10*time.Millisecond {
		t.Fatalf("expected injected latency >= 10ms")
	}
	if err == nil || code != 53 || !strings.Contains(out, "503") {
		t.Fatalf("unexpected fault injection result: out=%q code=%d err=%v", out, code, err)
	}

	// Non-matching tool passes through to live executor.
	out2, code2, err2 := simExec(context.Background(), "other_tool", "hi", nil)
	if err2 != nil || code2 != 0 || out2 != "live-ok" {
		t.Fatalf("expected passthrough for non-matching tool: out=%q code=%d err=%v", out2, code2, err2)
	}
}
