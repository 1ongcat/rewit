package reconcile

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"rewit/internal/busv2"
	"rewit/internal/snapshot"
	"rewit/internal/xnu"
)

// WatchOptions configures the Edge-triggered (kqueue / FSEvents / aapl_gate) +
// Level-triggered + Precise Deadline reconciliation loop.
type WatchOptions struct {
	Converge     Options
	Debounce     time.Duration // defaults to DefaultDebounce (500ms)
	GateSocket   string        // optional aapl_gate.sock path; when set, replaces local watcher
	UseFSEvents  bool          // when true (and GateSocket is empty), uses Apple FSEvents for recursive watching
	HookSocket   string        // optional AF_UNIX socket for LOCAL_PEERPID-verified IngestEvents
	IngestConfig IngestConfig  // batching/overlap config when HookSocket is set
	OnConverge   func(rep Report, err error)
}

// Watch runs an Edge-triggered kqueue VNODE watcher paired with Level-triggered
// Converge passes and a single precise deadline timer (zero polling).
// It blocks until ctx is canceled.
func Watch(ctx context.Context, opts WatchOptions) error {
	ws := strings.TrimSpace(opts.Converge.Workspace)
	if ws == "" {
		ws = "."
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return fmt.Errorf("reconcile: resolve workspace: %w", err)
	}
	opts.Converge.Workspace = absWS

	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = DefaultDebounce
	}

	if guard, err := busv2.RegisterNode(busv2.ServiceRecord{
		ServiceName:  "rewit",
		Capabilities: []string{"causal_reconcile", "cow_snapshot", "first_divergence"},
		Topics:       []string{"rewit.converge.*", "rewit.divergence.*"},
		Endpoint: busv2.ServiceEndpoint{
			Kind:   "in_memory",
			NodeID: absWS,
		},
	}); err == nil {
		defer guard.Close()
	}

	edgeCh := make(chan struct{}, 1)
	var runWG sync.WaitGroup
	var kw *kqueueWatcher
	if gateSock := strings.TrimSpace(opts.GateSocket); gateSock != "" {
		runWG.Add(1)
		go func() {
			defer runWG.Done()
			RunGateEdgeLoop(ctx, gateSock, edgeCh)
		}()
		defer runWG.Wait()
	} else {
		var fsw *xnu.FSEventsWatcher
		if opts.UseFSEvents {
			fsw, _ = xnu.NewFSEventsWatcher([]string{absWS}, 50*time.Millisecond)
		}
		if fsw != nil {
			runWG.Add(1)
			go func() {
				defer runWG.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case <-fsw.Events():
						select {
						case edgeCh <- struct{}{}:
						default:
						}
					}
				}
			}()
			defer func() {
				fsw.Close()
				runWG.Wait()
			}()
		} else {
			var err error
			kw, err = newKqueueWatcher(watchTargets(absWS))
			if err != nil {
				return err
			}
			runWG.Add(1)
			go func() {
				defer runWG.Done()
				kw.Run(ctx, edgeCh)
			}()
			defer func() {
				kw.Wake()
				runWG.Wait()
				kw.Close()
			}()
		}
	}

	if hookSock := strings.TrimSpace(opts.HookSocket); hookSock != "" {
		ingestBuf := NewIngestBuffer(opts.IngestConfig, func(_ IngestWindow) {
			select {
			case edgeCh <- struct{}{}:
			default:
			}
		})
		runWG.Add(2)
		go func() {
			defer runWG.Done()
			_ = ServeHookSocket(ctx, hookSock, ingestBuf)
		}()
		go func() {
			defer runWG.Done()
			_ = ingestBuf.RunKqueueTimerLoop(ctx, time.Second)
		}()
	}

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
		deadlineTimer *time.Timer
		deadlineC     <-chan time.Time
	)
	stopTimer := func(t *time.Timer) {
		if t != nil {
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
	}
	defer func() {
		stopTimer(debounceTimer)
		stopTimer(deadlineTimer)
	}()

	armDeadline := func(next *time.Time) {
		stopTimer(deadlineTimer)
		deadlineTimer = nil
		deadlineC = nil
		if next == nil {
			return
		}
		wait := time.Until(*next)
		if wait < 10*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		deadlineTimer = time.NewTimer(wait)
		deadlineC = deadlineTimer.C
	}

	runPass := func() {
		passOpts := opts.Converge
		passOpts.Now = time.Time{} // always use live UTC time
		rep, err := Converge(ctx, passOpts)
		if opts.OnConverge != nil {
			opts.OnConverge(rep, err)
		}
		if err == nil {
			armDeadline(rep.NextDeadline)
		}
		// Refresh watched FDs in case .rewit/oplog.jsonl or claims.jsonl was created/replaced.
		if kw != nil {
			kw.Refresh(watchTargets(absWS))
		}
	}

	// Initial Level convergence on startup.
	runPass()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-edgeCh:
			// Edge event received: coalesce rapid bursts with debounce timer.
			stopTimer(debounceTimer)
			debounceTimer = time.NewTimer(debounce)
			debounceC = debounceTimer.C
		case <-debounceC:
			debounceTimer = nil
			debounceC = nil
			runPass()
		case <-deadlineC:
			deadlineTimer = nil
			deadlineC = nil
			runPass()
		}
	}
}

func watchTargets(absWS string) []string {
	storeDir := filepath.Join(absWS, snapshot.DefaultStoreDir)
	return []string{
		absWS,
		storeDir,
		filepath.Join(storeDir, "oplog.jsonl"),
		filepath.Join(storeDir, "claims.jsonl"),
		filepath.Join(storeDir, "tmp"),
		filepath.Join(absWS, ".git", "HEAD"),
	}
}

const (
	kqueueWakeIdent  uint64 = 1
	kqueueFlushIdent uint64 = 2
)

type kqueueWatcher struct {
	mu      sync.Mutex
	kq      int
	watched map[string]int // path -> fd
	closed  bool
}

func newKqueueWatcher(paths []string) (*kqueueWatcher, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("reconcile: kqueue: %w", err)
	}

	kw := &kqueueWatcher{
		kq:      kq,
		watched: make(map[string]int),
	}

	// Register EVFILT_USER events for zero-FD wakeup and force_flush triggering.
	userEvs := []unix.Kevent_t{
		{
			Ident:  kqueueWakeIdent,
			Filter: unix.EVFILT_USER,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
		},
		{
			Ident:  kqueueFlushIdent,
			Filter: unix.EVFILT_USER,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
		},
		{
			Ident:  0,
			Filter: unix.EVFILT_FS,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
			Fflags: xnu.VQMount | xnu.VQUnmount,
		},
		{
			Ident:  0,
			Filter: xnu.EvfiltMemoryStatus,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
			Fflags: xnu.NoteMemoryStatusPressureWarn | xnu.NoteMemoryStatusPressureCritical | xnu.NoteMemoryStatusLowSwap,
		},
	}
	if _, err := unix.Kevent(kq, userEvs, nil, nil); err != nil {
		kw.Close()
		return nil, fmt.Errorf("reconcile: register kqueue filters: %w", err)
	}

	kw.Refresh(paths)
	return kw, nil
}

// Refresh registers any newly existing paths and drops stale/unlinked FDs.
func (kw *kqueueWatcher) Refresh(paths []string) {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	if kw.closed {
		return
	}

	const vnodeFlags = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_RENAME | unix.NOTE_DELETE

	for _, p := range paths {
		if existingFD, ok := kw.watched[p]; ok {
			// Verify the watched FD still points to the same inode on disk.
			var fdStat, pathStat unix.Stat_t
			if unix.Fstat(existingFD, &fdStat) == nil && unix.Stat(p, &pathStat) == nil &&
				fdStat.Ino == pathStat.Ino && fdStat.Dev == pathStat.Dev {
				continue
			}
			_ = unix.Close(existingFD)
			delete(kw.watched, p)
		}

		fd, err := unix.Open(p, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		ev := []unix.Kevent_t{{
			Ident:  uint64(fd),
			Filter: unix.EVFILT_VNODE,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
			Fflags: vnodeFlags,
		}}
		if _, err := unix.Kevent(kw.kq, ev, nil, nil); err != nil {
			_ = unix.Close(fd)
			continue
		}
		kw.watched[p] = fd
	}
}

// Wake interrupts a blocking Kevent call via EVFILT_USER NOTE_TRIGGER.
func (kw *kqueueWatcher) Wake() {
	kw.mu.Lock()
	if !kw.closed && kw.kq > 0 {
		ev := []unix.Kevent_t{{
			Ident:  kqueueWakeIdent,
			Filter: unix.EVFILT_USER,
			Fflags: unix.NOTE_TRIGGER,
		}}
		_, _ = unix.Kevent(kw.kq, ev, nil, nil)
	}
	kw.mu.Unlock()
}

// TriggerForceFlush wakes the kqueue loop to emit an immediate edge signal.
func (kw *kqueueWatcher) TriggerForceFlush() {
	kw.mu.Lock()
	if !kw.closed && kw.kq > 0 {
		ev := []unix.Kevent_t{{
			Ident:  kqueueFlushIdent,
			Filter: unix.EVFILT_USER,
			Fflags: unix.NOTE_TRIGGER,
		}}
		_, _ = unix.Kevent(kw.kq, ev, nil, nil)
	}
	kw.mu.Unlock()
}

func (kw *kqueueWatcher) Run(ctx context.Context, edgeCh chan<- struct{}) {
	kw.mu.Lock()
	if kw.closed || kw.kq <= 0 {
		kw.mu.Unlock()
		return
	}
	kq := kw.kq
	kw.mu.Unlock()

	go func() {
		<-ctx.Done()
		kw.Wake()
	}()

	events := make([]unix.Kevent_t, 16)

	for {
		n, err := unix.Kevent(kq, nil, events, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		var gotEdge bool
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.Filter == unix.EVFILT_USER && ev.Ident == kqueueWakeIdent {
				return
			}
			if ev.Filter == unix.EVFILT_VNODE || ev.Filter == unix.EVFILT_FS || ev.Filter == xnu.EvfiltMemoryStatus || (ev.Filter == unix.EVFILT_USER && ev.Ident == kqueueFlushIdent) {
				gotEdge = true
			}
		}
		if gotEdge {
			select {
			case edgeCh <- struct{}{}:
			default:
			}
		}
	}
}

func (kw *kqueueWatcher) Close() {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	if kw.closed {
		return
	}
	kw.closed = true
	if kw.kq > 0 {
		ev := []unix.Kevent_t{{
			Ident:  kqueueWakeIdent,
			Filter: unix.EVFILT_USER,
			Fflags: unix.NOTE_TRIGGER,
		}}
		_, _ = unix.Kevent(kw.kq, ev, nil, nil)
	}
	for p, fd := range kw.watched {
		_ = unix.Close(fd)
		delete(kw.watched, p)
	}
	if kw.kq > 0 {
		_ = unix.Close(kw.kq)
		kw.kq = 0
	}
}
