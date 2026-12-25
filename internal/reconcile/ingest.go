package reconcile

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"rewit/internal/xnu"
)

// IngestEvent represents a single deduplicated event entering continuous ingestion.
type IngestEvent struct {
	EventID   string         `json:"event_id"`
	Scope     string         `json:"scope"`
	StreamID  string         `json:"stream_id"`
	Branch    string         `json:"branch,omitempty"`
	Payload   string         `json:"payload"`
	Tokens    int            `json:"tokens,omitempty"`
	PeerPID   int            `json:"peer_pid,omitempty"` // kernel-verified via LOCAL_PEERPID
	Timestamp time.Time      `json:"timestamp"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// IngestConfig configures composite flush triggers and overlap continuity
// (mirroring Vertex AI Memory Bank IngestEvents).
type IngestConfig struct {
	EventCountThreshold int
	OverlapEventCount   int
	IdleDuration        time.Duration
	FixedInterval       time.Duration
}

// IngestWindow is a flushed batch of events for one (scope, stream_id) buffer.
type IngestWindow struct {
	Scope     string        `json:"scope"`
	StreamID  string        `json:"stream_id"`
	Reason    string        `json:"reason"` // "event_count" | "idle" | "interval" | "force_flush"
	Events    []IngestEvent `json:"events"`
	FlushedAt time.Time     `json:"flushed_at"`
}

type streamState struct {
	scope     string
	streamID  string
	overlap   []IngestEvent
	fresh     []IngestEvent
	seenIDs   map[string]bool
	lastEvent time.Time
	lastFlush time.Time
}

// IngestBuffer buffers events per (scope, stream_id), deduplicates by event_id,
// preserves overlap_event_count across windows without counting overlap toward
// the flush threshold, and supports XNU kqueue EVFILT_TIMER + EVFILT_USER triggers.
type IngestBuffer struct {
	mu      sync.Mutex
	cfg     IngestConfig
	streams map[string]*streamState
	onFlush func(IngestWindow)
}

// NewIngestBuffer creates an IngestBuffer with the given config and flush callback.
func NewIngestBuffer(cfg IngestConfig, onFlush func(IngestWindow)) *IngestBuffer {
	if cfg.EventCountThreshold <= 0 {
		cfg.EventCountThreshold = 10
	}
	return &IngestBuffer{
		cfg:     cfg,
		streams: make(map[string]*streamState),
		onFlush: onFlush,
	}
}

// Ingest adds ev into its (scope, stream_id) buffer, deduplicating by event_id.
// Returns true if the event was newly accepted (not a duplicate).
func (b *IngestBuffer) Ingest(ev IngestEvent) bool {
	if ev.EventID == "" {
		return false
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	var toFlush *IngestWindow

	b.mu.Lock()
	key := ev.Scope + "\x00" + ev.StreamID
	st, ok := b.streams[key]
	if !ok {
		st = &streamState{
			scope:     ev.Scope,
			streamID:  ev.StreamID,
			seenIDs:   make(map[string]bool),
			lastFlush: ev.Timestamp,
		}
		b.streams[key] = st
	}
	if st.seenIDs[ev.EventID] {
		b.mu.Unlock()
		return false
	}
	st.seenIDs[ev.EventID] = true
	st.fresh = append(st.fresh, ev)
	st.lastEvent = ev.Timestamp

	// Only fresh events (not overlap events) count toward EventCountThreshold.
	if len(st.fresh) >= b.cfg.EventCountThreshold {
		w := b.drainLocked(st, "event_count", ev.Timestamp)
		toFlush = &w
	}
	b.mu.Unlock()

	if toFlush != nil && b.onFlush != nil {
		b.onFlush(*toFlush)
	}
	return true
}

// ForceFlush immediately flushes all buffers that contain fresh events.
func (b *IngestBuffer) ForceFlush(reason string) int {
	if reason == "" {
		reason = "force_flush"
	}
	now := time.Now().UTC()
	var windows []IngestWindow

	b.mu.Lock()
	for _, st := range b.streams {
		if len(st.fresh) > 0 {
			windows = append(windows, b.drainLocked(st, reason, now))
		}
	}
	b.mu.Unlock()

	for _, w := range windows {
		if b.onFlush != nil {
			b.onFlush(w)
		}
	}
	return len(windows)
}

// FlushDue flushes any buffers whose IdleDuration or FixedInterval has elapsed at now.
func (b *IngestBuffer) FlushDue(now time.Time) int {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var windows []IngestWindow

	b.mu.Lock()
	for _, st := range b.streams {
		if len(st.fresh) == 0 {
			continue
		}
		if b.cfg.IdleDuration > 0 && now.Sub(st.lastEvent) >= b.cfg.IdleDuration {
			windows = append(windows, b.drainLocked(st, "idle", now))
			continue
		}
		if b.cfg.FixedInterval > 0 && now.Sub(st.lastFlush) >= b.cfg.FixedInterval {
			windows = append(windows, b.drainLocked(st, "interval", now))
		}
	}
	b.mu.Unlock()

	for _, w := range windows {
		if b.onFlush != nil {
			b.onFlush(w)
		}
	}
	return len(windows)
}

func (b *IngestBuffer) drainLocked(st *streamState, reason string, now time.Time) IngestWindow {
	combined := make([]IngestEvent, 0, len(st.overlap)+len(st.fresh))
	combined = append(combined, st.overlap...)
	combined = append(combined, st.fresh...)

	var nextOverlap []IngestEvent
	if b.cfg.OverlapEventCount > 0 && len(combined) > 0 {
		n := b.cfg.OverlapEventCount
		if n > len(combined) {
			n = len(combined)
		}
		nextOverlap = make([]IngestEvent, n)
		copy(nextOverlap, combined[len(combined)-n:])
	}
	st.overlap = nextOverlap
	st.fresh = nil
	st.lastFlush = now

	return IngestWindow{
		Scope:     st.scope,
		StreamID:  st.streamID,
		Reason:    reason,
		Events:    combined,
		FlushedAt: now,
	}
}

// RunKqueueTimerLoop drives periodic FlushDue using a single XNU kqueue
// EVFILT_TIMER + EVFILT_USER (0% CPU idle) until ctx is cancelled.
func (b *IngestBuffer) RunKqueueTimerLoop(ctx context.Context, tick time.Duration) error {
	if tick <= 0 {
		tick = 50 * time.Millisecond
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return fmt.Errorf("reconcile: ingest kqueue: %w", err)
	}
	defer func() { _ = unix.Close(kq) }()

	const (
		timerID uint64 = 10
		stopID  uint64 = 11
	)
	setup := []unix.Kevent_t{
		{
			Ident:  timerID,
			Filter: unix.EVFILT_TIMER,
			Flags:  unix.EV_ADD | unix.EV_ENABLE,
			Data:   tick.Milliseconds(),
		},
		{
			Ident:  stopID,
			Filter: unix.EVFILT_USER,
			Flags:  unix.EV_ADD | unix.EV_CLEAR,
		},
	}
	if _, err := unix.Kevent(kq, setup, nil, nil); err != nil {
		return fmt.Errorf("reconcile: register ingest kqueue timer: %w", err)
	}

	go func() {
		<-ctx.Done()
		ev := []unix.Kevent_t{{
			Ident:  stopID,
			Filter: unix.EVFILT_USER,
			Fflags: unix.NOTE_TRIGGER,
		}}
		_, _ = unix.Kevent(kq, ev, nil, nil)
	}()

	events := make([]unix.Kevent_t, 4)
	for {
		n, err := unix.Kevent(kq, nil, events, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil
		}
		for i := 0; i < n; i++ {
			if events[i].Filter == unix.EVFILT_USER && events[i].Ident == stopID {
				return nil
			}
			if events[i].Filter == unix.EVFILT_TIMER && events[i].Ident == timerID {
				b.FlushDue(time.Now().UTC())
			}
		}
	}
}

// CompactionPlan partitions an event slice for ADK non-destructive token-based compaction:
// ToCompact is summarized into a compaction event while Retained preserves the tail verbatim.
type CompactionPlan struct {
	ShouldCompact bool          `json:"should_compact"`
	TotalTokens   int           `json:"total_tokens"`
	ToCompact     []IngestEvent `json:"to_compact,omitempty"`
	Retained      []IngestEvent `json:"retained,omitempty"`
}

// PlanCompaction implements non-destructive token_threshold + event_retention_size compaction.
func PlanCompaction(events []IngestEvent, tokenThreshold, eventRetentionSize int) CompactionPlan {
	total := 0
	for _, ev := range events {
		tok := ev.Tokens
		if tok <= 0 {
			tok = len(ev.Payload)/4 + 1
		}
		total += tok
	}
	if tokenThreshold <= 0 || total < tokenThreshold || len(events) <= eventRetentionSize {
		return CompactionPlan{
			ShouldCompact: false,
			TotalTokens:   total,
			Retained:      events,
		}
	}
	if eventRetentionSize < 0 {
		eventRetentionSize = 0
	}
	split := len(events) - eventRetentionSize
	return CompactionPlan{
		ShouldCompact: true,
		TotalTokens:   total,
		ToCompact:     events[:split],
		Retained:      events[split:],
	}
}

// ServeHookSocket listens on an AF_UNIX socket, verifies each client's PID via
// XNU LOCAL_PEERPID, and feeds decoded JSON IngestEvents into buf.
func ServeHookSocket(ctx context.Context, sockPath string, buf *IngestBuffer) error {
	_ = os.Remove(sockPath)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		return fmt.Errorf("reconcile: listen hook socket %s: %w", sockPath, err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func(c *net.UnixConn) {
			defer c.Close()
			peerPID, _ := xnu.PeerPID(c)
			sc := bufio.NewScanner(c)
			sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
			for sc.Scan() {
				var ev IngestEvent
				if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
					continue
				}
				ev.PeerPID = peerPID
				buf.Ingest(ev)
			}
		}(conn)
	}
}
