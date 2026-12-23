package reconcile

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWatch_GateSocketTriggersConvergeAndCancelsCleanly(t *testing.T) {
	ws := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "rgate_*")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "aapl_gate.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	var (
		mu      sync.Mutex
		emitted bool
	)
	notifyCh := make(chan struct{}, 1)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				if !sc.Scan() {
					return
				}
				var req gateWaitRequest
				if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
					return
				}
				if req.Op != "wait_wake" {
					return
				}

				mu.Lock()
				already := emitted
				mu.Unlock()
				if already {
					// Simulate idle blocking until caller cancels.
					time.Sleep(500 * time.Millisecond)
					_ = json.NewEncoder(c).Encode(map[string]any{
						"ok": true,
						"result": map[string]any{
							"kind":      "wake",
							"events":    []any{},
							"next_seq":  1,
							"timed_out": true,
						},
					})
					return
				}

				<-notifyCh
				mu.Lock()
				emitted = true
				mu.Unlock()
				_ = json.NewEncoder(c).Encode(map[string]any{
					"ok": true,
					"result": map[string]any{
						"kind": "wake",
						"events": []map[string]any{
							{
								"seq": 1,
								"event": map[string]any{
									"rule_id":         "default_file_watch",
									"ts_ms":           1797987445601,
									"triggers":        []string{"vnode_changed"},
									"paths":           []string{filepath.Join(ws, "a.go")},
									"pressure":        "normal",
									"thermal":         "nominal",
									"power_source":    "ac",
									"coalesced_count": 3,
								},
							},
						},
						"next_seq":  1,
						"timed_out": false,
					},
				})
			}(conn)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		repMu   sync.Mutex
		reports []Report
	)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Watch(ctx, WatchOptions{
			Converge:   Options{Workspace: ws},
			Debounce:   20 * time.Millisecond,
			GateSocket: sockPath,
			OnConverge: func(rep Report, err error) {
				if err != nil {
					t.Errorf("OnConverge error: %v", err)
					return
				}
				repMu.Lock()
				reports = append(reports, rep)
				repMu.Unlock()
			},
		})
	}()

	// Wait for initial Level pass.
	waitFor(t, 2*time.Second, func() bool {
		repMu.Lock()
		defer repMu.Unlock()
		return len(reports) >= 1
	})

	// Deliver a WakeEvent through mock aapl_gate.sock.
	notifyCh <- struct{}{}

	waitFor(t, 2*time.Second, func() bool {
		repMu.Lock()
		defer repMu.Unlock()
		return len(reports) >= 2
	})

	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Watch exited with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not shut down promptly after cancel")
	}

	_ = os.Remove(sockPath)
}
