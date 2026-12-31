//go:build darwin

package xnu

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// Darwin VFS I/O policy types and values (<sys/resource.h>).
	iopolTypeVFSAtimeUpdates             = 2
	iopolTypeVFSMaterializeDatalessFiles = 3
	iopolTypeVFSTriggerResolve           = 5

	iopolVFSAtimeUpdatesDefault     = 0
	iopolVFSAtimeUpdatesOff         = 1
	iopolMaterializeDatalessDefault = 0
	iopolMaterializeDatalessOff     = 1
	iopolVFSTriggerResolveDefault   = 0
	iopolVFSTriggerResolveOff       = 1

	// Darwin zero-TOCTOU dirfd syscall numbers and flags (<sys/syscall.h>, <sys/clonefile.h>, <sys/fcntl.h>).
	sysClonefileat = 462
	sysRenameatxNp = 488

	// CloneNoFollowAny refuses to follow any symlink component in clonefileat(2).
	CloneNoFollowAny uint32 = 0x0008
	// CloneResolveBeneath confines path resolution strictly beneath dirfd in clonefileat(2).
	CloneResolveBeneath uint32 = 0x0010

	// OResolveBeneath confines openat(2) resolution strictly beneath dirfd.
	OResolveBeneath int = 0x00001000
	// ONoFollowAny refuses to follow any symlink component in openat(2).
	ONoFollowAny int = 0x20000000

	// Pure kqueue system event filters (<sys/event.h>, <sys/mount.h>, bsd/sys/event_private.h).
	// WHY: On macOS 27+, EVFILT_VM (-12) returns ENOTSUP for unentitled processes,
	// whereas EVFILT_MEMORYSTATUS (-14) delivers memory pressure notifications at L0.
	evfiltFS           int16 = -9
	evfiltMemoryStatus int16 = -14

	// VQMount and VQUnmount indicate volume mount/unmount events on EVFILT_FS.
	VQMount   uint32 = 0x0008
	VQUnmount uint32 = 0x0010

	// EVFILT_MEMORYSTATUS flags (bsd/sys/event_private.h).
	NoteMemoryStatusPressureNormal   uint32 = 0x00000001
	NoteMemoryStatusPressureWarn     uint32 = 0x00000002
	NoteMemoryStatusPressureCritical uint32 = 0x00000004
	NoteMemoryStatusLowSwap          uint32 = 0x00000008
)

// EvfiltMemoryStatus exposes the Darwin EVFILT_MEMORYSTATUS (-14) kqueue filter.
const EvfiltMemoryStatus int16 = evfiltMemoryStatus

func setIOPolicyProcess(ioType, policy int32) error {
	param := iopolParam{
		Scope:  iopolScopeProcess,
		IOType: ioType,
		Policy: policy,
	}
	_, _, errno := unix.Syscall(
		sysIopolicysys,
		uintptr(iopolCmdSet),
		uintptr(unsafe.Pointer(&param)),
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// SetMaterializeDataless disables (when disable=true) or restores default
// iCloud/dataless file hydration for the current process via setiopolicy_np.
func SetMaterializeDataless(disable bool) error {
	pol := int32(iopolMaterializeDatalessDefault)
	if disable {
		pol = iopolMaterializeDatalessOff
	}
	if err := setIOPolicyProcess(iopolTypeVFSMaterializeDatalessFiles, pol); err != nil {
		return fmt.Errorf("xnu: setiopolicy_np(MATERIALIZE_DATALESS_FILES=%d): %w", pol, err)
	}
	return nil
}

// SetTriggerResolve disables (when disable=true) or restores default autofs/trigger
// mount resolution for the current process via setiopolicy_np.
func SetTriggerResolve(disable bool) error {
	pol := int32(iopolVFSTriggerResolveDefault)
	if disable {
		pol = iopolVFSTriggerResolveOff
	}
	if err := setIOPolicyProcess(iopolTypeVFSTriggerResolve, pol); err != nil {
		return fmt.Errorf("xnu: setiopolicy_np(TRIGGER_RESOLVE=%d): %w", pol, err)
	}
	return nil
}

// SetAtimeUpdates disables (when disable=true) or restores default VFS atime
// metadata writebacks for the current process via setiopolicy_np.
func SetAtimeUpdates(disable bool) error {
	pol := int32(iopolVFSAtimeUpdatesDefault)
	if disable {
		pol = iopolVFSAtimeUpdatesOff
	}
	if err := setIOPolicyProcess(iopolTypeVFSAtimeUpdates, pol); err != nil {
		return fmt.Errorf("xnu: setiopolicy_np(ATIME_UPDATES=%d): %w", pol, err)
	}
	return nil
}

var (
	scanPolicyMu       sync.Mutex
	scanPolicyRefCount int
)

// ApplyScanIOPolicy enables safe high-throughput workspace scanning policies
// (disable dataless cloud hydration, disable autofs trigger mounts, disable atime
// metadata writebacks) using a reference-counted process-wide guard.
// WHY: Go goroutines migrate across OS threads, so process-scoped refcounted
// IOPOL guards avoid leaking thread-local state or clobbering concurrent scans.
func ApplyScanIOPolicy() (restore func(), err error) {
	scanPolicyMu.Lock()
	defer scanPolicyMu.Unlock()

	if scanPolicyRefCount == 0 {
		if err := SetMaterializeDataless(true); err != nil {
			return nil, err
		}
		if err := SetTriggerResolve(true); err != nil {
			_ = SetMaterializeDataless(false)
			return nil, err
		}
		if err := SetAtimeUpdates(true); err != nil {
			_ = SetTriggerResolve(false)
			_ = SetMaterializeDataless(false)
			return nil, err
		}
	}
	scanPolicyRefCount++

	var once sync.Once
	return func() {
		once.Do(func() {
			scanPolicyMu.Lock()
			defer scanPolicyMu.Unlock()
			if scanPolicyRefCount > 0 {
				scanPolicyRefCount--
			}
			if scanPolicyRefCount == 0 {
				_ = SetAtimeUpdates(false)
				_ = SetTriggerResolve(false)
				_ = SetMaterializeDataless(false)
			}
		})
	}, nil
}

// OpenDirConfined opens path as a directory file descriptor with O_CLOEXEC.
func OpenDirConfined(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("xnu: open dir %s: %w", path, err)
	}
	return fd, nil
}

// OpenAtBeneath opens rel strictly beneath dirfd without following any symlink
// components (O_RESOLVE_BENEATH | O_NOFOLLOW_ANY | O_CLOEXEC).
func OpenAtBeneath(dirfd int, rel string, flags int, perm uint32) (int, error) {
	fd, err := unix.Openat(dirfd, rel, flags|OResolveBeneath|ONoFollowAny|unix.O_CLOEXEC, perm)
	if err != nil {
		return -1, fmt.Errorf("xnu: openat(beneath) %s: %w", rel, err)
	}
	return fd, nil
}

// OpenFileBeneath opens a regular file strictly beneath dirfd and wraps it in *os.File.
func OpenFileBeneath(dirfd int, rel string, flags int, perm uint32) (*os.File, error) {
	fd, err := OpenAtBeneath(dirfd, rel, flags, perm)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}

// ClonefileAt invokes Darwin clonefileat(2) using dirfd-relative paths.
// When flags is 0, it defaults to CLONE_NOFOLLOW_ANY | CLONE_RESOLVE_BENEATH.
func ClonefileAt(srcDirFD int, srcRel string, dstDirFD int, dstRel string, flags uint32) error {
	if flags == 0 {
		flags = CloneNoFollowAny | CloneResolveBeneath
	}
	srcPtr, err := unix.BytePtrFromString(srcRel)
	if err != nil {
		return err
	}
	dstPtr, err := unix.BytePtrFromString(dstRel)
	if err != nil {
		return err
	}
	_, _, errno := unix.Syscall6(
		sysClonefileat,
		uintptr(srcDirFD),
		uintptr(unsafe.Pointer(srcPtr)),
		uintptr(dstDirFD),
		uintptr(unsafe.Pointer(dstPtr)),
		uintptr(flags),
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// RenameAtX invokes Darwin renameatx_np(2) for dirfd-relative atomic renames
// (e.g. RENAME_SWAP, RENAME_EXCL).
func RenameAtX(fromDirFD int, fromRel string, toDirFD int, toRel string, flags uint32) error {
	fromPtr, err := unix.BytePtrFromString(fromRel)
	if err != nil {
		return err
	}
	toPtr, err := unix.BytePtrFromString(toRel)
	if err != nil {
		return err
	}
	_, _, errno := unix.Syscall6(
		sysRenameatxNp,
		uintptr(fromDirFD),
		uintptr(unsafe.Pointer(fromPtr)),
		uintptr(toDirFD),
		uintptr(unsafe.Pointer(toPtr)),
		uintptr(flags),
		0,
	)
	if errno != 0 {
		return fmt.Errorf("xnu: renameatx_np %s -> %s: %w", fromRel, toRel, errno)
	}
	return nil
}

// MkdirAllAtBeneath ensures every component of cleanRel exists as a real directory
// strictly beneath rootFD, returning an open directory fd for the final directory.
// Callers must close the returned fd when it differs from rootFD (or check cleanRel == ".").
func MkdirAllAtBeneath(rootFD int, cleanRel string, perm uint32) (int, bool, error) {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(cleanRel)))
	if clean == "." || clean == "" {
		return rootFD, false, nil
	}
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return -1, false, fmt.Errorf("xnu: invalid relative dir %q", cleanRel)
	}
	parts := strings.Split(clean, "/")
	curFD := rootFD
	owned := false
	closeCur := func() {
		if owned && curFD >= 0 {
			_ = unix.Close(curFD)
		}
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if err := unix.Mkdirat(curFD, part, perm); err != nil && !errors.Is(err, unix.EEXIST) {
			closeCur()
			return -1, false, fmt.Errorf("xnu: mkdirat %s: %w", part, err)
		}
		nextFD, err := OpenAtBeneath(curFD, part, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			closeCur()
			return -1, false, err
		}
		closeCur()
		curFD = nextFD
		owned = true
	}
	return curFD, owned, nil
}

// UnlinkAtBeneath removes a single entry (file, symlink, or empty dir) strictly
// beneath dirfd without following symlinks.
func UnlinkAtBeneath(dirfd int, name string, isDir bool) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("xnu: invalid single-component name %q", name)
	}
	flags := 0
	if isDir {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(dirfd, name, flags); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("xnu: unlinkat %s: %w", name, err)
	}
	return nil
}

// SystemEventKind classifies kernel events delivered by SystemEventWatcher.
type SystemEventKind string

const (
	// SystemEventFS indicates a filesystem mount/unmount event (EVFILT_FS).
	SystemEventFS SystemEventKind = "fs"
	// SystemEventVM indicates a virtual memory pressure event (EVFILT_VM).
	SystemEventVM SystemEventKind = "vm"
)

// SystemEvent describes a kernel-level filesystem or memory pressure notification.
type SystemEvent struct {
	Kind   SystemEventKind
	Fflags uint32
}

// IsUnmount reports whether an FS event indicates a volume unmount (VQ_UNMOUNT).
func (e SystemEvent) IsUnmount() bool {
	return e.Kind == SystemEventFS && e.Fflags&VQUnmount != 0
}

// IsMount reports whether an FS event indicates a volume mount (VQ_MOUNT).
func (e SystemEvent) IsMount() bool {
	return e.Kind == SystemEventFS && e.Fflags&VQMount != 0
}

// IsMemoryPressure reports whether a VM/memorystatus event indicates kernel memory pressure.
func (e SystemEvent) IsMemoryPressure() bool {
	return e.Kind == SystemEventVM && e.Fflags&(NoteMemoryStatusPressureWarn|NoteMemoryStatusPressureCritical|NoteMemoryStatusLowSwap) != 0
}

// SystemEventWatcher monitors Darwin EVFILT_FS (mount/unmount) and EVFILT_VM
// (memory pressure) using pure kqueue with zero GCD or CoreServices dependencies.
type SystemEventWatcher struct {
	mu     sync.Mutex
	kq     int
	events chan SystemEvent
	done   chan struct{}
	closed bool
}

const sysWatcherWakeIdent = 0x52575359 // "RWSY"

// NewSystemEventWatcher starts a pure-kqueue watcher for EVFILT_FS and EVFILT_VM.
func NewSystemEventWatcher() (*SystemEventWatcher, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("xnu: kqueue for system events: %w", err)
	}
	if _, err := unix.FcntlInt(uintptr(kq), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		_ = unix.Close(kq)
		return nil, fmt.Errorf("xnu: set FD_CLOEXEC on system kqueue: %w", err)
	}

	changes := []unix.Kevent_t{
		{
			Ident:  sysWatcherWakeIdent,
			Filter: unix.EVFILT_USER,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
		},
		{
			Ident:  0,
			Filter: evfiltFS,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
			Fflags: VQMount | VQUnmount,
		},
		{
			Ident:  0,
			Filter: evfiltMemoryStatus,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
			Fflags: NoteMemoryStatusPressureWarn | NoteMemoryStatusPressureCritical | NoteMemoryStatusLowSwap,
		},
	}
	if _, err := unix.Kevent(kq, changes, nil, nil); err != nil {
		_ = unix.Close(kq)
		return nil, fmt.Errorf("xnu: register EVFILT_FS/EVFILT_MEMORYSTATUS: %w", err)
	}

	w := &SystemEventWatcher{
		kq:     kq,
		events: make(chan SystemEvent, 16),
		done:   make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

// Events returns the channel delivering kernel FS/VM events.
func (w *SystemEventWatcher) Events() <-chan SystemEvent {
	return w.events
}

func (w *SystemEventWatcher) loop() {
	defer close(w.done)
	defer close(w.events)
	evs := make([]unix.Kevent_t, 8)
	for {
		n, err := unix.Kevent(w.kq, nil, evs, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		for i := 0; i < n; i++ {
			ev := evs[i]
			if ev.Filter == unix.EVFILT_USER && ev.Ident == sysWatcherWakeIdent {
				return
			}
			switch ev.Filter {
			case evfiltFS:
				select {
				case w.events <- SystemEvent{Kind: SystemEventFS, Fflags: ev.Fflags}:
				default:
				}
			case evfiltMemoryStatus:
				select {
				case w.events <- SystemEvent{Kind: SystemEventVM, Fflags: ev.Fflags}:
				default:
				}
			}
		}
	}
}

// Close stops the watcher and releases its kqueue descriptor.
func (w *SystemEventWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	kq := w.kq
	if kq > 0 {
		wake := []unix.Kevent_t{{
			Ident:  sysWatcherWakeIdent,
			Filter: unix.EVFILT_USER,
			Fflags: unix.NOTE_TRIGGER,
		}}
		_, _ = unix.Kevent(kq, wake, nil, nil)
	}
	w.mu.Unlock()

	<-w.done
	if kq > 0 {
		return unix.Close(kq)
	}
	return nil
}
