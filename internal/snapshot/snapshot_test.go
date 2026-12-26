package snapshot

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestStore_DeltaSnapshotsAndPromoteOnDelete(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "unchanged.txt"), []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "edit.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.Create("s1", Options{})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	if s1.ChangedCount != 2 {
		t.Fatalf("s1.ChangedCount = %d, want 2", s1.ChangedCount)
	}

	// Modify edit.txt and add added.txt; leave unchanged.txt untouched.
	if err := os.WriteFile(filepath.Join(ws, "edit.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "added.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	s2, err := store.Create("s2", Options{ParentID: "s1"})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}
	if s2.ParentID != "s1" || s2.ChangedCount != 2 || s2.DeletedCount != 0 {
		t.Fatalf("unexpected s2 info: %+v", s2)
	}
	// Verify unchanged.txt was NOT copied into s2/files/.
	if _, err := os.Stat(filepath.Join(s2.Path, "files", "unchanged.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unchanged.txt to not be stored in s2/files, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(s2.Path, "files", "edit.txt")); err != nil {
		t.Fatalf("expected edit.txt in s2/files: %v", err)
	}

	// Delete edit.txt -> s3 should record 1 deletion and 0 file clones.
	if err := os.Remove(filepath.Join(ws, "edit.txt")); err != nil {
		t.Fatal(err)
	}
	s3, err := store.Create("s3", Options{ParentID: "s2"})
	if err != nil {
		t.Fatalf("create s3: %v", err)
	}
	if s3.ChangedCount != 0 || s3.DeletedCount != 1 {
		t.Fatalf("unexpected s3 info: %+v", s3)
	}

	// Restore s2 and verify unchanged.txt + edit.txt(v2) + added.txt are all restored.
	if err := store.Restore("s2", Options{}); err != nil {
		t.Fatalf("restore s2: %v", err)
	}
	for name, want := range map[string]string{
		"unchanged.txt": "keep-me",
		"edit.txt":      "v2",
		"added.txt":     "new",
	} {
		got, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil {
			t.Fatalf("read %s after restore: %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}

	// Deleting s1 must promote unchanged.txt to s2 so s2 remains self-contained.
	if err := store.Delete("s1"); err != nil {
		t.Fatalf("delete s1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s2.Path, "files", "unchanged.txt")); err != nil {
		t.Fatalf("expected unchanged.txt to be promoted into s2/files: %v", err)
	}
	if err := os.Remove(filepath.Join(ws, "unchanged.txt")); err != nil {
		t.Fatal(err)
	}
	if err := store.Restore("s2", Options{}); err != nil {
		t.Fatalf("restore s2 after deleting s1: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws, "unchanged.txt"))
	if err != nil || string(got) != "keep-me" {
		t.Fatalf("expected unchanged.txt=keep-me after restore, got %q (err=%v)", got, err)
	}
}

func TestStore_DetectGitRef(t *testing.T) {
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	runGit("init", "-b", "feat/delta")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	info, err := store.Create("g1", Options{})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !strings.HasPrefix(info.GitRef, "feat/delta@") || strings.HasSuffix(info.GitRef, "-dirty") {
		t.Fatalf("expected clean GitRef feat/delta@<hash>, got %q", info.GitRef)
	}

	// Dirty working tree should append "-dirty".
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("modified"), 0o644); err != nil {
		t.Fatal(err)
	}
	infoDirty, err := store.Create("g2", Options{ParentID: "g1"})
	if err != nil {
		t.Fatalf("Create dirty failed: %v", err)
	}
	if infoDirty.GitRef != info.GitRef+"-dirty" {
		t.Fatalf("expected dirty GitRef %q, got %q", info.GitRef+"-dirty", infoDirty.GitRef)
	}
}

func TestStore_PruneBefore(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("snap_20261211T000001_aaaa", Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("snap_20261211T000002_bbbb", Options{ParentID: "snap_20261211T000001_aaaa"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("snap_20261211T000003_cccc", Options{}); err != nil {
		t.Fatal(err)
	}

	dry, err := store.PruneBefore("snap_20261211T000003_cccc", true)
	if err != nil {
		t.Fatalf("dry-run PruneBefore failed: %v", err)
	}
	if len(dry) != 2 {
		t.Fatalf("expected 2 dry-run candidates, got %v", dry)
	}

	pruned, err := store.PruneBefore("snap_20261211T000003_cccc", false)
	if err != nil {
		t.Fatalf("PruneBefore failed: %v", err)
	}
	if len(pruned) != 2 {
		t.Fatalf("expected 2 pruned snapshots, got %v", pruned)
	}
	remaining, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].ID != "snap_20261211T000003_cccc" {
		t.Fatalf("unexpected remaining snapshots: %+v", remaining)
	}
}

func TestStore_SkipIfUnchangedAndPruneKeep(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "a.txt")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.Create("snap_20261211T000001_s1", Options{})
	if err != nil {
		t.Fatal(err)
	}

	// No file changes -> SkipIfUnchanged should return s1 without creating a new dir.
	reused, err := store.Create("snap_20261211T000002_skip", Options{
		ParentID:        s1.ID,
		SkipIfUnchanged: true,
	})
	if err != nil {
		t.Fatalf("SkipIfUnchanged create failed: %v", err)
	}
	if reused.ID != s1.ID {
		t.Fatalf("expected reused ID %s, got %s", s1.ID, reused.ID)
	}
	if _, err := os.Stat(filepath.Join(store.SnapshotsDir, "snap_20261211T000002_skip")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected skipped snapshot dir not to exist, got err=%v", err)
	}

	// Create two more snapshots and test PruneKeep(2).
	if err := os.WriteFile(f, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("snap_20261211T000003_s2", Options{ParentID: s1.ID, SkipIfUnchanged: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("snap_20261211T000004_s3", Options{ParentID: "snap_20261211T000003_s2", SkipIfUnchanged: true}); err != nil {
		t.Fatal(err)
	}

	pruned, err := store.PruneKeep(2, false)
	if err != nil {
		t.Fatalf("PruneKeep failed: %v", err)
	}
	if len(pruned) != 1 || pruned[0] != s1.ID {
		t.Fatalf("expected %s to be pruned, got %v", s1.ID, pruned)
	}
	remaining, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 remaining snapshots, got %d", len(remaining))
	}
}

func TestStore_DeltaAPFSIdentityAndNoCacheLargeFile(t *testing.T) {
	ws := t.TempDir()
	small := filepath.Join(ws, "same_mtime.txt")
	large := filepath.Join(ws, "large.bin")

	if err := os.WriteFile(small, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a >64 KiB file to exercise the F_NOCACHE SHA-256 read path.
	largeBuf := make([]byte, 96*1024)
	for i := range largeBuf {
		largeBuf[i] = byte(i % 251)
	}
	if err := os.WriteFile(large, largeBuf, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.Create("snap_20261226T000001_id1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := store.LoadManifest(s1.ID)
	if err != nil {
		t.Fatal(err)
	}
	e1 := m1.Files["same_mtime.txt"]
	if e1.ObjID == 0 {
		t.Fatalf("expected non-zero APFS ObjID in manifest entry, got %+v", e1)
	}

	// Atomically replace small with different same-length content AND restore exact original mtime.
	// Size, Mode, and ModTimeNS are identical, so only APFS ObjID change detects it.
	origInfo, err := os.Stat(small)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(ws, ".replace-tmp")
	if err := os.WriteFile(tmp, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, small); err != nil {
		t.Fatal(err)
	}

	s2, err := store.Create("snap_20261226T000002_id2", Options{ParentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := store.LoadManifest(s2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(m2.Changed) != 1 || m2.Changed[0] != "same_mtime.txt" {
		t.Fatalf("expected same_mtime.txt detected via APFS ObjID change, got changed=%v", m2.Changed)
	}
	if m2.Files["large.bin"].SourceID != s1.ID {
		t.Fatalf("expected unchanged large.bin to reuse parent source %s, got %s", s1.ID, m2.Files["large.bin"].SourceID)
	}
}
