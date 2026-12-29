package reconcile

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rewit/internal/busv2"
)

const (
	// GateSocketEnv matches aapl_daemon::gate_server::GATE_SOCKET_ENV.
	GateSocketEnv = "AAPL_GATE_SOCKET"
	// GateSocketFilename matches aapl_daemon::gate_server::GATE_SOCKET_FILENAME.
	GateSocketFilename = "aapl_gate.sock"

	defaultGateWaitTimeout = 30 * time.Second
	gateReconnectBackoff   = 1 * time.Second
	gateMaxResponseBytes   = 1 << 20 // 1 MiB safety cap
	gateSocketDialTimeout  = 2 * time.Second
)

// DefaultGateSocketPath resolves the default aapl_gate.sock path from
// AAPL_GATE_SOCKET, then Bus v2 local service discovery ("aapl_gate"),
// falling back to os.TempDir()/aapl_gate.sock.
func DefaultGateSocketPath() string {
	if p := strings.TrimSpace(os.Getenv(GateSocketEnv)); p != "" {
		return p
	}
	if discovered := busv2.DiscoverUDSSocket("aapl_gate"); discovered != "" {
		return discovered
	}
	return filepath.Join(os.TempDir(), GateSocketFilename)
}

// GateWakeEvent mirrors aapl_reactor::wakeup_gate::WakeEvent.
type GateWakeEvent struct {
	RuleID         string   `json:"rule_id"`
	TsMs           uint64   `json:"ts_ms"`
	Triggers       []string `json:"triggers"`
	Paths          []string `json:"paths,omitempty"`
	Pressure       string   `json:"pressure"`
	Thermal        string   `json:"thermal"`
	PowerSource    string   `json:"power_source"`
	CoalescedCount uint64   `json:"coalesced_count"`
}

// GateSequencedEvent mirrors aapl_daemon::gate_server::SequencedWakeEvent.
type GateSequencedEvent struct {
	Seq   uint64        `json:"seq"`
	Event GateWakeEvent `json:"event"`
}

// GateWaitResponse mirrors the Wake variant of aapl_daemon::gate_server::GateResponse.
type GateWaitResponse struct {
	Kind                 string               `json:"kind"`
	Events               []GateSequencedEvent `json:"events"`
	NextSeq              uint64               `json:"next_seq"`
	TimedOut             bool                 `json:"timed_out"`
	LaggedMissed         uint64               `json:"lagged_missed,omitempty"`
	EarliestAvailableSeq *uint64              `json:"earliest_available_seq,omitempty"`
}

type gateServeFrame struct {
	OK     bool             `json:"ok"`
	Result GateWaitResponse `json:"result"`
	Error  string           `json:"error"`
}

type gateWaitRequest struct {
	Op        string `json:"op"`
	AfterSeq  uint64 `json:"after_seq"`
	TimeoutMs uint64 `json:"timeout_ms"`
}

// GateClient talks to aapl_gate.sock using NDJSON over Unix Domain Sockets.
type GateClient struct {
	SocketPath string
}

// WaitWake blocks on aapl_gate.sock until an event with seq > afterSeq arrives or timeout elapses.
func (c GateClient) WaitWake(ctx context.Context, afterSeq uint64, timeout time.Duration) (GateWaitResponse, error) {
	if timeout <= 0 {
		timeout = defaultGateWaitTimeout
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, gateSocketDialTimeout)
	defer cancelDial()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "unix", c.SocketPath)
	if err != nil {
		return GateWaitResponse{}, fmt.Errorf("reconcile: dial gate socket %s: %w", c.SocketPath, err)
	}
	defer conn.Close()

	// Cancel blocked read immediately if ctx is canceled.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	_ = conn.SetDeadline(time.Now().Add(timeout + 2*time.Second))

	req := gateWaitRequest{
		Op:        "wait_wake",
		AfterSeq:  afterSeq,
		TimeoutMs: uint64(timeout.Milliseconds()),
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return GateWaitResponse{}, fmt.Errorf("reconcile: encode gate request: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := conn.Write(raw); err != nil {
		return GateWaitResponse{}, fmt.Errorf("reconcile: write gate request: %w", err)
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), gateMaxResponseBytes)
	if !scanner.Scan() {
		if ctx.Err() != nil {
			return GateWaitResponse{}, ctx.Err()
		}
		if err := scanner.Err(); err != nil {
			return GateWaitResponse{}, fmt.Errorf("reconcile: read gate response: %w", err)
		}
		return GateWaitResponse{}, errors.New("reconcile: empty gate response")
	}

	var frame gateServeFrame
	if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
		return GateWaitResponse{}, fmt.Errorf("reconcile: decode gate response: %w", err)
	}
	if !frame.OK {
		return GateWaitResponse{}, fmt.Errorf("reconcile: gate error: %s", frame.Error)
	}
	return frame.Result, nil
}

// RunGateEdgeLoop waits on aapl_gate.sock (zero polling) and signals edgeCh
// whenever at least one new WakeEvent arrives. Returns when ctx is canceled.
func RunGateEdgeLoop(ctx context.Context, sockPath string, edgeCh chan<- struct{}) {
	client := GateClient{SocketPath: sockPath}
	var seq uint64

	for {
		if ctx.Err() != nil {
			return
		}
		resp, err := client.WaitWake(ctx, seq, defaultGateWaitTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			timer := time.NewTimer(gateReconnectBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		if resp.NextSeq > seq {
			seq = resp.NextSeq
		}
		if !resp.TimedOut && (len(resp.Events) > 0 || resp.LaggedMissed > 0) {
			select {
			case edgeCh <- struct{}{}:
			default:
			}
		}
	}
}
