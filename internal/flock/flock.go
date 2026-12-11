// Package flock provides cross-process advisory file locking via unix.Flock
// for safe concurrent multi-agent access to .rewit JSONL stores.
package flock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// WithLock acquires an exclusive advisory flock on lockPath, executes fn, and releases the lock.
func WithLock(lockPath string, fn func() error) error {
	return withFlock(lockPath, unix.LOCK_EX, fn)
}

// WithRLock acquires a shared advisory flock on lockPath, executes fn, and releases the lock.
func WithRLock(lockPath string, fn func() error) error {
	return withFlock(lockPath, unix.LOCK_SH, fn)
}

func withFlock(lockPath string, how int, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("flock: create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("flock: open lock file %s: %w", lockPath, err)
	}
	defer f.Close()

	fd := int(f.Fd())
	for {
		err = unix.Flock(fd, how)
		if err == nil {
			break
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fmt.Errorf("flock: acquire %s: %w", lockPath, err)
	}
	defer func() {
		_ = unix.Flock(fd, unix.LOCK_UN)
	}()

	return fn()
}
