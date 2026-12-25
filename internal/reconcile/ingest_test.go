package reconcile

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestIngestBuffer_DedupOverlapAndKqueueTimer(t *testing.T) {
	var mu sync.Mutex
	var flushed []IngestWindow

	buf := NewIngestBuffer(IngestConfig{
		EventCountThreshold: 2,
		OverlapEventCount:   1,
		IdleDuration:        40 * time.Millisecond,
	}, func(w IngestWindow) {
		mu.Lock()
		flushed = append(flushed, w)
		mu.Unlock()
	})

	// Dedup same event_id
	if !buf.Ingest(IngestEvent{EventID: "e1", Scope: "main", StreamID: "s1", Payload: "one"}) {
		t.Fatalf("expected e1 accepted")
	}
	if buf.Ingest(IngestEvent{EventID: "e1", Scope: "main", StreamID: "s1", Payload: "dup"}) {
		t.Fatalf("expected duplicate e1 rejected")
	}
	if !buf.Ingest(IngestEvent{EventID: "e2", Scope: "main", StreamID: "s1", Payload: "two"}) {
		t.Fatalf("expected e2 accepted")
	}

	mu.Lock()
	if len(flushed) != 1 || flushed[0].Reason != "event_count" || len(flushed[0].Events) != 2 {
		t.Fatalf("unexpected first flush: %+v", flushed)
	}
	mu.Unlock()

	// Next event e3 should NOT trigger event_count immediately (overlap e2 does NOT count toward threshold).
	buf.Ingest(IngestEvent{EventID: "e3", Scope: "main", StreamID: "s1", Payload: "three"})
	mu.Lock()
	if len(flushed) != 1 {
		t.Fatalf("overlap must not count toward event_count threshold")
	}
	mu.Unlock()

	// Drive idle flush via XNU kqueue EVFILT_TIMER.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	go func() { _ = buf.RunKqueueTimerLoop(ctx, 20*time.Millisecond) }()

	deadline := time.Now().Add(180 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(flushed)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(flushed) != 2 || flushed[1].Reason != "idle" {
		t.Fatalf("expected second flush via idle kqueue timer, got %+v", flushed)
	}
	// Overlap event e2 + fresh event e3 = 2 events in window 2.
	if len(flushed[1].Events) != 2 || flushed[1].Events[0].EventID != "e2" || flushed[1].Events[1].EventID != "e3" {
		t.Fatalf("expected overlap [e2, e3], got %+v", flushed[1].Events)
	}
}

func TestPlanCompaction_NonDestructiveRetention(t *testing.T) {
	evs := []IngestEvent{
		{EventID: "e1", Tokens: 40},
		{EventID: "e2", Tokens: 40},
		{EventID: "e3", Tokens: 40},
		{EventID: "e4", Tokens: 40},
	}
	plan := PlanCompaction(evs, 100, 2)
	if !plan.ShouldCompact || len(plan.ToCompact) != 2 || len(plan.Retained) != 2 {
		t.Fatalf("unexpected compaction plan: %+v", plan)
	}
	if plan.Retained[0].EventID != "e3" || plan.Retained[1].EventID != "e4" {
		t.Fatalf("tail retention mismatch: %+v", plan.Retained)
	}
}

func TestServeHookSocket_VerifiesLocalPeerPID(t *testing.T) {
	sockPath := filepath.Join(os.TempDir(), "rewit-hook-peer.sock")
	_ = os.Remove(sockPath)
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	gotCh := make(chan IngestWindow, 1)
	buf := NewIngestBuffer(IngestConfig{EventCountThreshold: 1}, func(w IngestWindow) {
		gotCh <- w
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = ServeHookSocket(ctx, sockPath, buf) }()

	// Wait briefly for socket listener.
	var conn *net.UnixConn
	var err error
	for i := 0; i < 20; i++ {
		conn, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial hook socket: %v", err)
	}
	defer conn.Close()

	payload, _ := json.Marshal(IngestEvent{EventID: "sock1", Scope: "main", StreamID: "hook", Payload: "hello"})
	if _, err := conn.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write hook event: %v", err)
	}

	select {
	case w := <-gotCh:
		if len(w.Events) != 1 || w.Events[0].PeerPID != os.Getpid() {
			t.Fatalf("expected PeerPID=%d, got %+v", os.Getpid(), w.Events)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for hook socket event")
	}
}
