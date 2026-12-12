package snapshot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIgnoreMatcher_BuiltinsGitignoreAndRewitignore(t *testing.T) {
	ws := t.TempDir()

	// Root .gitignore
	gitignore := `# comment
*.log
!keep.log
/dist
build/
**/generated/**
`
	if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}

	// Nested .gitignore
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "sub", ".gitignore"), []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// .git/info/exclude
	if err := os.MkdirAll(filepath.Join(ws, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "info", "exclude"), []byte("local.exclude\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// .rewitignore: un-ignore .build/ and add custom_cache/, try (and fail) to un-ignore .git
	rewitignore := `!.build/
!.git
custom_cache/
`
	if err := os.WriteFile(filepath.Join(ws, ".rewitignore"), []byte(rewitignore), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewIgnoreMatcher(ws, Options{Ignore: map[string]bool{"cli_skip": true}})

	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		// Protected dirs always ignored even with !.git
		{".git", true, true},
		{".git/HEAD", false, true},
		{".rewit", true, true},
		{".rewit/oplog.jsonl", false, true},

		// Built-in artifact defaults
		{"target", true, true},
		{"target/debug/vtxpack", false, true},
		{"crates/vtx/target", true, true},
		{"crates/vtx/target/release/lib.rlib", false, true},
		{"node_modules", true, true},
		{"web/node_modules/pkg/index.js", false, true},
		{".venv", true, true},
		{"__pycache__/mod.pyc", false, true},
		{".DS_Store", false, true},
		{"src/.DS_Store", false, true},

		// Regular file named "target" or "target.txt" is NOT ignored by dirOnly rule
		{"target", false, false},
		{"target.txt", false, false},
		{"src/main.rs", false, false},

		// .gitignore rules
		{"app.log", false, true},
		{"sub/app.log", false, true},
		{"keep.log", false, false},
		{"dist", true, true},
		{"dist/out.js", false, true},
		{"sub/dist", true, false}, // /dist is anchored to root
		{"build", true, true},
		{"build", false, false}, // build/ is dirOnly
		{"a/b/generated/foo.go", false, true},

		// Nested .gitignore
		{"sub/foo.tmp", false, true},
		{"foo.tmp", false, false},

		// .git/info/exclude
		{"local.exclude", false, true},

		// .rewitignore overrides built-in default and adds custom ignore
		{".build", true, false},
		{"custom_cache", true, true},
		{"custom_cache/data.bin", false, true},

		// Explicit CLI --ignore
		{"cli_skip", true, true},
		{"cli_skip/a.txt", false, true},
	}

	for _, tc := range cases {
		got := m.MatchPath(tc.rel, tc.isDir)
		if got != tc.want {
			t.Errorf("MatchPath(%q, isDir=%v) = %v, want %v", tc.rel, tc.isDir, got, tc.want)
		}
	}
}

func TestStore_IgnoresTargetAndPreservesNestedIgnoredOnRestore(t *testing.T) {
	ws := t.TempDir()

	// Create Rust-like workspace with top-level target/, nested crates/vtx/target/, and .gitignore
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".gitignore", "*.secret\n")
	mustWrite("Cargo.toml", "[package]\nname = \"vtxpack\"\n")
	mustWrite("src/main.rs", "fn main() { println!(\"v1\"); }\n")
	mustWrite("src/local.secret", "keep-me-on-restore")
	mustWrite("target/debug/vtxpack", "huge-binary-v1")
	mustWrite("crates/vtx/src/lib.rs", "pub fn v() -> i32 { 1 }\n")
	mustWrite("crates/vtx/target/debug/libvtx.rlib", "nested-artifact")

	store, err := NewStore(ws)
	if err != nil {
		t.Fatal(err)
	}

	snap1, err := store.Create("snap_v1", Options{})
	if err != nil {
		t.Fatalf("Create snap_v1 failed: %v", err)
	}

	m, err := store.LoadManifest(snap1.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Verify ignored artifacts are NOT in manifest
	for _, excluded := range []string{
		"target/debug/vtxpack",
		"crates/vtx/target/debug/libvtx.rlib",
		"src/local.secret",
	} {
		if _, ok := m.Files[excluded]; ok {
			t.Fatalf("expected %s to be excluded from snapshot manifest", excluded)
		}
	}

	// Verify tracked source files ARE in manifest
	for _, included := range []string{
		".gitignore",
		"Cargo.toml",
		"src/main.rs",
		"crates/vtx/src/lib.rs",
	} {
		if _, ok := m.Files[included]; !ok {
			t.Fatalf("expected %s to be included in snapshot manifest", included)
		}
	}

	// Mutate workspace: edit tracked files, add untracked non-ignored file, update build artifacts
	mustWrite("src/main.rs", "fn main() { println!(\"v2-broken\"); }\n")
	mustWrite("crates/vtx/src/lib.rs", "pub fn v() -> i32 { 2 }\n")
	mustWrite("crates/vtx/src/extra.rs", "should-be-removed")
	mustWrite("target/debug/vtxpack", "huge-binary-v2")
	mustWrite("crates/vtx/target/debug/libvtx.rlib", "nested-artifact-v2")

	// Restore snap_v1
	if err := store.Restore(snap1.ID, Options{}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}

	// Tracked files must be rewound to v1
	gotMain, err := os.ReadFile(filepath.Join(ws, "src", "main.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotMain) != "fn main() { println!(\"v1\"); }\n" {
		t.Fatalf("src/main.rs not restored: got %q", gotMain)
	}

	// Extra non-ignored file must be removed
	if _, err := os.Stat(filepath.Join(ws, "crates", "vtx", "src", "extra.rs")); !os.IsNotExist(err) {
		t.Fatalf("expected crates/vtx/src/extra.rs to be removed on restore")
	}

	// Top-level target/, nested crates/vtx/target/, and .gitignore'd src/local.secret MUST be preserved!
	for rel, want := range map[string]string{
		"target/debug/vtxpack":                "huge-binary-v2",
		"crates/vtx/target/debug/libvtx.rlib": "nested-artifact-v2",
		"src/local.secret":                    "keep-me-on-restore",
	} {
		got, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("expected ignored file %s to be preserved on restore: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("ignored file %s content = %q, want %q", rel, got, want)
		}
	}
}
