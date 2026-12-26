//go:build darwin

package xnu

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	cfStringEncodingUTF8           uint32 = 0x08000100
	fsEventStreamEventIDSinceNow   uint64 = ^uint64(0)
	fsEventStreamCreateFlagNoDefer uint32 = 0x00000002
	fsEventStreamCreateFlagFile    uint32 = 0x00000010
)

var (
	fseventsOnce sync.Once
	fseventsErr  error

	fnCFStringCreateWithCString func(alloc uintptr, cStr *byte, encoding uint32) uintptr
	fnCFArrayCreate             func(alloc uintptr, values *uintptr, numValues int, callbacks uintptr) uintptr
	fnCFRelease                 func(cf uintptr)

	fnFSEventStreamCreate           func(alloc uintptr, cb uintptr, ctx uintptr, paths uintptr, sinceWhen uint64, latency float64, flags uint32) uintptr
	fnFSEventStreamSetDispatchQueue func(stream uintptr, queue uintptr)
	fnFSEventStreamStart            func(stream uintptr) uint8
	fnFSEventStreamStop             func(stream uintptr)
	fnFSEventStreamInvalidate       func(stream uintptr)
	fnFSEventStreamRelease          func(stream uintptr)

	fnDispatchQueueCreate func(label *byte, attr uintptr) uintptr
	fnDispatchRelease     func(obj uintptr)

	fsCallbackPtr uintptr

	fsWatchersMu sync.RWMutex
	fsWatchers   = make(map[uintptr]*FSEventsWatcher)
)

func initFSEvents() error {
	fseventsOnce.Do(func() {
		cfLib, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fseventsErr = fmt.Errorf("xnu: dlopen CoreFoundation: %w", err)
			return
		}
		csLib, err := purego.Dlopen("/System/Library/Frameworks/CoreServices.framework/CoreServices", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fseventsErr = fmt.Errorf("xnu: dlopen CoreServices: %w", err)
			return
		}
		sysLib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fseventsErr = fmt.Errorf("xnu: dlopen libSystem: %w", err)
			return
		}

		purego.RegisterLibFunc(&fnCFStringCreateWithCString, cfLib, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&fnCFArrayCreate, cfLib, "CFArrayCreate")
		purego.RegisterLibFunc(&fnCFRelease, cfLib, "CFRelease")

		purego.RegisterLibFunc(&fnFSEventStreamCreate, csLib, "FSEventStreamCreate")
		purego.RegisterLibFunc(&fnFSEventStreamSetDispatchQueue, csLib, "FSEventStreamSetDispatchQueue")
		purego.RegisterLibFunc(&fnFSEventStreamStart, csLib, "FSEventStreamStart")
		purego.RegisterLibFunc(&fnFSEventStreamStop, csLib, "FSEventStreamStop")
		purego.RegisterLibFunc(&fnFSEventStreamInvalidate, csLib, "FSEventStreamInvalidate")
		purego.RegisterLibFunc(&fnFSEventStreamRelease, csLib, "FSEventStreamRelease")

		purego.RegisterLibFunc(&fnDispatchQueueCreate, sysLib, "dispatch_queue_create")
		purego.RegisterLibFunc(&fnDispatchRelease, sysLib, "dispatch_release")

		fsCallbackPtr = purego.NewCallback(fseventsCallback)
	})
	return fseventsErr
}

func fseventsCallback(streamRef, _clientInfo, numEvents, _eventPaths, _eventFlags, _eventIDs uintptr) uintptr {
	if numEvents == 0 {
		return 0
	}
	fsWatchersMu.RLock()
	w := fsWatchers[streamRef]
	fsWatchersMu.RUnlock()
	if w != nil {
		select {
		case w.events <- struct{}{}:
		default:
		}
	}
	return 0
}

// FSEventsWatcher monitors one or more directory subtrees recursively using
// macOS CoreServices FSEvents via zero-CGO purego dynamic bindings, requiring
// zero per-directory VNODE file descriptors.
type FSEventsWatcher struct {
	mu     sync.Mutex
	stream uintptr
	queue  uintptr
	events chan struct{}
	closed bool
}

// NewFSEventsWatcher starts a recursive macOS FSEvents stream for paths with
// coalescing latency (defaults to 50ms when <= 0).
func NewFSEventsWatcher(paths []string, latency time.Duration) (*FSEventsWatcher, error) {
	if len(paths) == 0 {
		return nil, errors.New("xnu: fsevents requires at least one path")
	}
	if err := initFSEvents(); err != nil {
		return nil, err
	}
	if latency <= 0 {
		latency = 50 * time.Millisecond
	}

	cfStrings := make([]uintptr, 0, len(paths))
	releaseStrings := func() {
		for _, s := range cfStrings {
			if s != 0 {
				fnCFRelease(s)
			}
		}
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			releaseStrings()
			return nil, fmt.Errorf("xnu: fsevents abs path %s: %w", p, err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		cstr, err := unix.BytePtrFromString(abs)
		if err != nil {
			releaseStrings()
			return nil, err
		}
		cfStr := fnCFStringCreateWithCString(0, cstr, cfStringEncodingUTF8)
		if cfStr == 0 {
			releaseStrings()
			return nil, fmt.Errorf("xnu: CFStringCreateWithCString failed for %s", abs)
		}
		cfStrings = append(cfStrings, cfStr)
	}

	cfArr := fnCFArrayCreate(0, &cfStrings[0], len(cfStrings), 0)
	if cfArr == 0 {
		releaseStrings()
		return nil, errors.New("xnu: CFArrayCreate failed")
	}

	flags := fsEventStreamCreateFlagNoDefer | fsEventStreamCreateFlagFile
	stream := fnFSEventStreamCreate(
		0,
		fsCallbackPtr,
		0,
		cfArr,
		fsEventStreamEventIDSinceNow,
		latency.Seconds(),
		flags,
	)
	fnCFRelease(cfArr)
	releaseStrings()
	if stream == 0 {
		return nil, errors.New("xnu: FSEventStreamCreate returned nil")
	}

	label, _ := unix.BytePtrFromString("com.rewit.fsevents")
	queue := fnDispatchQueueCreate(label, 0)
	if queue == 0 {
		fnFSEventStreamRelease(stream)
		return nil, errors.New("xnu: dispatch_queue_create returned nil")
	}

	w := &FSEventsWatcher{
		stream: stream,
		queue:  queue,
		events: make(chan struct{}, 1),
	}

	fsWatchersMu.Lock()
	fsWatchers[stream] = w
	fsWatchersMu.Unlock()

	fnFSEventStreamSetDispatchQueue(stream, queue)
	if fnFSEventStreamStart(stream) == 0 {
		fsWatchersMu.Lock()
		delete(fsWatchers, stream)
		fsWatchersMu.Unlock()
		fnFSEventStreamInvalidate(stream)
		fnFSEventStreamRelease(stream)
		fnDispatchRelease(queue)
		return nil, errors.New("xnu: FSEventStreamStart failed")
	}
	return w, nil
}

// Events returns a coalesced edge-signal channel fired whenever any file or
// directory inside the watched subtrees changes.
func (w *FSEventsWatcher) Events() <-chan struct{} {
	return w.events
}

// Close stops and releases the FSEvents stream and its GCD dispatch queue.
func (w *FSEventsWatcher) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true

	if w.stream != 0 {
		fsWatchersMu.Lock()
		delete(fsWatchers, w.stream)
		fsWatchersMu.Unlock()

		fnFSEventStreamStop(w.stream)
		fnFSEventStreamInvalidate(w.stream)
		fnFSEventStreamRelease(w.stream)
		w.stream = 0
	}
	if w.queue != 0 {
		fnDispatchRelease(w.queue)
		w.queue = 0
	}
}
