package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CloneWarmCaches APFS COW-clones existing ignored build/cache directories
// (such as target/, .build/, node_modules/, .venv/) from WorkspaceRoot into
// an isolated forked worktree dstDir so counterfactual experiments can reuse
// warm build caches without polluting snapshots, diffs, or restores.
//
// If dirs is empty, defaultArtifactDirs is used. Protected directories (.git,
// .rewit) are always rejected, symlinks are skipped, and existing paths in
// dstDir are never overwritten.
func (s *Store) CloneWarmCaches(dstDir string, dirs []string) ([]string, error) {
	if dstDir == "" {
		return nil, errors.New("snapshot: dstDir must be non-empty")
	}

	candidates := dirs
	if len(candidates) == 0 {
		candidates = defaultArtifactDirs
	}

	seen := make(map[string]bool, len(candidates))
	var cloned []string
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		cleanRel, err := validateWorkspaceRelPath(raw)
		if err != nil {
			// When explicit dirs were requested, surface invalid/protected paths.
			if len(dirs) > 0 {
				return cloned, err
			}
			continue
		}
		if seen[cleanRel] {
			continue
		}
		seen[cleanRel] = true

		src := filepath.Join(s.WorkspaceRoot, filepath.FromSlash(cleanRel))
		fi, err := os.Lstat(src)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return cloned, fmt.Errorf("snapshot: lstat warm cache %s: %w", cleanRel, err)
		}
		// Only clone real directories; skip symlinks and regular files to avoid
		// escaping workspace boundaries.
		if !fi.IsDir() {
			continue
		}

		dst := filepath.Join(dstDir, filepath.FromSlash(cleanRel))
		if _, err := os.Lstat(dst); err == nil {
			// Never clobber files/dirs already materialized from the snapshot.
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return cloned, fmt.Errorf("snapshot: lstat warm cache dst %s: %w", cleanRel, err)
		}

		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return cloned, fmt.Errorf("snapshot: mkdir warm cache parent %s: %w", cleanRel, err)
		}

		// WHY: APFS clonefile(2) on a directory is O(1) recursive copy-on-write,
		// giving each parallel experiment its own writable cache tree at zero
		// initial disk cost and without lock contention against WorkspaceRoot.
		if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
			if errors.Is(err, unix.EXDEV) {
				return cloned, ErrCrossVolume
			}
			return cloned, fmt.Errorf("snapshot: clonefile warm cache %s: %w", cleanRel, err)
		}
		cloned = append(cloned, cleanRel)
	}

	return cloned, nil
}
