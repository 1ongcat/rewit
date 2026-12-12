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
	intent      *string
	constraints *string
	choice      *string
	question    *string
	rejected    *string
	rationale   *string
	opinions    stringSliceFlag
	scope       *string
	decidedBy   *string
}

func bindDecisionFlags(fs *flag.FlagSet) *decisionFlags {
	df := &decisionFlags{
		intent:      fs.String("intent", "", "why the user wants to do this (underlying goal)"),
		constraints: fs.String("constraints", "", "comma-separated hard constraints for the decision"),
		choice:      fs.String("decision", "", "user decision choice recorded on this causal transition"),
		question:    fs.String("question", "", "optional question/dilemma for the recorded decision"),
		rejected:    fs.String("rejected", "", "comma-separated rejected alternatives for the decision"),
		rationale:   fs.String("rationale", "", "optional rationale for the recorded decision"),
		scope:       fs.String("decision-scope", "branch", "decision scope: branch | global"),
		decidedBy:   fs.String("decided-by", "user", "decision actor: user | agent"),
	}
	fs.Var(&df.opinions, "opinion", "collaborator opinion as JSON or 'author|stance|suggestion|reasoning' (repeatable)")
	return df
}

func (df *decisionFlags) build() *dag.Decision {
	if df == nil || strings.TrimSpace(*df.choice) == "" {
		return nil
	}
	var opinions []dag.Opinion
	for _, raw := range df.opinions {
		if op, ok := parseOpinionFlag(raw); ok {
			opinions = append(opinions, op)
		}
	}
	return &dag.Decision{
		Intent:      *df.intent,
		Constraints: splitCSV(*df.constraints),
		Question:    *df.question,
		Choice:      *df.choice,
		Rejected:    splitCSV(*df.rejected),
		Rationale:   *df.rationale,
		Opinions:    opinions,
		Scope:       dag.DecisionScope(*df.scope),
		DecidedBy:   *df.decidedBy,
	}
}

func parseOpinionFlag(raw string) (dag.Opinion, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return dag.Opinion{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var op dag.Opinion
		if err := json.Unmarshal([]byte(trimmed), &op); err == nil {
			return op, true
		}
	}
	parts := strings.SplitN(trimmed, "|", 4)
	switch len(parts) {
	case 1:
		return dag.Opinion{Suggestion: parts[0]}, true
	case 2:
		return dag.Opinion{Author: parts[0], Suggestion: parts[1]}, true
	case 3:
		return dag.Opinion{Author: parts[0], Stance: parts[1], Suggestion: parts[2]}, true
	default:
		return dag.Opinion{Author: parts[0], Stance: parts[1], Suggestion: parts[2], Reasoning: parts[3]}, true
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
