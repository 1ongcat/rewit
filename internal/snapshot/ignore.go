package snapshot

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// defaultArtifactDirs are common build/dependency/cache directories ignored by
// default at any depth (unless explicitly un-ignored in .rewitignore).
var defaultArtifactDirs = []string{
	"target",
	"node_modules",
	".build",
	".venv",
	"venv",
	"__pycache__",
	".pytest_cache",
	".mypy_cache",
	".ruff_cache",
	".tox",
	".next",
	".nuxt",
	".turbo",
	".svelte-kit",
	".parcel-cache",
	".gradle",
	".zig-cache",
	"zig-out",
}

// defaultArtifactFiles are common OS/editor metadata files ignored by default
// at any depth (unless explicitly un-ignored in .rewitignore).
var defaultArtifactFiles = []string{
	".DS_Store",
}

type ignoreRule struct {
	baseDir  string // slash-separated dir relative to workspace root ("" for root)
	pattern  string // normalized pattern without leading/trailing slashes
	segments []string
	negated  bool
	dirOnly  bool
	anchored bool
}

// IgnoreMatcher evaluates whether workspace-relative paths should be ignored
// during snapshot creation, restore, fork, and diff operations.
//
// Precedence (lowest to highest):
//  1. Built-in build/cache artifact defaults (target/, node_modules/, .build/, .venv/, etc.)
//  2. .git/info/exclude and .gitignore (root and nested subdirectories)
//  3. .rewitignore at workspace root (can add ignores or negate earlier rules with !pattern)
//  4. Options.Ignore (explicit CLI --ignore top-level entries)
//  5. Always-protected directories (.git and .rewit), which can never be un-ignored.
type IgnoreMatcher struct {
	root         string
	builtinRules []ignoreRule
	gitRules     []ignoreRule
	rewitRules   []ignoreRule
	explicitTop  map[string]bool
	loadedDirs   map[string]bool
}

// NewIgnoreMatcher builds an IgnoreMatcher for root with opts.
// When root is empty, only built-in defaults, protected dirs, and opts.Ignore apply.
func NewIgnoreMatcher(root string, opts Options) *IgnoreMatcher {
	m := &IgnoreMatcher{
		root:        root,
		explicitTop: opts.Ignore,
		loadedDirs:  make(map[string]bool),
	}

	for _, dir := range defaultArtifactDirs {
		m.builtinRules = append(m.builtinRules, ignoreRule{
			pattern:  dir,
			segments: []string{dir},
			dirOnly:  true,
		})
	}
	for _, file := range defaultArtifactFiles {
		m.builtinRules = append(m.builtinRules, ignoreRule{
			pattern:  file,
			segments: []string{file},
		})
	}

	if root != "" {
		m.gitRules = append(m.gitRules, loadIgnoreFile(filepath.Join(root, ".git", "info", "exclude"), "")...)
		m.gitRules = append(m.gitRules, loadIgnoreFile(filepath.Join(root, ".gitignore"), "")...)
		m.loadedDirs[""] = true
		m.rewitRules = append(m.rewitRules, loadIgnoreFile(filepath.Join(root, ".rewitignore"), "")...)
	}

	return m
}

// MatchPath reports whether relPath (slash- or OS-separated, relative to workspace root)
// should be ignored. Any ignored ancestor directory also causes descendants to be ignored.
func (m *IgnoreMatcher) MatchPath(relPath string, isDir bool) bool {
	rel := normalizeRelPath(relPath)
	if rel == "" || rel == "." {
		return false
	}

	parts := strings.Split(rel, "/")
	top := parts[0]

	// Always-protected directories (.git, .rewit) cannot be un-ignored.
	if defaultIgnored[top] {
		return true
	}

	// Explicit --ignore top-level entries always win over ignore files.
	if m != nil && m.explicitTop[top] {
		return true
	}

	if m == nil {
		return false
	}

	// Check each ancestor directory top-down; if any ancestor dir is ignored,
	// everything beneath it is ignored too.
	for i := 0; i < len(parts)-1; i++ {
		anc := strings.Join(parts[:i+1], "/")
		if i > 0 {
			parent := strings.Join(parts[:i], "/")
			m.ensureDirLoaded(parent)
		}
		if m.matchSingle(anc, true) {
			return true
		}
	}

	if len(parts) > 1 {
		parent := strings.Join(parts[:len(parts)-1], "/")
		m.ensureDirLoaded(parent)
	}
	return m.matchSingle(rel, isDir)
}

func (m *IgnoreMatcher) ensureDirLoaded(relDir string) {
	if m.root == "" || relDir == "" || m.loadedDirs[relDir] {
		return
	}
	m.loadedDirs[relDir] = true
	ignoreFile := filepath.Join(m.root, filepath.FromSlash(relDir), ".gitignore")
	if rules := loadIgnoreFile(ignoreFile, relDir); len(rules) > 0 {
		m.gitRules = append(m.gitRules, rules...)
	}
}

func (m *IgnoreMatcher) matchSingle(rel string, isDir bool) bool {
	ignored := false
	for _, r := range m.builtinRules {
		if r.matches(rel, isDir) {
			ignored = !r.negated
		}
	}
	for _, r := range m.gitRules {
		if r.matches(rel, isDir) {
			ignored = !r.negated
		}
	}
	for _, r := range m.rewitRules {
		if r.matches(rel, isDir) {
			ignored = !r.negated
		}
	}
	return ignored
}

func (r ignoreRule) matches(rel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}

	target := rel
	if r.baseDir != "" {
		prefix := r.baseDir + "/"
		if !strings.HasPrefix(rel, prefix) {
			return false
		}
		target = rel[len(prefix):]
	}

	if !r.anchored {
		base := path.Base(target)
		ok, err := path.Match(r.pattern, base)
		return err == nil && ok
	}

	return matchSegments(r.segments, strings.Split(target, "/"))
}

func matchSegments(patSegs, pathSegs []string) bool {
	if len(patSegs) == 0 {
		return len(pathSegs) == 0
	}
	if patSegs[0] == "**" {
		// Collapse consecutive "**".
		for len(patSegs) > 1 && patSegs[1] == "**" {
			patSegs = patSegs[1:]
		}
		if len(patSegs) == 1 {
			return true
		}
		// Match zero or more segments.
		for i := 0; i <= len(pathSegs); i++ {
			if matchSegments(patSegs[1:], pathSegs[i:]) {
				return true
			}
		}
		return false
	}
	if len(pathSegs) == 0 {
		return false
	}
	ok, err := path.Match(patSegs[0], pathSegs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(patSegs[1:], pathSegs[1:])
}

func loadIgnoreFile(filePath, baseDir string) []ignoreRule {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	return parseIgnoreRules(string(data), baseDir)
}

func parseIgnoreRules(content, baseDir string) []ignoreRule {
	lines := strings.Split(content, "\n")
	rules := make([]ignoreRule, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		line = trimUnescapedTrailingSpaces(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}

		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}

		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = strings.TrimLeft(line, "/")
		}
		if strings.Contains(line, "/") {
			anchored = true
		}
		if line == "" {
			continue
		}

		var segs []string
		if anchored {
			segs = strings.Split(line, "/")
		} else {
			segs = []string{line}
		}

		rules = append(rules, ignoreRule{
			baseDir:  baseDir,
			pattern:  line,
			segments: segs,
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
		})
	}
	return rules
}

func trimUnescapedTrailingSpaces(s string) string {
	i := len(s)
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		if i >= 2 && s[i-2] == '\\' {
			// Preserve escaped trailing space.
			return s[:i-2] + s[i-1:i]
		}
		i--
	}
	return s[:i]
}

func normalizeRelPath(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	return p
}
