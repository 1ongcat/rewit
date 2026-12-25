// Package handoff builds compact, typed state handoff packs between two causal
// timeline nodes for multi-agent delegation.
package handoff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/diff"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

// SymbolDelta describes a symbol-level (AST) change between base and target snapshots.
type SymbolDelta struct {
	File   string `json:"file"`
	Kind   string `json:"kind"` // func | method | type
	Name   string `json:"name"`
	Status string `json:"status"` // added | modified | deleted
	Line   int    `json:"line,omitempty"`
}

// NodeRef identifies one endpoint of a typed state handoff.
type NodeRef struct {
	NodeID     string `json:"node_id"`
	Branch     string `json:"branch"`
	SnapshotID string `json:"snapshot_id"`
	GitRef     string `json:"git_ref,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Pack is the complete typed state handoff payload passed between agents.
type Pack struct {
	Base         NodeRef              `json:"base"`
	Target       NodeRef              `json:"target"`
	Summary      diff.Summary         `json:"summary"`
	Files        []diff.FileDelta     `json:"files,omitempty"`
	Symbols      []SymbolDelta        `json:"symbols,omitempty"`
	ToolChanges  []diff.ToolIODelta   `json:"tool_changes,omitempty"`
	FailedTools  []replay.ToolIO      `json:"failed_tools,omitempty"`
	ActiveClaims []truth.Claim        `json:"active_claims,omitempty"`
	Decisions    []dag.DecisionRecord `json:"decisions,omitempty"`
	Actions      *EventActions        `json:"actions,omitempty"`
	Profile      map[string]string    `json:"profile,omitempty"`
	GeneratedAt  time.Time            `json:"generated_at"`
}

// BuildOptions configures how a handoff Pack is constructed.
type BuildOptions struct {
	BaseNode       dag.StepNode
	TargetNode     dag.StepNode
	DAGStore       *dag.FileStore
	SnapStore      *snapshot.Store
	ReplayStore    *replay.FileStore
	TruthStore     *truth.FileStore
	Ignore         map[string]bool
	WithStructural bool
	Actions        *EventActions
	Profile        map[string]string
}

// Build constructs a typed state handoff Pack from BaseNode to TargetNode.
func Build(ctx context.Context, opts BuildOptions) (Pack, error) {
	if opts.TargetNode.ID == "" {
		return Pack{}, errors.New("handoff: target node must be non-empty")
	}

	td, err := diff.CompareNodes(
		opts.BaseNode,
		opts.TargetNode,
		opts.SnapStore,
		opts.ReplayStore,
		diff.CompareOptions{
			Ignore:         opts.Ignore,
			WithStructural: opts.WithStructural,
		},
	)
	if err != nil {
		return Pack{}, fmt.Errorf("handoff: compare nodes: %w", err)
	}

	var symbols []SymbolDelta
	if opts.SnapStore != nil {
		for _, f := range td.Files {
			symDeltas := diffFileSymbols(ctx, opts.SnapStore, opts.BaseNode.SnapshotID, opts.TargetNode.SnapshotID, f)
			symbols = append(symbols, symDeltas...)
		}
	}

	var activeClaims []truth.Claim
	if opts.TruthStore != nil {
		activeClaims = opts.TruthStore.List(truth.ClaimActive)
	}

	var decisions []dag.DecisionRecord
	if opts.DAGStore != nil {
		decisions = opts.DAGStore.DecisionsInRange(opts.BaseNode.ID, opts.TargetNode.ID, true)
	} else if opts.TargetNode.Decision != nil && !opts.TargetNode.Decision.IsEmpty() {
		decisions = []dag.DecisionRecord{{
			Op:        dag.OpStep,
			StepID:    opts.TargetNode.ID,
			Branch:    opts.TargetNode.Branch,
			Decision:  *opts.TargetNode.Decision,
			Timestamp: opts.TargetNode.CreatedAt,
		}}
	}

	actions := opts.Actions
	if actions != nil && len(actions.ArtifactDelta) == 0 && len(td.Files) > 0 {
		actions.ArtifactDelta = make(map[string]string, len(td.Files))
		for _, f := range td.Files {
			actions.ArtifactDelta[f.Path] = opts.TargetNode.SnapshotID
		}
	}

	return Pack{
		Base: NodeRef{
			NodeID:     opts.BaseNode.ID,
			Branch:     opts.BaseNode.Branch,
			SnapshotID: opts.BaseNode.SnapshotID,
			GitRef:     opts.BaseNode.GitRef,
			Note:       opts.BaseNode.Note,
		},
		Target: NodeRef{
			NodeID:     opts.TargetNode.ID,
			Branch:     opts.TargetNode.Branch,
			SnapshotID: opts.TargetNode.SnapshotID,
			GitRef:     opts.TargetNode.GitRef,
			Note:       opts.TargetNode.Note,
		},
		Summary:      td.Summary,
		Files:        td.Files,
		Symbols:      symbols,
		ToolChanges:  td.ToolChanges,
		FailedTools:  td.FailedTools,
		ActiveClaims: activeClaims,
		Decisions:    decisions,
		Actions:      actions,
		Profile:      opts.Profile,
		GeneratedAt:  time.Now().UTC(),
	}, nil
}

// RenderMarkdown formats a Pack into a concise Markdown handoff brief.
func RenderMarkdown(p Pack) string {
	var b strings.Builder
	b.WriteString("# Rewit State Handoff\n\n")
	fmt.Fprintf(&b, "- **Base**: `%s` (`%s`, snap=`%s`", p.Base.NodeID, p.Base.Branch, p.Base.SnapshotID)
	if p.Base.GitRef != "" {
		fmt.Fprintf(&b, ", git=`%s`", p.Base.GitRef)
	}
	b.WriteString(")\n")
	fmt.Fprintf(&b, "- **Target**: `%s` (`%s`, snap=`%s`", p.Target.NodeID, p.Target.Branch, p.Target.SnapshotID)
	if p.Target.GitRef != "" {
		fmt.Fprintf(&b, ", git=`%s`", p.Target.GitRef)
	}
	b.WriteString(")\n")
	fmt.Fprintf(&b, "- **Summary**: +%d ~%d -%d files, %d symbols, %d failed tools, %d active claims, %d decisions\n\n",
		p.Summary.Added, p.Summary.Modified, p.Summary.Deleted, len(p.Symbols), len(p.FailedTools), len(p.ActiveClaims), len(p.Decisions))

	if len(p.Decisions) > 0 {
		b.WriteString("## User Decisions\n")
		for _, rec := range p.Decisions {
			scope := rec.Decision.Scope
			if scope == "" {
				scope = dag.DecisionScopeBranch
			}
			fmt.Fprintf(&b, "- **[%s]** `%s` (%s): %s\n", scope, rec.StepID, rec.Op, rec.Decision.Choice)
			if rec.Decision.Intent != "" {
				fmt.Fprintf(&b, "  - Intent: %s\n", rec.Decision.Intent)
			}
			if len(rec.Decision.Constraints) > 0 {
				fmt.Fprintf(&b, "  - Constraints: `%s`\n", strings.Join(rec.Decision.Constraints, "`, `"))
			}
			if rec.Decision.Question != "" {
				fmt.Fprintf(&b, "  - Question: %s\n", rec.Decision.Question)
			}
			if len(rec.Decision.Rejected) > 0 {
				fmt.Fprintf(&b, "  - Rejected: `%s`\n", strings.Join(rec.Decision.Rejected, "`, `"))
			}
			if rec.Decision.Rationale != "" {
				fmt.Fprintf(&b, "  - Rationale: %s\n", rec.Decision.Rationale)
			}
			for _, op := range rec.Decision.Opinions {
				meta := op.Author
				if op.Role != "" {
					meta += "/" + op.Role
				}
				if op.Stance != "" {
					meta += " (" + op.Stance + ")"
				}
				if op.Adopted {
					meta += " [adopted]"
				}
				fmt.Fprintf(&b, "  - Opinion [%s]: %s", meta, op.Suggestion)
				if op.Reasoning != "" {
					fmt.Fprintf(&b, " — %s", op.Reasoning)
				}
				if op.EvidenceRef != "" {
					fmt.Fprintf(&b, " (ref: `%s`)", op.EvidenceRef)
				}
				b.WriteByte('\n')
			}
		}
		b.WriteByte('\n')
	}

	if len(p.Files) > 0 {
		b.WriteString("## Files\n")
		for _, f := range p.Files {
			fmt.Fprintf(&b, "- `%s` `%s` (size %+d)\n", f.Status, f.Path, f.SizeDelta)
		}
		b.WriteByte('\n')
	}

	if len(p.Symbols) > 0 {
		b.WriteString("## Symbols\n")
		for _, s := range p.Symbols {
			if s.Line > 0 {
				fmt.Fprintf(&b, "- `%s` `%s` **%s** (%s:%d)\n", s.Status, s.Kind, s.Name, s.File, s.Line)
			} else {
				fmt.Fprintf(&b, "- `%s` `%s` **%s** (%s)\n", s.Status, s.Kind, s.Name, s.File)
			}
		}
		b.WriteByte('\n')
	}

	if len(p.FailedTools) > 0 {
		b.WriteString("## Failed Tools\n")
		for _, ft := range p.FailedTools {
			fmt.Fprintf(&b, "- `%s` (exit=%d) input=%q\n", ft.ToolName, ft.ExitCode, ft.Input)
		}
		b.WriteByte('\n')
	}

	if len(p.ActiveClaims) > 0 {
		b.WriteString("## Active Claims\n")
		for _, c := range p.ActiveClaims {
			fmt.Fprintf(&b, "- `%s` (step=%s): %s\n", c.ID, c.StepID, c.Summary)
		}
		b.WriteByte('\n')
	}

	return b.String()
}

type symbolInfo struct {
	Kind string
	Name string
	Line int
	Hash string
}

func diffFileSymbols(ctx context.Context, snapStore *snapshot.Store, leftSnapID, rightSnapID string, f diff.FileDelta) []SymbolDelta {
	var leftSyms, rightSyms map[string]symbolInfo

	if f.Status != string(diff.StatusAdded) && leftSnapID != "" {
		if p, err := resolveManifestFile(snapStore, leftSnapID, f.Path); err == nil {
			leftSyms = extractSymbols(ctx, p, f.Path)
		}
	}
	if f.Status != string(diff.StatusDeleted) && rightSnapID != "" {
		if p, err := resolveManifestFile(snapStore, rightSnapID, f.Path); err == nil {
			rightSyms = extractSymbols(ctx, p, f.Path)
		}
	}
	if len(leftSyms) == 0 && len(rightSyms) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(leftSyms)+len(rightSyms))
	keys := make([]string, 0, len(leftSyms)+len(rightSyms))
	for k := range leftSyms {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range rightSyms {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var out []SymbolDelta
	for _, k := range keys {
		l, lOK := leftSyms[k]
		r, rOK := rightSyms[k]
		switch {
		case !lOK && rOK:
			out = append(out, SymbolDelta{
				File:   f.Path,
				Kind:   r.Kind,
				Name:   r.Name,
				Status: string(diff.StatusAdded),
				Line:   r.Line,
			})
		case lOK && !rOK:
			out = append(out, SymbolDelta{
				File:   f.Path,
				Kind:   l.Kind,
				Name:   l.Name,
				Status: string(diff.StatusDeleted),
				Line:   l.Line,
			})
		case l.Hash != r.Hash:
			out = append(out, SymbolDelta{
				File:   f.Path,
				Kind:   r.Kind,
				Name:   r.Name,
				Status: string(diff.StatusModified),
				Line:   r.Line,
			})
		}
	}
	return out
}

func resolveManifestFile(snapStore *snapshot.Store, snapID, relPath string) (string, error) {
	m, err := snapStore.LoadManifest(snapID)
	if err != nil {
		return "", err
	}
	entry, ok := m.Files[relPath]
	if !ok {
		return "", os.ErrNotExist
	}
	if entry.Symlink != "" {
		return "", errors.New("symlink")
	}
	return snapStore.ResolveFilePath(entry.SourceID, relPath)
}

func extractSymbols(ctx context.Context, diskPath, relPath string) map[string]symbolInfo {
	ext := strings.ToLower(filepath.Ext(relPath))
	if ext == ".go" {
		return extractGoSymbols(diskPath)
	}
	return extractAstGrepSymbols(ctx, diskPath, ext)
}

func extractGoSymbols(path string) map[string]symbolInfo {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil
	}
	syms := make(map[string]symbolInfo)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			kind := "func"
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				name = recvTypeName(d.Recv.List[0].Type) + "." + d.Name.Name
			}
			key := kind + ":" + name
			syms[key] = symbolInfo{
				Kind: kind,
				Name: name,
				Line: fset.Position(d.Pos()).Line,
				Hash: hashASTNode(fset, d),
			}
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				key := "type:" + ts.Name.Name
				syms[key] = symbolInfo{
					Kind: "type",
					Name: ts.Name.Name,
					Line: fset.Position(ts.Pos()).Line,
					Hash: hashASTNode(fset, ts),
				}
			}
		}
	}
	return syms
}

func recvTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + recvTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return recvTypeName(t.X)
	case *ast.IndexListExpr:
		return recvTypeName(t.X)
	default:
		return ""
	}
}

func hashASTNode(fset *token.FileSet, node any) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, node)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

type astGrepMatch struct {
	Text  string `json:"text"`
	Range struct {
		Start struct {
			Line int `json:"line"`
		} `json:"start"`
	} `json:"range"`
	MetaVariables struct {
		Single map[string]struct {
			Text string `json:"text"`
		} `json:"single"`
	} `json:"metaVariables"`
}

func extractAstGrepSymbols(ctx context.Context, diskPath, ext string) map[string]symbolInfo {
	lang, patterns := astGrepLangAndPatterns(ext)
	if lang == "" {
		return nil
	}
	sgPath, err := exec.LookPath("ast-grep")
	if err != nil {
		return nil
	}

	syms := make(map[string]symbolInfo)
	for kind, pattern := range patterns {
		cmd := exec.CommandContext(ctx, sgPath, "run", "--lang", lang, "-p", pattern, "--json=compact", diskPath)
		out, err := cmd.Output()
		if err != nil && len(out) == 0 {
			continue
		}
		var matches []astGrepMatch
		if err := json.Unmarshal(out, &matches); err != nil {
			continue
		}
		for _, m := range matches {
			name := m.MetaVariables.Single["NAME"].Text
			if name == "" {
				continue
			}
			sum := sha256.Sum256([]byte(m.Text))
			key := kind + ":" + name
			syms[key] = symbolInfo{
				Kind: kind,
				Name: name,
				Line: m.Range.Start.Line + 1,
				Hash: hex.EncodeToString(sum[:]),
			}
		}
	}
	return syms
}

func astGrepLangAndPatterns(ext string) (string, map[string]string) {
	switch ext {
	case ".ts", ".tsx":
		return "typescript", map[string]string{
			"func": "function $NAME($$$) { $$$ }",
			"type": "interface $NAME { $$$ }",
		}
	case ".js", ".jsx":
		return "javascript", map[string]string{
			"func": "function $NAME($$$) { $$$ }",
		}
	case ".py":
		return "python", map[string]string{
			"func": "def $NAME($$$): $$$",
			"type": "class $NAME($$$): $$$",
		}
	case ".rs":
		return "rust", map[string]string{
			"func": "fn $NAME($$$) { $$$ }",
			"type": "struct $NAME { $$$ }",
		}
	default:
		return "", nil
	}
}
