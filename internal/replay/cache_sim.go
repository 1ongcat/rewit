package replay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"rewit/internal/xnu"
)

// CacheKeySpec implements Vertex AI Pipelines' strict 4-tuple execution cache key:
// (1) Step inputs (params + input artifact IDs), (2) Output schema names,
// (3) Component spec (tool, ordered commands/args, env subset), (4) Pipeline scope.
type CacheKeySpec struct {
	PipelineName        string            `json:"pipeline_name"`
	ToolName            string            `json:"tool_name"`
	OrderedCommands     []string          `json:"ordered_commands,omitempty"`
	OrderedArgs         []string          `json:"ordered_args,omitempty"`
	EnvSubset           map[string]string `json:"env_subset,omitempty"`
	InputParams         map[string]string `json:"input_params,omitempty"`
	InputArtifactIDs    []string          `json:"input_artifact_ids,omitempty"`
	OutputParamNames    []string          `json:"output_param_names,omitempty"`
	OutputArtifactNames []string          `json:"output_artifact_names,omitempty"`
}

// HashCacheKey computes a deterministic SHA-256 digest of spec.
// Commands and args preserve exact order; upstream InputArtifactIDs changes
// automatically cause downstream cache misses (cascading invalidation).
func HashCacheKey(spec CacheKeySpec) string {
	h := sha256.New()
	writeField := func(tag, val string) {
		h.Write([]byte(tag))
		h.Write([]byte{':'})
		h.Write([]byte(val))
		h.Write([]byte{0})
	}
	writeOrdered := func(tag string, vals []string) {
		h.Write([]byte(tag))
		h.Write([]byte{'['})
		for _, v := range vals {
			h.Write([]byte(v))
			h.Write([]byte{0})
		}
		h.Write([]byte{']', 0})
	}
	writeSortedMap := func(tag string, m map[string]string) {
		h.Write([]byte(tag))
		h.Write([]byte{'{'})
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{'='})
			h.Write([]byte(m[k]))
			h.Write([]byte{0})
		}
		h.Write([]byte{'}', 0})
	}

	writeField("pipeline", spec.PipelineName)
	writeField("tool", spec.ToolName)
	writeOrdered("cmds", spec.OrderedCommands)
	writeOrdered("args", spec.OrderedArgs)
	writeSortedMap("env", spec.EnvSubset)
	writeSortedMap("in_params", spec.InputParams)
	writeOrdered("in_artifacts", spec.InputArtifactIDs)

	outParams := append([]string(nil), spec.OutputParamNames...)
	sort.Strings(outParams)
	writeOrdered("out_params", outParams)

	outArts := append([]string(nil), spec.OutputArtifactNames...)
	sort.Strings(outArts)
	writeOrdered("out_artifacts", outArts)

	return hex.EncodeToString(h.Sum(nil))
}

// DirArtifactDigest computes a fast APFS metadata fingerprint for dir using
// XNU getattrlistbulk(2) (ObjID + GenCount + Size + ModTime) without reading file bodies.
func DirArtifactDigest(dir string) (string, error) {
	h := sha256.New()
	if err := hashDirBulk(h, dir, ""); err != nil {
		return "", err
	}
	return "apfs_tree:" + hex.EncodeToString(h.Sum(nil)), nil
}

func hashDirBulk(h interface{ Write([]byte) (int, error) }, absDir, relPrefix string) error {
	entries, err := xnu.ReadDirIdentities(absDir)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	for _, e := range entries {
		if e.Name == ".git" || e.Name == ".rewit" {
			continue
		}
		rel := e.Name
		if relPrefix != "" {
			rel = relPrefix + "/" + e.Name
		}
		_, _ = fmt.Fprintf(h, "%s|%v|%s\x00", rel, e.Identity.IsDir, e.Identity.ETag())
		if e.Identity.IsDir {
			if err := hashDirBulk(h, filepath.Join(absDir, e.Name), rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// FaultInjection configures Environment Simulation interception for a tool call.
type FaultInjection struct {
	ToolName       string        `json:"tool_name"` // exact tool name or "*" for all tools
	InjectLatency  time.Duration `json:"inject_latency,omitempty"`
	InjectError    string        `json:"inject_error,omitempty"`
	InjectExitCode int           `json:"inject_exit_code,omitempty"`
	MockOutput     string        `json:"mock_output,omitempty"`
}

// WrapWithSimulation wraps exec with Environment Simulation rules that can inject
// deterministic latency spikes, mock outputs, or forced errors (e.g. HTTP 503).
func WrapWithSimulation(exec Executor, rules []FaultInjection) Executor {
	if len(rules) == 0 {
		return exec
	}
	return func(ctx context.Context, toolName, input string, env map[string]string) (string, int, error) {
		for _, rule := range rules {
			if rule.ToolName != "*" && rule.ToolName != toolName {
				continue
			}
			if rule.InjectLatency > 0 {
				select {
				case <-time.After(rule.InjectLatency):
				case <-ctx.Done():
					return "", -1, ctx.Err()
				}
			}
			if rule.InjectError != "" || rule.InjectExitCode != 0 {
				code := rule.InjectExitCode
				if code == 0 {
					code = 1
				}
				out := rule.MockOutput
				if out == "" {
					out = rule.InjectError
				}
				return out, code, errors.New(rule.InjectError)
			}
			if rule.MockOutput != "" {
				return rule.MockOutput, 0, nil
			}
		}
		if exec == nil {
			return "", -1, errors.New("replay: underlying executor is nil")
		}
		return exec(ctx, toolName, input, env)
	}
}
