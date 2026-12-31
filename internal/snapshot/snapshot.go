// Package snapshot provides zero-copy APFS workspace snapshots via clonefile(2).
package snapshot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"rewit/internal/xnu"
)

const (
	// DefaultStoreDir is the shadow store directory name inside a workspace.
	DefaultStoreDir = ".rewit"
	snapshotsSubdir = "snapshots"
)

var (
	// ErrCrossVolume is returned when clonefile(2) fails across APFS volumes (EXDEV).
	ErrCrossVolume = errors.New("snapshot: source and destination must be on the same APFS volume")
	// ErrInvalidID is returned when a snapshot ID is empty or contains unsafe path characters.
	ErrInvalidID = errors.New("snapshot: invalid snapshot id")
	// ErrNotFound is returned when a requested snapshot does not exist.
	ErrNotFound = errors.New("snapshot: snapshot not found")
)

var defaultIgnored = map[string]bool{
	".git":   true,
	".rewit": true,
}

// Options configures workspace snapshot cloning.
type Options struct {
	// Ignore lists top-level entry names to skip (in addition to .git and .rewit).
	Ignore map[string]bool
	// ParentID optionally specifies a parent snapshot ID to create an incremental
	// delta snapshot containing only added/modified files.
	ParentID string
	// GitRef optionally overrides the auto-detected "<branch>@<commit>" tag.
	GitRef string
	// SkipIfUnchanged reuses ParentID without creating a new snapshot when no
	// files were added, modified, or deleted relative to ParentID.
	SkipIfUnchanged bool
	// SourceDir optionally overrides WorkspaceRoot when capturing a snapshot
	// (e.g., from an isolated forked worktree on the same APFS volume).
	SourceDir string
}

// Info describes a stored workspace snapshot.
type Info struct {
	ID           string    `json:"id"`
	Path         string    `json:"path"`
	CreatedAt    time.Time `json:"created_at"`
	ParentID     string    `json:"parent_id,omitempty"`
	GitRef       string    `json:"git_ref,omitempty"`
	ChangedCount int       `json:"changed_count,omitempty"`
	DeletedCount int       `json:"deleted_count,omitempty"`
}

// Store manages APFS zero-copy snapshots inside <workspace>/.rewit/snapshots.
type Store struct {
	WorkspaceRoot string
	SnapshotsDir  string
}

// NewStore returns a Store rooted at workspaceRoot/.rewit/snapshots.
func NewStore(workspaceRoot string) (*Store, error) {
	if workspaceRoot == "" {
		return nil, errors.New("snapshot: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("snapshot: resolve workspace root: %w", err)
	}
	return &Store{
		WorkspaceRoot: absRoot,
		SnapshotsDir:  filepath.Join(absRoot, DefaultStoreDir, snapshotsSubdir),
	}, nil
}

// Init ensures the shadow snapshot store directory exists.
func (s *Store) Init() error {
	if err := os.MkdirAll(s.SnapshotsDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: init store: %w", err)
	}
	return nil
}

// SnapshotPath validates id and returns its directory path in the store.
func (s *Store) SnapshotPath(id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.SnapshotsDir, id), nil
}

// Create takes a zero-copy APFS snapshot of WorkspaceRoot.
// When opts.ParentID is set, only files added or modified since ParentID are
// cloned into the snapshot's files/ directory alongside a manifest.json index.
// If id is empty, a time-ordered unique ID is generated.
func (s *Store) Create(id string, opts Options) (Info, error) {
	if id == "" {
		var err error
		id, err = generateID()
		if err != nil {
			return Info{}, err
		}
	}
	if _, err := s.SnapshotPath(id); err != nil {
		return Info{}, err
	}
	if err := s.Init(); err != nil {
		return Info{}, err
	}
	if err := s.createDeltaSnapshot(id, opts); err != nil {
		if errors.Is(err, errUnchanged) && opts.ParentID != "" {
			return s.Get(opts.ParentID)
		}
		return Info{}, err
	}
	return s.Get(id)
}

// Restore rewinds WorkspaceRoot to the snapshot identified by id,
// preserving .git, .rewit, and opts.Ignore.
func (s *Store) Restore(id string, opts Options) error {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(snapPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	} else if err != nil {
		return fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	hasM, err := s.hasManifest(id)
	if err != nil {
		return err
	}
	if !hasM {
		return RestoreWorkspace(snapPath, s.WorkspaceRoot, opts)
	}

	m, err := s.LoadManifest(id)
	if err != nil {
		return err
	}
	matcher := NewIgnoreMatcher(s.WorkspaceRoot, opts)
	if err := cleanWorkspaceForRestore(s.WorkspaceRoot, matcher); err != nil {
		return err
	}
	return s.materializeManifest(m, s.WorkspaceRoot, matcher)
}

// ApplyFile copies a single relative path from snapshot id into WorkspaceRoot
// using APFS COW clonefile (preserving .git and .rewit boundaries).
func (s *Store) ApplyFile(id, relPath string) error {
	cleanRel, err := validateWorkspaceRelPath(relPath)
	if err != nil {
		return err
	}
	m, err := s.LoadManifest(id)
	if err != nil {
		return err
	}
	entry, ok := m.Files[filepath.ToSlash(cleanRel)]
	if !ok {
		return fmt.Errorf("snapshot: path %s not found in snapshot %s", cleanRel, id)
	}
	dstFile := filepath.Join(s.WorkspaceRoot, filepath.FromSlash(cleanRel))
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
		return fmt.Errorf("snapshot: mkdir %s: %w", filepath.Dir(dstFile), err)
	}
	if err := os.RemoveAll(dstFile); err != nil {
		return fmt.Errorf("snapshot: remove existing %s: %w", cleanRel, err)
	}
	if entry.Symlink != "" {
		if err := os.Symlink(entry.Symlink, dstFile); err != nil {
			return fmt.Errorf("snapshot: symlink %s: %w", cleanRel, err)
		}
		return nil
	}
	srcFile, err := s.ResolveFilePath(entry.SourceID, filepath.ToSlash(cleanRel))
	if err != nil {
		return err
	}
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}
	wsFD, err := xnu.OpenDirConfined(s.WorkspaceRoot)
	if err != nil {
		return fmt.Errorf("snapshot: open workspace root: %w", err)
	}
	defer func() { _ = unix.Close(wsFD) }()

	dstParentFD, ownedDst, err := xnu.MkdirAllAtBeneath(wsFD, filepath.Dir(cleanRel), 0o755)
	if err != nil {
		return fmt.Errorf("snapshot: mkdir beneath %s: %w", filepath.Dir(cleanRel), err)
	}
	if ownedDst {
		defer func() { _ = unix.Close(dstParentFD) }()
	}

	srcParentFD, err := xnu.OpenDirConfined(filepath.Dir(srcFile))
	if err != nil {
		return fmt.Errorf("snapshot: open source parent %s: %w", filepath.Dir(srcFile), err)
	}
	defer func() { _ = unix.Close(srcParentFD) }()

	if err := xnu.ClonefileAt(srcParentFD, filepath.Base(srcFile), dstParentFD, filepath.Base(cleanRel), 0); err != nil {
		if errors.Is(err, unix.EXDEV) {
			return ErrCrossVolume
		}
		return fmt.Errorf("snapshot: clonefileat %s -> %s: %w", srcFile, dstFile, err)
	}
	return nil
}

// RemoveWorkspaceFile removes a single relative path from WorkspaceRoot
// (preserving .git and .rewit boundaries).
func (s *Store) RemoveWorkspaceFile(relPath string) error {
	cleanRel, err := validateWorkspaceRelPath(relPath)
	if err != nil {
		return err
	}
	dstFile := filepath.Join(s.WorkspaceRoot, filepath.FromSlash(cleanRel))
	if err := os.RemoveAll(dstFile); err != nil {
		return fmt.Errorf("snapshot: remove %s: %w", cleanRel, err)
	}
	return nil
}

func validateWorkspaceRelPath(relPath string) (string, error) {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath))))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("snapshot: invalid relative path %q", relPath)
	}
	top := strings.SplitN(clean, "/", 2)[0]
	if defaultIgnored[top] {
		return "", fmt.Errorf("snapshot: refusing to modify protected path %q", relPath)
	}
	return clean, nil
}

// Fork clones snapshot id into a separate working directory dstDir on the same APFS volume.
func (s *Store) Fork(id, dstDir string, opts Options) error {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(snapPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	} else if err != nil {
		return fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	hasM, err := s.hasManifest(id)
	if err != nil {
		return err
	}
	if !hasM {
		return CloneWorkspace(snapPath, dstDir, opts)
	}
	if dstDir == "" {
		return errors.New("snapshot: dstDir must be non-empty")
	}
	if err := checkNesting(s.WorkspaceRoot, dstDir, opts); err != nil {
		return err
	}
	if _, err := os.Lstat(dstDir); err == nil {
		return fmt.Errorf("snapshot: destination already exists: %s", dstDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("snapshot: lstat destination: %w", err)
	}
	m, err := s.LoadManifest(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: create destination dir: %w", err)
	}
	matcher := NewIgnoreMatcher(s.WorkspaceRoot, opts)
	if err := s.materializeManifest(m, dstDir, matcher); err != nil {
		_ = os.RemoveAll(dstDir)
		return err
	}
	return nil
}

// Get returns metadata for snapshot id.
func (s *Store) Get(id string) (Info, error) {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return Info{}, err
	}
	st, err := os.Stat(snapPath)
	if errors.Is(err, os.ErrNotExist) {
		return Info{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Info{}, fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	if !st.IsDir() {
		return Info{}, fmt.Errorf("snapshot: %s is not a directory", id)
	}
	info := Info{
		ID:        id,
		Path:      snapPath,
		CreatedAt: st.ModTime(),
	}
	if hasM, err := s.hasManifest(id); err == nil && hasM {
		if m, err := s.LoadManifest(id); err == nil {
			info.ParentID = m.ParentID
			info.GitRef = m.GitRef
			info.ChangedCount = len(m.Changed)
			info.DeletedCount = len(m.Deleted)
		}
	}
	return info, nil
}

// List returns all snapshots in the store ordered by CreatedAt ascending (then ID).
func (s *Store) List() ([]Info, error) {
	entries, err := xnu.ReadDirIdentities(s.SnapshotsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshot: read snapshots dir: %w", err)
	}

	var infos []Info
	for _, entry := range entries {
		if !entry.Identity.IsDir || strings.HasPrefix(entry.Name, ".") {
			continue
		}
		info, err := s.Get(entry.Name)
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}

	sort.Slice(infos, func(i, j int) bool {
		if !infos[i].CreatedAt.Equal(infos[j].CreatedAt) {
			return infos[i].CreatedAt.Before(infos[j].CreatedAt)
		}
		return infos[i].ID < infos[j].ID
	})
	return infos, nil
}

// SpaceStats computes logical, allocated, deduplicated unique physical, and
// shared APFS COW bytes across the snapshot store using getattrlistbulk(2)
// (ATTR_FILE_ALLOCSIZE) and fcntl(F_LOG2PHYS_EXT).
func (s *Store) SpaceStats() (xnu.APFSSpaceStats, error) {
	return xnu.ComputeAPFSSpace(s.SnapshotsDir)
}

// Delete removes snapshot id from the store after promoting any files still
// referenced by surviving delta snapshots.
func (s *Store) Delete(id string) error {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(snapPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	} else if err != nil {
		return fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	if err := s.promoteReferencesBeforeDelete(id); err != nil {
		return err
	}
	if err := os.RemoveAll(snapPath); err != nil {
		return fmt.Errorf("snapshot: delete %s: %w", id, err)
	}
	return nil
}

// Compress converts an existing cold snapshot to APFS transparent compression
// (UF_COMPRESSED via ditto --hfsCompression) while keeping it directly restorable
// via clonefile(2).
func (s *Store) Compress(id string) error {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(snapPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	} else if err != nil {
		return fmt.Errorf("snapshot: stat %s: %w", id, err)
	}

	tmpDir, err := os.MkdirTemp(s.SnapshotsDir, ".tmp-compress-")
	if err != nil {
		return fmt.Errorf("snapshot: create staging dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	cmd := exec.Command("/usr/bin/ditto", "--hfsCompression", snapPath, tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("snapshot: ditto --hfsCompression %s: %w (%s)", id, err, strings.TrimSpace(string(out)))
	}

	if err := xnu.RenameSwap(tmpDir, snapPath); err != nil {
		return fmt.Errorf("snapshot: atomic swap compressed %s: %w", id, err)
	}
	// tmpDir now holds the old uncompressed snapshot; defer removes it.
	return nil
}

// Archive packs an existing snapshot into an Apple Archive (.aar) compressed
// with LZFSE via /usr/bin/aa.
func (s *Store) Archive(id, dstFile string) error {
	if dstFile == "" {
		return errors.New("snapshot: dstFile must be non-empty")
	}
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(snapPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	} else if err != nil {
		return fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
		return fmt.Errorf("snapshot: create archive parent dir: %w", err)
	}

	cmd := exec.Command("/usr/bin/aa", "archive", "-a", "lzfse", "-d", snapPath, "-o", dstFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("snapshot: aa archive %s: %w (%s)", id, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CloneWorkspace creates an APFS zero-copy snapshot of srcDir at dstDir.
// Top-level .git and .rewit directories are skipped so the shadow store
// neither mutates git state nor recurses into itself.
func CloneWorkspace(srcDir, dstDir string, opts Options) error {
	if srcDir == "" || dstDir == "" {
		return errors.New("snapshot: srcDir and dstDir must be non-empty")
	}
	if err := checkNesting(srcDir, dstDir, opts); err != nil {
		return err
	}
	if _, err := os.Lstat(dstDir); err == nil {
		return fmt.Errorf("snapshot: destination already exists: %s", dstDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("snapshot: lstat destination: %w", err)
	}

	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}

	srcFD, err := xnu.OpenDirConfined(srcDir)
	if err != nil {
		return fmt.Errorf("snapshot: open source dir: %w", err)
	}
	defer func() { _ = unix.Close(srcFD) }()

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: create destination dir: %w", err)
	}
	dstFD, err := xnu.OpenDirConfined(dstDir)
	if err != nil {
		_ = os.RemoveAll(dstDir)
		return fmt.Errorf("snapshot: open destination dir: %w", err)
	}
	defer func() { _ = unix.Close(dstFD) }()

	matcher := NewIgnoreMatcher(srcDir, opts)
	if err := cloneEntriesAt(srcFD, dstFD, srcDir, dstDir, "", matcher); err != nil {
		_ = os.RemoveAll(dstDir)
		return err
	}
	return nil
}

// RestoreWorkspace replaces non-ignored entries in workspaceDir with
// APFS zero-copy clones from snapDir, preserving .git, .rewit, ignored
// build artifacts, .gitignore/.rewitignore entries, and opts.Ignore.
func RestoreWorkspace(snapDir, workspaceDir string, opts Options) error {
	if snapDir == "" || workspaceDir == "" {
		return errors.New("snapshot: snapDir and workspaceDir must be non-empty")
	}
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}

	srcFD, err := xnu.OpenDirConfined(snapDir)
	if err != nil {
		return fmt.Errorf("snapshot: open snapshot dir: %w", err)
	}
	defer func() { _ = unix.Close(srcFD) }()

	matcher := NewIgnoreMatcher(workspaceDir, opts)
	if err := cleanWorkspaceForRestore(workspaceDir, matcher); err != nil {
		return err
	}

	dstFD, err := xnu.OpenDirConfined(workspaceDir)
	if err != nil {
		return fmt.Errorf("snapshot: open workspace dir: %w", err)
	}
	defer func() { _ = unix.Close(dstFD) }()

	return cloneEntriesAt(srcFD, dstFD, snapDir, workspaceDir, "", matcher)
}

func cleanWorkspaceForRestore(workspaceDir string, matcher *IgnoreMatcher) error {
	_, err := cleanDirForRestore(workspaceDir, "", matcher)
	return err
}

func cleanDirForRestore(dir, relPrefix string, matcher *IgnoreMatcher) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("snapshot: read workspace dir %s: %w", dir, err)
	}
	kept := false
	for _, entry := range entries {
		name := entry.Name()
		rel := name
		if relPrefix != "" {
			rel = relPrefix + "/" + name
		}
		isDir := entry.IsDir()
		if matcher.MatchPath(rel, isDir) {
			kept = true
			continue
		}
		fullPath := filepath.Join(dir, name)
		if !isDir {
			if err := os.Remove(fullPath); err != nil {
				return false, fmt.Errorf("snapshot: remove workspace entry %s: %w", rel, err)
			}
			continue
		}
		childKept, err := cleanDirForRestore(fullPath, rel, matcher)
		if err != nil {
			return false, err
		}
		if childKept {
			kept = true
		} else if err := os.Remove(fullPath); err != nil {
			return false, fmt.Errorf("snapshot: remove workspace dir %s: %w", rel, err)
		}
	}
	return kept, nil
}

func cloneEntriesAt(srcFD, dstFD int, srcDir, dstDir, relPrefix string, matcher *IgnoreMatcher) error {
	entries, err := xnu.ReadDirIdentitiesFD(srcFD)
	if err != nil {
		return fmt.Errorf("snapshot: read source dir %s: %w", srcDir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	for _, entry := range entries {
		if entry.Identity.ShouldSkipScan() {
			continue
		}
		name := entry.Name
		rel := name
		if relPrefix != "" {
			rel = relPrefix + "/" + name
		}
		isDir := entry.Identity.IsDir && !entry.Identity.IsSymlink
		if matcher.MatchPath(rel, isDir) {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		if entry.Identity.IsSymlink {
			// WHY: clonefileat(CLONE_NOFOLLOW_ANY) returns ELOOP when the leaf
			// itself is a symlink; recreate workspace symlinks directly via symlinkat
			// while keeping CLONE_NOFOLLOW_ANY|CLONE_RESOLVE_BENEATH for files/dirs.
			target, err := os.Readlink(srcPath)
			if err != nil {
				return fmt.Errorf("snapshot: readlink %s: %w", srcPath, err)
			}
			if err := unix.Symlinkat(target, dstFD, name); err != nil {
				return fmt.Errorf("snapshot: symlinkat %s: %w", dstPath, err)
			}
			continue
		}
		if isDir {
			if subDstFD, err := xnu.OpenAtBeneath(dstFD, name, unix.O_RDONLY|unix.O_DIRECTORY, 0); err == nil {
				subSrcFD, err := xnu.OpenAtBeneath(srcFD, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
				if err != nil {
					_ = unix.Close(subDstFD)
					return fmt.Errorf("snapshot: open source dir %s: %w", srcPath, err)
				}
				err = cloneEntriesAt(subSrcFD, subDstFD, srcPath, dstPath, rel, matcher)
				_ = unix.Close(subSrcFD)
				_ = unix.Close(subDstFD)
				if err != nil {
					return err
				}
				continue
			}
		}
		if err := xnu.ClonefileAt(srcFD, name, dstFD, name, 0); err != nil {
			if errors.Is(err, unix.EXDEV) {
				return fmt.Errorf("%w (%s -> %s): %w", ErrCrossVolume, srcPath, dstPath, err)
			}
			return fmt.Errorf("snapshot: clonefileat %s -> %s: %w", srcPath, dstPath, err)
		}
	}
	return nil
}

func checkNesting(srcDir, dstDir string, opts Options) error {
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("snapshot: resolve srcDir: %w", err)
	}
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return fmt.Errorf("snapshot: resolve dstDir: %w", err)
	}
	if absSrc == absDst {
		return errors.New("snapshot: srcDir and dstDir cannot be the same directory")
	}
	rel, err := filepath.Rel(absSrc, absDst)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return nil
	}
	top := strings.SplitN(rel, string(filepath.Separator), 2)[0]
	matcher := NewIgnoreMatcher(absSrc, opts)
	if !matcher.MatchPath(rel, true) {
		return fmt.Errorf("snapshot: destination %s is inside non-ignored source entry %s", dstDir, top)
	}
	return nil
}

func validateID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

func generateID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("snapshot: generate id: %w", err)
	}
	return fmt.Sprintf("snap_%s_%s", time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(b[:])), nil
}
