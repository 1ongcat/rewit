package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"rewit/internal/xnu"
)

const (
	manifestFileName     = "manifest.json"
	deltaFilesSubdir     = "files"
	manifestVersion      = 1
	noCacheHashThreshold = 64 * 1024 // use F_NOCACHE for SHA-256 reads >= 64 KiB
)

var errUnchanged = errors.New("snapshot: workspace unchanged relative to parent")

// FileEntry describes a single file or symlink tracked in a snapshot manifest.
type FileEntry struct {
	SourceID  string      `json:"source_id"`
	Size      int64       `json:"size"`
	ModTimeNS int64       `json:"mod_time_ns"`
	Mode      os.FileMode `json:"mode"`
	ObjID     uint64      `json:"obj_id,omitempty"`
	GenCount  uint32      `json:"gen_count,omitempty"`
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
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}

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

	stagingFilesDir := filepath.Join(staging, deltaFilesSubdir)
	stagingFilesFD, err := xnu.OpenDirConfined(stagingFilesDir)
	if err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("snapshot: open delta staging dir: %w", err)
	}
	defer func() { _ = unix.Close(stagingFilesFD) }()

	walkErr := walkDirBulk(srcRoot, matcher, func(dirFD int, path, relNative string, entry xnu.BulkEntry) error {
		rel := filepath.ToSlash(relNative)
		seen[rel] = true
		iden := entry.Identity

		if iden.IsSymlink {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if hasParent {
				if prev, ok := parentManifest.Files[rel]; ok && prev.Symlink == target && prev.Mode == iden.Mode {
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
				Mode:     iden.Mode,
				ObjID:    iden.ObjID,
				GenCount: iden.GenCount,
				Symlink:  target,
			}
			manifest.Changed = append(manifest.Changed, rel)
			return nil
		}

		mode := iden.Mode.Perm()
		size := iden.Size
		modNS := iden.ModTime.UnixNano()

		if hasParent {
			if prev, ok := parentManifest.Files[rel]; ok && prev.Symlink == "" && prev.Size == size && prev.Mode == mode {
				// O(1) APFS identity fast-path: matching ObjID + GenCount + ModTimeNS
				// guarantees the file was neither modified in-place nor atomically replaced.
				if prev.ObjID != 0 && prev.ObjID == iden.ObjID && prev.GenCount == iden.GenCount && prev.ModTimeNS == modNS {
					manifest.Files[rel] = prev
					return nil
				}
				// Legacy manifest fallback (prev.ObjID == 0) when ModTimeNS matches.
				if prev.ObjID == 0 && prev.ModTimeNS == modNS {
					prev.ObjID = iden.ObjID
					prev.GenCount = iden.GenCount
					manifest.Files[rel] = prev
					return nil
				}
				sum, err := hashFileSHA256At(dirFD, entry.Name, size >= noCacheHashThreshold)
				if err != nil {
					return err
				}
				if sum == prev.SHA256 {
					prev.ObjID = iden.ObjID
					prev.GenCount = iden.GenCount
					prev.ModTimeNS = modNS
					manifest.Files[rel] = prev
					return nil
				}
				return cloneIntoDeltaAt(dirFD, entry.Name, stagingFilesFD, path, rel, id, size, modNS, mode, iden.ObjID, iden.GenCount, sum, &manifest)
			}
		}

		sum, err := hashFileSHA256At(dirFD, entry.Name, size >= noCacheHashThreshold)
		if err != nil {
			return err
		}
		return cloneIntoDeltaAt(dirFD, entry.Name, stagingFilesFD, path, rel, id, size, modNS, mode, iden.ObjID, iden.GenCount, sum, &manifest)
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

func cloneIntoDeltaAt(srcDirFD int, srcName string, stagingFilesFD int, srcPath, rel, id string, size, modNS int64, mode os.FileMode, objID uint64, genCount uint32, sum string, manifest *Manifest) error {
	dstParentFD, owned, err := xnu.MkdirAllAtBeneath(stagingFilesFD, filepath.Dir(rel), 0o755)
	if err != nil {
		return err
	}
	if owned {
		defer func() { _ = unix.Close(dstParentFD) }()
	}
	if err := xnu.ClonefileAt(srcDirFD, srcName, dstParentFD, filepath.Base(rel), 0); err != nil {
		if errors.Is(err, unix.EXDEV) {
			return ErrCrossVolume
		}
		return fmt.Errorf("snapshot: clonefileat %s -> %s: %w", srcPath, rel, err)
	}
	manifest.Files[rel] = FileEntry{
		SourceID:  id,
		Size:      size,
		ModTimeNS: modNS,
		Mode:      mode,
		ObjID:     objID,
		GenCount:  genCount,
		SHA256:    sum,
	}
	manifest.Changed = append(manifest.Changed, rel)
	return nil
}

func (s *Store) materializeManifest(m Manifest, dstDir string, matcher *IgnoreMatcher) error {
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}

	keys := make([]string, 0, len(m.Files))
	for rel := range m.Files {
		if matcher != nil && matcher.MatchPath(rel, false) {
			continue
		}
		keys = append(keys, rel)
	}
	sort.Strings(keys)

	dstRootFD, err := xnu.OpenDirConfined(dstDir)
	if err != nil {
		return fmt.Errorf("snapshot: open dst dir %s: %w", dstDir, err)
	}
	defer func() { _ = unix.Close(dstRootFD) }()

	for _, rel := range keys {
		entry := m.Files[rel]
		dstParentFD, ownedDst, err := xnu.MkdirAllAtBeneath(dstRootFD, filepath.Dir(rel), 0o755)
		if err != nil {
			return fmt.Errorf("snapshot: mkdir beneath %s: %w", filepath.Dir(rel), err)
		}
		baseName := filepath.Base(rel)
		if entry.Symlink != "" {
			err := unix.Symlinkat(entry.Symlink, dstParentFD, baseName)
			if ownedDst {
				_ = unix.Close(dstParentFD)
			}
			if err != nil {
				return fmt.Errorf("snapshot: restore symlink %s: %w", rel, err)
			}
			continue
		}
		srcFile, err := s.ResolveFilePath(entry.SourceID, rel)
		if err != nil {
			if ownedDst {
				_ = unix.Close(dstParentFD)
			}
			return err
		}
		srcParentFD, err := xnu.OpenDirConfined(filepath.Dir(srcFile))
		if err != nil {
			if ownedDst {
				_ = unix.Close(dstParentFD)
			}
			return fmt.Errorf("snapshot: open source parent %s: %w", filepath.Dir(srcFile), err)
		}
		cloneErr := xnu.ClonefileAt(srcParentFD, filepath.Base(srcFile), dstParentFD, baseName, 0)
		_ = unix.Close(srcParentFD)
		if ownedDst {
			_ = unix.Close(dstParentFD)
		}
		if cloneErr != nil {
			if errors.Is(cloneErr, unix.EXDEV) {
				return ErrCrossVolume
			}
			return fmt.Errorf("snapshot: clonefileat %s -> %s: %w", srcFile, rel, cloneErr)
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

// walkDirBulk traverses root using XNU getattrlistbulk(2) via dirfd-confined
// xnu.ReadDirIdentitiesFD + xnu.OpenAtBeneath, eliminating per-file lstat(2)
// syscalls, preventing symlink escape, and skipping dataless/firmlink/synthetic entries.
func walkDirBulk(root string, matcher *IgnoreMatcher, fn func(dirFD int, absPath, relNative string, entry xnu.BulkEntry) error) error {
	rootFD, err := xnu.OpenDirConfined(root)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(rootFD) }()
	return walkDirBulkRec(rootFD, root, "", matcher, fn)
}

func walkDirBulkRec(dirFD int, absDir, relPrefix string, matcher *IgnoreMatcher, fn func(dirFD int, absPath, relNative string, entry xnu.BulkEntry) error) error {
	entries, err := xnu.ReadDirIdentitiesFD(dirFD)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	for _, entry := range entries {
		if entry.Identity.ShouldSkipScan() {
			continue
		}
		relNative := entry.Name
		if relPrefix != "" {
			relNative = filepath.Join(relPrefix, entry.Name)
		}
		isDir := entry.Identity.IsDir && !entry.Identity.IsSymlink
		if matcher != nil && matcher.MatchPath(relNative, isDir) {
			continue
		}
		absPath := filepath.Join(absDir, entry.Name)
		if isDir {
			subFD, err := xnu.OpenAtBeneath(dirFD, entry.Name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				return err
			}
			err = walkDirBulkRec(subFD, absPath, relNative, matcher, fn)
			_ = unix.Close(subFD)
			if err != nil {
				return err
			}
			continue
		}
		if err := fn(dirFD, absPath, relNative, entry); err != nil {
			return err
		}
	}
	return nil
}

func indexDirectory(root, sourceID string, opts Options) (map[string]FileEntry, error) {
	if restore, err := xnu.ApplyScanIOPolicy(); err == nil {
		defer restore()
	}
	files := make(map[string]FileEntry)
	matcher := NewIgnoreMatcher(root, opts)
	err := walkDirBulk(root, matcher, func(dirFD int, path, relNative string, entry xnu.BulkEntry) error {
		rel := filepath.ToSlash(relNative)
		iden := entry.Identity
		if iden.IsSymlink {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			files[rel] = FileEntry{
				SourceID: sourceID,
				Mode:     iden.Mode,
				ObjID:    iden.ObjID,
				GenCount: iden.GenCount,
				Symlink:  target,
			}
			return nil
		}
		sum, err := hashFileSHA256At(dirFD, entry.Name, iden.Size >= noCacheHashThreshold)
		if err != nil {
			return err
		}
		files[rel] = FileEntry{
			SourceID:  sourceID,
			Size:      iden.Size,
			ModTimeNS: iden.ModTime.UnixNano(),
			Mode:      iden.Mode.Perm(),
			ObjID:     iden.ObjID,
			GenCount:  iden.GenCount,
			SHA256:    sum,
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot: index %s: %w", root, err)
	}
	return files, nil
}

func hashFileSHA256At(dirFD int, name string, noCache bool) (string, error) {
	f, err := xnu.OpenFileBeneath(dirFD, name, unix.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()

	if noCache {
		_ = xnu.SetNoCache(f, true)
	}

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
