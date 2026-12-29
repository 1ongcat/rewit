// Package busv2 implements the cross-language local Bus v2 ServiceRegistry
// descriptor and durable journal protocol shared with aapl_kit's `aapl_daemon::bus`.
package busv2

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	// RegistryDirEnv matches aapl_daemon::bus::BUS_REGISTRY_DIR_ENV.
	RegistryDirEnv = "AAPL_BUS_REGISTRY_DIR"
	// JournalPathEnv matches aapl_daemon::bus::BUS_JOURNAL_PATH_ENV.
	JournalPathEnv = "AAPL_BUS_JOURNAL_PATH"

	defaultRegistryDirName = "aapl_bus_registry"
)

// PeerIdentity mirrors aapl_daemon::bus::PeerIdentity.
type PeerIdentity struct {
	PID        uint32 `json:"pid"`
	PIDVersion *int32 `json:"pidversion,omitempty"`
}

// ServiceEndpoint mirrors aapl_daemon::bus::ServiceEndpoint (internally tagged by kind).
type ServiceEndpoint struct {
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	ServiceName string `json:"service_name,omitempty"`
	Channel     string `json:"channel,omitempty"`
	NodeID      string `json:"node_id,omitempty"`
}

// ServiceRecord mirrors aapl_daemon::bus::ServiceRecord.
type ServiceRecord struct {
	ServiceName         string          `json:"service_name"`
	Identity            PeerIdentity    `json:"identity"`
	Capabilities        []string        `json:"capabilities"`
	Topics              []string        `json:"topics"`
	ProtocolVersion     uint16          `json:"protocol_version"`
	Endpoint            ServiceEndpoint `json:"endpoint"`
	Health              string          `json:"health"`
	RegisteredMonoNS    uint64          `json:"registered_mono_ns"`
	LastHeartbeatMonoNS uint64          `json:"last_heartbeat_mono_ns"`
}

// DefaultRegistryDir resolves AAPL_BUS_REGISTRY_DIR or <temp>/aapl_bus_registry.
func DefaultRegistryDir() string {
	if raw := strings.TrimSpace(os.Getenv(RegistryDirEnv)); raw != "" {
		return raw
	}
	return filepath.Join(os.TempDir(), defaultRegistryDirName)
}

func sanitizeComponent(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// IsLocalPIDAlive probes whether pid currently exists on the local host.
func IsLocalPIDAlive(pid uint32) bool {
	if pid == 0 {
		return false
	}
	err := syscall.Kill(int(pid), 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// NodeGuard holds an active Bus v2 registration file and removes it on Close.
type NodeGuard struct {
	RecordPath string
	Record     ServiceRecord
}

// RegisterNode atomically registers record in DefaultRegistryDir().
func RegisterNode(record ServiceRecord) (*NodeGuard, error) {
	return RegisterNodeIn(DefaultRegistryDir(), record)
}

// RegisterNodeIn atomically writes record into dir (<service>.<pid>.json).
func RegisterNodeIn(dir string, record ServiceRecord) (*NodeGuard, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("busv2: mkdir %s: %w", dir, err)
	}
	if record.Identity.PID == 0 {
		record.Identity.PID = uint32(os.Getpid())
	}
	if record.ProtocolVersion == 0 {
		record.ProtocolVersion = 1
	}
	if record.Health == "" {
		record.Health = "healthy"
	}
	nowNS := uint64(time.Now().UnixNano())
	if record.RegisteredMonoNS == 0 {
		record.RegisteredMonoNS = nowNS
	}
	if record.LastHeartbeatMonoNS == 0 {
		record.LastHeartbeatMonoNS = nowNS
	}

	safeName := sanitizeComponent(record.ServiceName)
	recPath := filepath.Join(dir, fmt.Sprintf("%s.%d.json", safeName, record.Identity.PID))
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.%d.tmp", safeName, record.Identity.PID))

	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("busv2: marshal record: %w", err)
	}
	if err := os.WriteFile(tmpPath, payload, 0o644); err != nil {
		return nil, fmt.Errorf("busv2: write tmp %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, recPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("busv2: rename %s: %w", recPath, err)
	}
	return &NodeGuard{RecordPath: recPath, Record: record}, nil
}

// Close removes the registration descriptor from disk.
func (g *NodeGuard) Close() error {
	if g == nil || g.RecordPath == "" {
		return nil
	}
	err := os.Remove(g.RecordPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DiscoverLocalServices lists all live services registered in DefaultRegistryDir().
func DiscoverLocalServices() []ServiceRecord {
	return DiscoverLocalServicesIn(DefaultRegistryDir())
}

// DiscoverLocalServicesIn lists all live services in dir, pruning dead PID descriptors.
func DiscoverLocalServicesIn(dir string) []ServiceRecord {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []ServiceRecord
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		full := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var rec ServiceRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		if !IsLocalPIDAlive(rec.Identity.PID) {
			_ = os.Remove(full)
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceName != out[j].ServiceName {
			return out[i].ServiceName < out[j].ServiceName
		}
		return out[i].Identity.PID < out[j].Identity.PID
	})
	return out
}

// DiscoverUDSSocket resolves the live UDS socket path for serviceName if available.
func DiscoverUDSSocket(serviceName string) string {
	return DiscoverUDSSocketIn(DefaultRegistryDir(), serviceName)
}

// DiscoverUDSSocketIn resolves the live UDS socket path for serviceName in dir.
func DiscoverUDSSocketIn(dir, serviceName string) string {
	for _, rec := range DiscoverLocalServicesIn(dir) {
		if rec.ServiceName == serviceName && rec.Health != "unhealthy" && rec.Endpoint.Kind == "uds" && rec.Endpoint.Path != "" {
			return rec.Endpoint.Path
		}
	}
	return ""
}
