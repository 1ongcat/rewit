package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"rewit/internal/xnu"
)

const (
	manifestFileName = "manifest.json"
	deltaFilesSubdir = "files"
	manifestVersion  = 1
)

var errUnchanged = errors.New("snapshot: workspace unchanged relative to parent")

// FileEntry describes a single file or symlink tracked in a snapshot manifest.
type FileEntry struct {
	SourceID  string      `json:"source_id"`
	Size      int64       `json:"size"`
	ModTimeNS int64       `json:"mod_time_ns"`
	Mode      os.FileMode `json:"mode"`
	Symlink   string      `json:"symlink,omitempty"`
	SHA256    string      `json:"sha256,omitempty"`
}

// Manifest records the workspace file index at a snapshot along with the delta
// relative to ParentID.
type Manifest struct {
	Version  int                  `json:"version"`
	ParentID string               `json:"parent_id,omitempty"`
	GitRef   string               `json:"git_ref,omitempty"`
	Files    map[string]FileEntry `json:"files"`
	Changed  []string             `json:"changed,omitempty"`
	Deleted  []string             `json:"deleted,omitempty"`
}

func (s *Store) manifestPath(id string) (string, error) {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(snapPath, manifestFileName), nil
}

// hasManifest reports whether snapshot id uses the delta manifest layout.
func (s *Store) hasManifest(id string) (bool, error) {
	mp, err := s.manifestPath(id)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(mp)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("snapshot: stat manifest %s: %w", id, err)
	}
	return true, nil
}

// ResolveFilePath returns the on-disk path for relPath stored in snapshot sourceID.
func (s *Store) ResolveFilePath(sourceID, relPath string) (string, error) {
	snapPath, err := s.SnapshotPath(sourceID)
	if err != nil {
		return "", err
	}
	hasM, err := s.hasManifest(sourceID)
	if err != nil {
		return "", err
	}
	relNative := filepath.FromSlash(relPath)
	if hasM {
		return filepath.Join(snapPath, deltaFilesSubdir, relNative), nil
	}
	return filepath.Join(snapPath, relNative), nil
}

// LoadManifest reads the manifest for snapshot id, or synthesizes one from a
// legacy full-directory snapshot when manifest.json is absent.
func (s *Store) LoadManifest(id string) (Manifest, error) {
	snapPath, err := s.SnapshotPath(id)
	if err != nil {
		return Manifest{}, err
	}
	st, err := os.Stat(snapPath)
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: stat %s: %w", id, err)
	}
	if !st.IsDir() {
		return Manifest{}, fmt.Errorf("snapshot: %s is not a directory", id)
	}

	mp := filepath.Join(snapPath, manifestFileName)
	data, err := os.ReadFile(mp)
	if err == nil {
		var m Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			return Manifest{}, fmt.Errorf("snapshot: decode manifest %s: %w", id, err)
		}
		if m.Files == nil {
			m.Files = make(map[string]FileEntry)
		}
		return m, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Manifest{}, fmt.Errorf("snapshot: read manifest %s: %w", id, err)
	}

	// Legacy full-directory snapshot fallback: index files in place.
	files, err := indexDirectory(snapPath, id, Options{})
	if err != nil {
		return Manifest{}, err
	}
	changed := make([]string, 0, len(files))
	for rel := range files {
		changed = append(changed, rel)
	}
	sort.Strings(changed)
	return Manifest{
		Version: manifestVersion,
		Files:   files,
		Changed: changed,
	}, nil
}

func writeManifestFile(mp string, m Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot: encode manifest %s: %w", mp, err)
	}
	if err := xnu.AtomicWriteFile(mp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("snapshot: write manifest %s: %w", mp, err)
	}
	return nil
}

func (s *Store) writeManifest(id string, m Manifest) error {
	mp, err := s.manifestPath(id)
	if err != nil {
		return err
	}
	return writeManifestFile(mp, m)
}

func (s *Store) createDeltaSnapshot(id string, opts Options) error {
	dst, err := s.SnapshotPath(id)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("snapshot: destination already exists: %s", dst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("snapshot: lstat destination: %w", err)
	}

	var parentManifest Manifest
	hasParent := false
	if opts.ParentID != "" {
		pm, err := s.LoadManifest(opts.ParentID)
		if err != nil {
			return err
		}
		parentManifest = pm
		hasParent = true
	}

	staging := filepath.Join(s.SnapshotsDir, ".pending-"+id)
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(filepath.Join(staging, deltaFilesSubdir), 0o755); err != nil {
		return fmt.Errorf("snapshot: create delta staging dir: %w", err)
	}
	_ = xnu.SetXattr(staging, "com.rewit.state", []byte("PENDING"))
	_ = xnu.SetXattr(staging, "com.rewit.artifact.id", []byte(id))

	srcRoot := s.WorkspaceRoot
	if opts.SourceDir != "" {
		srcRoot = opts.SourceDir
	}
	matcher := NewIgnoreMatcher(srcRoot, opts)

	gitRef := opts.GitRef
	if gitRef == "" {
		gitRef = DetectGitRef(srcRoot)
	}

	manifest := Manifest{
		Version:  manifestVersion,
		ParentID: opts.ParentID,
		GitRef:   gitRef,
		Files:    make(map[string]FileEntry),
	}
	seen := make(map[string]bool)

	walkErr := filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relNative, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if relNative == "." {
			return nil
		}

		isDir := d.IsDir() && d.Type()&os.ModeSymlink == 0
		if matcher.MatchPath(relNative, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}

		if isDir {
			return nil
		}

		rel := filepath.ToSlash(relNative)
		seen[rel] = true

		info, err := d.Info()
		if err != nil {
			return err
		}

		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if hasParent {
				if prev, ok := parentManifest.Files[rel]; ok && prev.Symlink == target && prev.Mode == info.Mode() {
					manifest.Files[rel] = prev
					return nil
				}
			}
			dstFile := filepath.Join(staging, deltaFilesSubdir, relNative)
			if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(target, dstFile); err != nil {
				return fmt.Errorf("snapshot: symlink %s: %w", rel, err)
			}
			manifest.Files[rel] = FileEntry{
				SourceID: id,
				Mode:     info.Mode(),
				Symlink:  target,
			}
			manifest.Changed = append(manifest.Changed, rel)
			return nil
		}

		mode := info.Mode().Perm()
		size := info.Size()
		modNS := info.ModTime().UnixNano()

		if hasParent {
			if prev, ok := parentManifest.Files[rel]; ok && prev.Symlink == "" && prev.Size == size && prev.Mode == mode {
				if prev.ModTimeNS == modNS {
					manifest.Files[rel] = prev
					return nil
				}
				sum, err := hashFileSHA256(path)
				if err != nil {
					return err
				}
				if sum == prev.SHA256 {
					manifest.Files[rel] = prev
					return nil
				}
				return cloneIntoDelta(path, staging, relNative, rel, id, size, modNS, mode, sum, &manifest)
			}
		}

		sum, err := hashFileSHA256(path)
		if err != nil {
			return err
		}
		return cloneIntoDelta(path, staging, relNative, rel, id, size, modNS, mode, sum, &manifest)
	})
	if walkErr != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("snapshot: walk workspace: %w", walkErr)
	}

	if hasParent {
		for rel := range parentManifest.Files {
			if !seen[rel] && !matcher.MatchPath(rel, false) {
				manifest.Deleted = append(manifest.Deleted, rel)
			}
		}
	}
	sort.Strings(manifest.Changed)
	sort.Strings(manifest.Deleted)

	if opts.SkipIfUnchanged && hasParent && len(manifest.Changed) == 0 && len(manifest.Deleted) == 0 {
		_ = os.RemoveAll(staging)
		return errUnchanged
	}

	if err := writeManifestFile(filepath.Join(staging, manifestFileName), manifest); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	_ = xnu.SetXattr(staging, "com.rewit.state", []byte("LIVE"))
	if err := xnu.RenameExcl(staging, dst); err != nil {
		_ = os.RemoveAll(staging)
		if xnu.IsEEXIST(err) {
			return fmt.Errorf("snapshot: destination already exists: %s", dst)
		}
		return fmt.Errorf("snapshot: publish %s: %w", id, err)
	}
	return nil
}

func cloneIntoDelta(srcPath, snapRoot, relNative, rel, id string, size, modNS int64, mode os.FileMode, sum string, manifest *Manifest) error {
	dstFile := filepath.Join(snapRoot, deltaFilesSubdir, relNative)
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
		return err
	}
	if err := unix.Clonefile(srcPath, dstFile, unix.CLONE_NOFOLLOW); err != nil {
		if errors.Is(err, unix.EXDEV) {
			return ErrCrossVolume
		}
		return fmt.Errorf("snapshot: clonefile %s -> %s: %w", srcPath, dstFile, err)
	}
	manifest.Files[rel] = FileEntry{
		SourceID:  id,
		Size:      size,
		ModTimeNS: modNS,
		Mode:      mode,
		SHA256:    sum,
	}
	manifest.Changed = append(manifest.Changed, rel)
	return nil
}

func (s *Store) materializeManifest(m Manifest, dstDir string, matcher *IgnoreMatcher) error {
	keys := make([]string, 0, len(m.Files))
	for rel := range m.Files {
		if matcher != nil && matcher.MatchPath(rel, false) {
			continue
		}
		keys = append(keys, rel)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		entry := m.Files[rel]
		dstFile := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
			return fmt.Errorf("snapshot: mkdir %s: %w", filepath.Dir(dstFile), err)
		}
		if entry.Symlink != "" {
			if err := os.Symlink(entry.Symlink, dstFile); err != nil {
				return fmt.Errorf("snapshot: restore symlink %s: %w", rel, err)
			}
			continue
		}
		srcFile, err := s.ResolveFilePath(entry.SourceID, rel)
		if err != nil {
			return err
		}
		if err := unix.Clonefile(srcFile, dstFile, unix.CLONE_NOFOLLOW); err != nil {
			if errors.Is(err, unix.EXDEV) {
				return ErrCrossVolume
			}
			return fmt.Errorf("snapshot: clonefile %s -> %s: %w", srcFile, dstFile, err)
		}
	}
	return nil
}

// promoteReferencesBeforeDelete ensures no surviving snapshot loses file data
// when snapshot id is deleted by cloning any referenced files into the first
// surviving snapshot that references them.
func (s *Store) promoteReferencesBeforeDelete(targetID string) error {
	entries, err := os.ReadDir(s.SnapshotsDir)
	if err != nil {
		return fmt.Errorf("snapshot: read snapshots dir: %w", err)
	}

	promotedTo := make(map[string]string) // relPath -> new SourceID
	for _, entry := range entries {
		otherID := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(otherID, ".") || otherID == targetID {
			continue
		}
		hasM, err := s.hasManifest(otherID)
		if err != nil || !hasM {
			continue
		}
		m, err := s.LoadManifest(otherID)
		if err != nil {
			return err
		}
		dirty := false
		for rel, fe := range m.Files {
			if fe.SourceID != targetID {
				continue
			}
			newSource, alreadyPromoted := promotedTo[rel]
			if !alreadyPromoted {
				otherSnapPath, err := s.SnapshotPath(otherID)
				if err != nil {
					return err
				}
				dstFile := filepath.Join(otherSnapPath, deltaFilesSubdir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
					return fmt.Errorf("snapshot: promote mkdir %s: %w", rel, err)
				}
				if fe.Symlink != "" {
					if _, err := os.Lstat(dstFile); errors.Is(err, os.ErrNotExist) {
						if err := os.Symlink(fe.Symlink, dstFile); err != nil {
							return fmt.Errorf("snapshot: promote symlink %s: %w", rel, err)
						}
					}
				} else {
					srcFile, err := s.ResolveFilePath(targetID, rel)
					if err != nil {
						return err
					}
					if _, err := os.Lstat(dstFile); errors.Is(err, os.ErrNotExist) {
						if err := unix.Clonefile(srcFile, dstFile, unix.CLONE_NOFOLLOW); err != nil {
							if errors.Is(err, unix.EXDEV) {
								return ErrCrossVolume
							}
							return fmt.Errorf("snapshot: promote clonefile %s: %w", rel, err)
						}
					}
				}
				newSource = otherID
				promotedTo[rel] = newSource
			}
			fe.SourceID = newSource
			m.Files[rel] = fe
			dirty = true
		}
		if dirty {
			if err := s.writeManifest(otherID, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func indexDirectory(root, sourceID string, opts Options) (map[string]FileEntry, error) {
	files := make(map[string]FileEntry)
	matcher := NewIgnoreMatcher(root, opts)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relNative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if relNative == "." {
			return nil
		}
		isDir := d.IsDir() && d.Type()&os.ModeSymlink == 0
		if matcher.MatchPath(relNative, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if isDir {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relNative)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			files[rel] = FileEntry{
				SourceID: sourceID,
				Mode:     info.Mode(),
				Symlink:  target,
			}
			return nil
		}
		sum, err := hashFileSHA256(path)
		if err != nil {
			return err
		}
		files[rel] = FileEntry{
			SourceID:  sourceID,
			Size:      info.Size(),
			ModTimeNS: info.ModTime().UnixNano(),
			Mode:      info.Mode().Perm(),
			SHA256:    sum,
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot: index %s: %w", root, err)
	}
	return files, nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DetectGitRef returns "<branch>@<short-commit>[-dirty]" for dir when it is
// inside a Git repository with at least one commit, or "" otherwise.
// Matches agy-pcp build.rs formatting (detached@sha[-dirty] for detached HEAD).
func DetectGitRef(dir string) string {
	if dir == "" {
		return ""
	}
	commitOut, err := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	commit := strings.TrimSpace(string(commitOut))
	if commit == "" {
		return ""
	}

	branch := "detached"
	if branchOut, err := exec.Command("git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		if b := strings.TrimSpace(string(branchOut)); b != "" && b != "HEAD" {
			branch = b
		}
	}

	dirty := ""
	if statusOut, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err == nil {
		if len(strings.TrimSpace(string(statusOut))) > 0 {
			dirty = "-dirty"
		}
	}
	return branch + "@" + commit + dirty
}

// PruneBefore deletes all snapshots ordered strictly before beforeID in Store.List().
// When dryRun is true, no snapshots are deleted and the candidate IDs are returned.
func (s *Store) PruneBefore(beforeID string, dryRun bool) ([]string, error) {
	if _, err := s.Get(beforeID); err != nil {
		return nil, err
	}
	infos, err := s.List()
	if err != nil {
		return nil, err
	}

	var candidates []string
	for _, info := range infos {
		if info.ID == beforeID {
			break
		}
		candidates = append(candidates, info.ID)
	}
	if dryRun {
		return candidates, nil
	}
	for _, id := range candidates {
		if err := s.Delete(id); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// PruneKeep deletes the oldest snapshots so that at most keep snapshots remain.
// Referenced files in deleted snapshots are promoted automatically via Delete.
func (s *Store) PruneKeep(keep int, dryRun bool) ([]string, error) {
	if keep < 0 {
		return nil, errors.New("snapshot: keep must be >= 0")
	}
	infos, err := s.List()
	if err != nil {
		return nil, err
	}
	if len(infos) <= keep {
		return nil, nil
	}
	cut := len(infos) - keep
	candidates := make([]string, 0, cut)
	for _, info := range infos[:cut] {
		candidates = append(candidates, info.ID)
	}
	if dryRun {
		return candidates, nil
	}
	for _, id := range candidates {
		if err := s.Delete(id); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}
