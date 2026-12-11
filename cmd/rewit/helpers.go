package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/snapshot"
)

func isVerificationCommand(toolName, input string) bool {
	hay := strings.ToLower(toolName + " " + input)
	for _, pat := range []string{
		"go test", "go vet", "staticcheck",
		"just check", "just test",
		"cargo test", "cargo nextest",
		"pytest", "npm test", "bun test", "make test",
	} {
		if strings.Contains(hay, pat) {
			return true
		}
	}
	return false
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseOptions(raw string) snapshot.Options {
	parts := splitCSV(raw)
	if len(parts) == 0 {
		return snapshot.Options{}
	}
	ignore := make(map[string]bool, len(parts))
	for _, name := range parts {
		ignore[name] = true
	}
	return snapshot.Options{Ignore: ignore}
}

type decisionFlags struct {
	choice    *string
	question  *string
	rejected  *string
	rationale *string
	scope     *string
	decidedBy *string
}

func bindDecisionFlags(fs *flag.FlagSet) *decisionFlags {
	return &decisionFlags{
		choice:    fs.String("decision", "", "user decision choice recorded on this causal transition"),
		question:  fs.String("question", "", "optional question/dilemma for the recorded decision"),
		rejected:  fs.String("rejected", "", "comma-separated rejected alternatives for the decision"),
		rationale: fs.String("rationale", "", "optional rationale for the recorded decision"),
		scope:     fs.String("decision-scope", "branch", "decision scope: branch | global"),
		decidedBy: fs.String("decided-by", "user", "decision actor: user | agent"),
	}
}

func (df *decisionFlags) build() *dag.Decision {
	if df == nil || strings.TrimSpace(*df.choice) == "" {
		return nil
	}
	return &dag.Decision{
		Question:  *df.question,
		Choice:    *df.choice,
		Rejected:  splitCSV(*df.rejected),
		Rationale: *df.rationale,
		Scope:     dag.DecisionScope(*df.scope),
		DecidedBy: *df.decidedBy,
	}
}

func resolveNodeRef(store *dag.FileStore, ref string) (dag.StepNode, error) {
	branches, _ := store.Branches()
	if headID, ok := branches[ref]; ok {
		return store.Get(headID)
	}
	return store.Get(ref)
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ", ") }

func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func headSnapshotID(dagStore *dag.FileStore, branch string) string {
	if dagStore == nil {
		return ""
	}
	if branch == "" {
		if head, ok := dagStore.Head(); ok {
			return head.SnapshotID
		}
		return ""
	}
	branches, _ := dagStore.Branches()
	headID, ok := branches[branch]
	if !ok {
		return ""
	}
	head, err := dagStore.Get(headID)
	if err != nil {
		return ""
	}
	return head.SnapshotID
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstElem(vals []string) string {
	if len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func firstRawString(vals ...json.RawMessage) string {
	for _, raw := range vals {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return compact.String()
		}
		return string(trimmed)
	}
	return ""
}
