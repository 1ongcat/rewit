//go:build darwin

// Package flock provides cross-process and intra-process advisory file locking
// via Darwin Open File Description locks (F_OFD_SETLK / F_OFD_SETLKW /
// F_OFD_SETLKWTIMEOUT) for safe concurrent multi-agent access to .rewit stores.
package flock

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	sysFcntl          = 92
	fOfdSetLk         = 90
	fOfdSetLkW        = 91
	fOfdSetLkWTimeout = 93
)

// ErrLockTimeout is returned when an OFD lock cannot be acquired within the requested timeout.
var ErrLockTimeout = errors.New("flock: timed out waiting for OFD lock")

// flockTimeout matches Darwin struct flocktimeout (<sys/fcntl.h>).
type flockTimeout struct {
	Fl      unix.Flock_t
	Timeout unix.Timespec
}

// WithLock acquires an exclusive OFD lock on lockPath, executes fn, and releases the lock.
func WithLock(lockPath string, fn func() error) error {
	return withOFDLock(lockPath, unix.F_WRLCK, -1, fn)
}

// WithRLock acquires a shared OFD lock on lockPath, executes fn, and releases the lock.
func WithRLock(lockPath string, fn func() error) error {
	return withOFDLock(lockPath, unix.F_RDLCK, -1, fn)
}

// WithLockTimeout acquires an exclusive OFD lock on lockPath waiting at most timeout.
// Returns ErrLockTimeout if the lock is held by another open file description.
func WithLockTimeout(lockPath string, timeout time.Duration, fn func() error) error {
	if timeout < 0 {
		timeout = 0
	}
	return withOFDLock(lockPath, unix.F_WRLCK, timeout, fn)
}

// WithRLockTimeout acquires a shared OFD lock on lockPath waiting at most timeout.
// Returns ErrLockTimeout if an incompatible lock is held.
func WithRLockTimeout(lockPath string, timeout time.Duration, fn func() error) error {
	if timeout < 0 {
		timeout = 0
	}
	return withOFDLock(lockPath, unix.F_RDLCK, timeout, fn)
}

// TryWithLock attempts a non-blocking exclusive OFD lock on lockPath.
// Returns (false, nil) if the lock is currently held elsewhere.
func TryWithLock(lockPath string, fn func() error) (bool, error) {
	err := withOFDLock(lockPath, unix.F_WRLCK, 0, fn)
	if errors.Is(err, ErrLockTimeout) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func withOFDLock(lockPath string, lockType int16, timeout time.Duration, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("flock: create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("flock: open lock file %s: %w", lockPath, err)
	}
	defer f.Close()

	fd := f.Fd()
	fl := unix.Flock_t{
		Start:  0,
		Len:    0,
		Pid:    0,
		Type:   lockType,
		Whence: io.SeekStart,
	}

	if err := acquireOFD(fd, &fl, timeout); err != nil {
		if errors.Is(err, ErrLockTimeout) {
			return fmt.Errorf("%w: %s", ErrLockTimeout, lockPath)
		}
		return fmt.Errorf("flock: acquire OFD %s: %w", lockPath, err)
	}
	defer func() {
		unlck := unix.Flock_t{
			Start:  0,
			Len:    0,
			Pid:    0,
			Type:   unix.F_UNLCK,
			Whence: io.SeekStart,
		}
		_, _, _ = unix.Syscall(sysFcntl, fd, uintptr(fOfdSetLk), uintptr(unsafe.Pointer(&unlck)))
	}()

	return fn()
}

func acquireOFD(fd uintptr, fl *unix.Flock_t, timeout time.Duration) error {
	for {
		var errno unix.Errno
		switch {
		case timeout < 0:
			// Blocking indefinitely via F_OFD_SETLKW.
			_, _, errno = unix.Syscall(sysFcntl, fd, uintptr(fOfdSetLkW), uintptr(unsafe.Pointer(fl)))
		case timeout == 0:
			// WHY: XNU F_OFD_SETLKWTIMEOUT treats {0, 0} as an indefinite wait,
			// so non-blocking / zero-timeout acquisition must use F_OFD_SETLK.
			_, _, errno = unix.Syscall(sysFcntl, fd, uintptr(fOfdSetLk), uintptr(unsafe.Pointer(fl)))
		default:
			flt := flockTimeout{
				Fl:      *fl,
				Timeout: unix.NsecToTimespec(timeout.Nanoseconds()),
			}
			_, _, errno = unix.Syscall(sysFcntl, fd, uintptr(fOfdSetLkWTimeout), uintptr(unsafe.Pointer(&flt)))
		}
		if errno == 0 {
			return nil
		}
		if errno == unix.EINTR {
			continue
		}
		if errno == unix.ETIMEDOUT || errno == unix.EAGAIN || errno == unix.EACCES {
			return ErrLockTimeout
		}
		return errno
	}
}
