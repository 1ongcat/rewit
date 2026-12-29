package busv2

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegisterDiscoverAndClose(t *testing.T) {
	dir := t.TempDir()
	guard, err := RegisterNodeIn(dir, ServiceRecord{
		ServiceName:  "aapl_gate",
		Capabilities: []string{"ambient_wakeup_gate"},
		Topics:       []string{"gate.wake.*"},
		Endpoint: ServiceEndpoint{
			Kind: "uds",
			Path: "/tmp/aapl_gate_test.sock",
		},
	})
	if err != nil {
		t.Fatalf("RegisterNodeIn: %v", err)
	}
	if got := DiscoverUDSSocketIn(dir, "aapl_gate"); got != "/tmp/aapl_gate_test.sock" {
		t.Fatalf("DiscoverUDSSocketIn = %q, want /tmp/aapl_gate_test.sock", got)
	}
	if err := guard.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.Base(guard.RecordPath))); !os.IsNotExist(err) {
		t.Fatalf("expected descriptor removed on Close, stat err = %v", err)
	}
	if got := DiscoverUDSSocketIn(dir, "aapl_gate"); got != "" {
		t.Fatalf("expected empty discovery after Close, got %q", got)
	}
}
