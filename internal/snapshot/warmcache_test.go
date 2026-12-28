package snapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloneWarmCaches_DefaultsAndCOWIsolation(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "target", "debug"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "target", "debug", "artifact.rlib"), []byte("hot-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".build", "swift.o"), []byte("swift-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlinked cache dir must be skipped to prevent escaping workspace boundaries.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "node_modules")); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(ws, DefaultStoreDir, "tmp", "warm-test")
	if err := os.MkdirAll(filepath.Join(dst, ".build"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing .build in dst must not be overwritten.
	if err := os.WriteFile(filepath.Join(dst, ".build", "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloned, err := store.CloneWarmCaches(dst, nil)
	if err != nil {
		t.Fatalf("CloneWarmCaches failed: %v", err)
	}
	if len(cloned) != 1 || cloned[0] != "target" {
		t.Fatalf("expected cloned=[target], got %v", cloned)
	}

	// Verify symlinked node_modules was skipped.
	if _, err := os.Lstat(filepath.Join(dst, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("expected symlinked node_modules to be skipped")
	}
	// Verify pre-existing .build was preserved.
	if data, err := os.ReadFile(filepath.Join(dst, ".build", "keep.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("expected pre-existing .build/keep.txt to be preserved, got %q err=%v", data, err)
	}

	// Verify COW isolation: mutating cloned file must not affect WorkspaceRoot.
	clonedArtifact := filepath.Join(dst, "target", "debug", "artifact.rlib")
	if err := os.WriteFile(clonedArtifact, []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}
	origData, err := os.ReadFile(filepath.Join(ws, "target", "debug", "artifact.rlib"))
	if err != nil {
		t.Fatal(err)
	}
	if string(origData) != "hot-v1" {
		t.Fatalf("expected original target artifact to remain hot-v1, got %q", origData)
	}
}

func TestCloneWarmCaches_NestedAndProtectedRejection(t *testing.T) {
	ws := t.TempDir()
	nested := filepath.Join(ws, "tools", "macui", ".build")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "cache.bin"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(ws, DefaultStoreDir, "tmp", "nested-test")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	cloned, err := store.CloneWarmCaches(dst, []string{"tools/macui/.build"})
	if err != nil {
		t.Fatalf("CloneWarmCaches nested failed: %v", err)
	}
	if len(cloned) != 1 || cloned[0] != "tools/macui/.build" {
		t.Fatalf("expected cloned=[tools/macui/.build], got %v", cloned)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "tools", "macui", ".build", "cache.bin")); err != nil || string(data) != "ok" {
		t.Fatalf("expected nested cache.bin=ok, got %q err=%v", data, err)
	}

	for _, bad := range []string{".git", ".rewit", "../escape", "/tmp"} {
		if _, err := store.CloneWarmCaches(dst, []string{bad}); err == nil {
			t.Fatalf("expected error for protected/invalid warm cache path %q, got nil", bad)
		} else if !strings.Contains(err.Error(), "snapshot:") {
			t.Fatalf("unexpected error format for %q: %v", bad, err)
		}
	}
}
