package handoff

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"rewit/internal/xnu"
)

const profileFieldXattrPrefix = "com.rewit.field."

// EventActions standardizes ADK-compatible state deltas and control-flow handoff primitives.
type EventActions struct {
	StateDelta               map[string]any    `json:"state_delta,omitempty"`    // supports app:, user:, temp:, and session keys
	ArtifactDelta            map[string]string `json:"artifact_delta,omitempty"` // filename -> version/snapshotID
	TransferToAgent          string            `json:"transfer_to_agent,omitempty"`
	TransferReason           string            `json:"transfer_reason,omitempty"`
	DisallowTransferToParent bool              `json:"disallow_transfer_to_parent,omitempty"`
	DisallowTransferToPeers  bool              `json:"disallow_transfer_to_peers,omitempty"`
	Escalate                 bool              `json:"escalate,omitempty"`
	SkipSummarization        bool              `json:"skip_summarization,omitempty"`
	EndOfAgent               bool              `json:"end_of_agent,omitempty"`
	AgentState               map[string]any    `json:"agent_state,omitempty"` // resumable checkpoint
}

// SplitScopedState partitions StateDelta keys into app, user, temp, and session scopes.
func (a EventActions) SplitScopedState() (app, user, temp, session map[string]any) {
	app = make(map[string]any)
	user = make(map[string]any)
	temp = make(map[string]any)
	session = make(map[string]any)
	for k, v := range a.StateDelta {
		switch {
		case strings.HasPrefix(k, "app:"):
			app[strings.TrimPrefix(k, "app:")] = v
		case strings.HasPrefix(k, "user:"):
			user[strings.TrimPrefix(k, "user:")] = v
		case strings.HasPrefix(k, "temp:"):
			temp[strings.TrimPrefix(k, "temp:")] = v
		default:
			session[k] = v
		}
	}
	return app, user, temp, session
}

// StructuredProfileStore stores STRUCTURED_PROFILE fields as APFS inline xattrs
// (com.rewit.field.<key>) on a single anchor file per (scope, schemaID), enabling
// O(1) direct field reads with zero JSON parsing and automatic COW inheritance.
type StructuredProfileStore struct {
	Dir string
}

// NewStructuredProfileStore initializes a profile store under <workspaceRoot>/.rewit/profiles.
func NewStructuredProfileStore(workspaceRoot string) (*StructuredProfileStore, error) {
	if workspaceRoot == "" {
		return nil, errors.New("handoff: workspaceRoot must be non-empty")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("handoff: resolve workspace root: %w", err)
	}
	return &StructuredProfileStore{
		Dir: filepath.Join(absRoot, ".rewit", "profiles"),
	}, nil
}

func (s *StructuredProfileStore) anchorPath(scope, schemaID string) (string, error) {
	cleanScope := sanitizeProfileToken(scope)
	cleanSchema := sanitizeProfileToken(schemaID)
	if cleanScope == "" || cleanSchema == "" {
		return "", errors.New("handoff: scope and schemaID must be non-empty")
	}
	return filepath.Join(s.Dir, cleanScope+"__"+cleanSchema+".profile"), nil
}

// SetField writes a single structured profile field into APFS inline xattr.
func (s *StructuredProfileStore) SetField(scope, schemaID, field, value string) error {
	if strings.TrimSpace(field) == "" {
		return errors.New("handoff: profile field must be non-empty")
	}
	p, err := s.anchorPath(scope, schemaID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("handoff: create profiles dir: %w", err)
	}
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(p, []byte("rewit-structured-profile\n"), 0o644); err != nil {
			return fmt.Errorf("handoff: create profile anchor: %w", err)
		}
	}
	return xnu.SetXattr(p, profileFieldXattrPrefix+field, []byte(value))
}

// GetField directly reads a single field via getxattr(2) with zero JSON parsing.
func (s *StructuredProfileStore) GetField(scope, schemaID, field string) (string, error) {
	p, err := s.anchorPath(scope, schemaID)
	if err != nil {
		return "", err
	}
	raw, err := xnu.GetXattr(p, profileFieldXattrPrefix+field)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// RetrieveProfile reads all fields stored on the (scope, schemaID) profile anchor.
func (s *StructuredProfileStore) RetrieveProfile(scope, schemaID string) (map[string]string, error) {
	p, err := s.anchorPath(scope, schemaID)
	if err != nil {
		return nil, err
	}
	names, err := xnu.ListXattr(p)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for _, name := range names {
		if !strings.HasPrefix(name, profileFieldXattrPrefix) {
			continue
		}
		val, err := xnu.GetXattr(p, name)
		if err != nil {
			continue
		}
		out[strings.TrimPrefix(name, profileFieldXattrPrefix)] = string(val)
	}
	return out, nil
}

func sanitizeProfileToken(in string) string {
	in = strings.TrimSpace(in)
	if in == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range in {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
