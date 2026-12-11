package snapshot

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCloneWorkspace_ZeroCopyAndIsolated(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "ws")
	dst := filepath.Join(root, "snap_001")

	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, ".rewit"), 0o755); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(src, "sub", "hello.txt")
	if err := os.WriteFile(srcFile, []byte("timeline-0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CloneWorkspace(src, dst, Options{}); err != nil {
		t.Fatalf("CloneWorkspace failed: %v", err)
	}

	// Verify ignored dirs were not copied.
	for _, ignored := range []string{".git", ".rewit"} {
		if _, err := os.Stat(filepath.Join(dst, ignored)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be skipped in snapshot", ignored)
		}
	}

	// Mutate the cloned file and ensure source stays untouched (COW isolation).
	dstFile := filepath.Join(dst, "sub", "hello.txt")
	if err := os.WriteFile(dstFile, []byte("timeline-1"), 0o644); err != nil {
		t.Fatal(err)
	}

	gotSrc, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotSrc) != "timeline-0" {
		t.Fatalf("source mutated after clone write: got %q, want %q", gotSrc, "timeline-0")
	}
}

func TestCloneWorkspace_CustomIgnoreSymlinkAndExistingDst(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "ws")
	dst := filepath.Join(root, "snap_001")

	if err := os.MkdirAll(filepath.Join(src, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "node_modules", "pkg.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "target.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}

	opts := Options{Ignore: map[string]bool{"node_modules": true}}
	if err := CloneWorkspace(src, dst, opts); err != nil {
		t.Fatalf("CloneWorkspace failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dst, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("expected custom ignored dir node_modules to be skipped")
	}

	info, err := os.Lstat(filepath.Join(dst, "link.txt"))
	if err != nil {
		t.Fatalf("lstat cloned symlink: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected link.txt to remain a symlink")
	}

	if err := CloneWorkspace(src, dst, opts); err == nil {
		t.Fatalf("expected error when destination already exists")
	}
}

func TestRestoreWorkspace_PreservesIgnoredAndRewinds(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	snap := filepath.Join(ws, ".rewit", "snapshots", "snap_001")

	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".rewit", "snapshots"), 0o755); err != nil {
		t.Fatal(err)
	}

	mainFile := filepath.Join(ws, "src", "main.go")
	gitHead := filepath.Join(ws, ".git", "HEAD")
	if err := os.WriteFile(mainFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitHead, []byte("ref: refs/heads/main"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CloneWorkspace(ws, snap, Options{}); err != nil {
		t.Fatalf("CloneWorkspace failed: %v", err)
	}

	// Mutate workspace: edit existing file, add extra file, mutate .git/HEAD.
	if err := os.WriteFile(mainFile, []byte("v2-broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	extraFile := filepath.Join(ws, "extra.txt")
	if err := os.WriteFile(extraFile, []byte("should-disappear"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitHead, []byte("ref: refs/heads/feat"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RestoreWorkspace(snap, ws, Options{}); err != nil {
		t.Fatalf("RestoreWorkspace failed: %v", err)
	}

	gotMain, err := os.ReadFile(mainFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotMain) != "v1" {
		t.Fatalf("main.go after restore: got %q, want %q", gotMain, "v1")
	}

	if _, err := os.Stat(extraFile); !os.IsNotExist(err) {
		t.Fatalf("expected extra.txt to be removed on restore")
	}

	gotGit, err := os.ReadFile(gitHead)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotGit) != "ref: refs/heads/feat" {
		t.Fatalf(".git/HEAD should be preserved on restore: got %q", gotGit)
	}
}

func TestCloneWorkspace_NestingGuard(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Destination inside non-ignored subdir must be rejected.
	if err := CloneWorkspace(ws, filepath.Join(ws, "sub", "snap"), Options{}); err == nil {
		t.Fatalf("expected error when dstDir is inside non-ignored srcDir")
	}

	// Same directory must be rejected.
	if err := CloneWorkspace(ws, ws, Options{}); err == nil {
		t.Fatalf("expected error when srcDir == dstDir")
	}

	// Destination inside .rewit (ignored) is allowed.
	if err := CloneWorkspace(ws, filepath.Join(ws, ".rewit", "snapshots", "s1"), Options{}); err != nil {
		t.Fatalf("expected dstDir inside .rewit to succeed, got: %v", err)
	}
}

func TestStore_Lifecycle(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}
	appFile := filepath.Join(ws, "app.txt")
	if err := os.WriteFile(appFile, []byte("state-1"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	// List before init should return empty slice without error.
	empty, err := store.List()
	if err != nil {
		t.Fatalf("List before init failed: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 snapshots, got %d", len(empty))
	}

	// Create explicit ID snapshot.
	info1, err := store.Create("step-1", Options{})
	if err != nil {
		t.Fatalf("Create step-1 failed: %v", err)
	}
	if info1.ID != "step-1" {
		t.Fatalf("unexpected ID: got %q, want %q", info1.ID, "step-1")
	}

	// Mutate workspace and create auto-generated ID snapshot.
	if err := os.WriteFile(appFile, []byte("state-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	info2, err := store.Create("", Options{})
	if err != nil {
		t.Fatalf("Create auto ID failed: %v", err)
	}
	if info2.ID == "" {
		t.Fatal("expected non-empty generated ID")
	}

	// List should return 2 snapshots.
	list, err := store.List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(list))
	}

	// Fork step-1 into a parallel directory.
	forkDir := filepath.Join(t.TempDir(), "fork-branch")
	if err := store.Fork("step-1", forkDir, Options{}); err != nil {
		t.Fatalf("Fork failed: %v", err)
	}
	gotFork, err := os.ReadFile(filepath.Join(forkDir, "app.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFork) != "state-1" {
		t.Fatalf("forked app.txt = %q, want %q", gotFork, "state-1")
	}

	// Restore workspace back to step-1.
	if err := store.Restore("step-1", Options{}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	gotApp, err := os.ReadFile(appFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotApp) != "state-1" {
		t.Fatalf("restored app.txt = %q, want %q", gotApp, "state-1")
	}

	// Delete auto-generated snapshot.
	if err := store.Delete(info2.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Get(info2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got: %v", err)
	}
}

func TestStore_ValidationAndNotFound(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, badID := range []string{".", "..", "../escape", "a/b", `a\b`} {
		if _, err := store.SnapshotPath(badID); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("SnapshotPath(%q) expected ErrInvalidID, got: %v", badID, err)
		}
	}

	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) expected ErrNotFound, got: %v", err)
	}
	if err := store.Restore("missing", Options{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore(missing) expected ErrNotFound, got: %v", err)
	}
	if err := store.Delete("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(missing) expected ErrNotFound, got: %v", err)
	}
}

func TestStore_CompressAndArchive(t *testing.T) {
	ws := t.TempDir()
	payload := bytes.Repeat([]byte("rewit-apfs-compression-test\n"), 2048)
	target := filepath.Join(ws, "data.txt")
	if err := os.WriteFile(target, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("cold-1", Options{}); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := store.Compress("cold-1"); err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	// Mutate workspace and verify compressed snapshot restores identically.
	if err := os.WriteFile(target, []byte("overwritten"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Restore("cold-1", Options{}); err != nil {
		t.Fatalf("Restore after Compress failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("restored content mismatch after Compress: got %d bytes, want %d bytes", len(got), len(payload))
	}

	// Archive to .aar (LZFSE).
	aarPath := filepath.Join(t.TempDir(), "archives", "cold-1.aar")
	if err := store.Archive("cold-1", aarPath); err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	st, err := os.Stat(aarPath)
	if err != nil {
		t.Fatalf("stat archive failed: %v", err)
	}
	if st.Size() == 0 {
		t.Fatalf("expected non-empty .aar archive")
	}
}
