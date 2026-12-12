package search

import (
	"fmt"
	"strings"

	"rewit/internal/dag"
	"rewit/internal/truth"
)

func collectDocuments(
	dagStore *dag.FileStore,
	truthStore *truth.FileStore,
	kindAllow map[Kind]bool,
	branch string,
	includeStale bool,
) ([]document, int, error) {
	var docs []document
	filteredStale := 0

	if dagStore != nil && kindAllow[KindStep] {
		nodes, err := dagStore.Log(branch)
		if err != nil {
			return nil, 0, fmt.Errorf("search: read dag log: %w", err)
		}
		for _, n := range nodes {
			title := strings.TrimSpace(n.Note)
			if title == "" {
				title = fmt.Sprintf("step %s (snapshot %s)", n.ID, n.SnapshotID)
			}
			var bodyParts []string
			if n.GitRef != "" {
				bodyParts = append(bodyParts, "git:"+n.GitRef)
			}
			if n.VerifiedBy != "" {
				bodyParts = append(bodyParts, "verified_by:"+n.VerifiedBy)
			}
			if n.Branch != "" {
				bodyParts = append(bodyParts, n.Branch)
			}
			if n.Decision != nil && !n.Decision.IsEmpty() {
				bodyParts = append(bodyParts, n.Decision.Choice)
			}
			status := ""
			epW := 1.0
			if n.Verified {
				status = "verified"
				epW = 1.05
			}
			hit := Hit{
				Kind:      KindStep,
				ID:        n.ID,
				StepID:    n.ID,
				Branch:    n.Branch,
				Status:    status,
				Title:     title,
				Snippet:   truncateSnippet(strings.Join(bodyParts, " | "), 140),
				Timestamp: n.CreatedAt,
			}
			docs = append(docs, buildDocument(hit, title, strings.Join(bodyParts, " ")+" "+n.ID, epW))
		}
	}

	if dagStore != nil && kindAllow[KindDecision] {
		recs := dagStore.Decisions(branch)
		for i, rec := range recs {
			d := rec.Decision
			if d.IsEmpty() {
				continue
			}
			scope := string(d.Scope)
			if scope == "" {
				scope = string(dag.DecisionScopeBranch)
			}
			var bodyParts []string
			if d.Intent != "" {
				bodyParts = append(bodyParts, "Intent: "+d.Intent)
			}
			if len(d.Constraints) > 0 {
				bodyParts = append(bodyParts, "Constraints: "+strings.Join(d.Constraints, ", "))
			}
			if d.Question != "" {
				bodyParts = append(bodyParts, "Q: "+d.Question)
			}
			if d.Rationale != "" {
				bodyParts = append(bodyParts, "Rationale: "+d.Rationale)
			}
			if len(d.Rejected) > 0 {
				bodyParts = append(bodyParts, "Rejected: "+strings.Join(d.Rejected, ", "))
			}
			for _, op := range d.Opinions {
				bodyParts = append(bodyParts, strings.TrimSpace(op.Author+" "+op.Role+" "+op.Stance+" "+op.Suggestion+" "+op.Reasoning))
			}
			if d.DecidedBy != "" {
				bodyParts = append(bodyParts, "By: "+d.DecidedBy)
			}
			ts := rec.Timestamp
			if ts.IsZero() {
				ts = d.DecidedAt
			}
			id := fmt.Sprintf("decision:%s:%d", rec.StepID, i+1)
			epW := 1.02
			if d.Scope == dag.DecisionScopeGlobal {
				epW = 1.05
			}
			hit := Hit{
				Kind:      KindDecision,
				ID:        id,
				StepID:    rec.StepID,
				Branch:    rec.Branch,
				Status:    scope,
				Title:     d.Choice,
				Snippet:   truncateSnippet(strings.Join(bodyParts, " | "), 160),
				Timestamp: ts,
			}
			docs = append(docs, buildDocument(hit, d.Choice, strings.Join(bodyParts, " ")+" "+rec.StepID+" "+rec.Branch, epW))
		}
	}

	if truthStore != nil && (kindAllow[KindClaim] || kindAllow[KindLesson]) {
		claims := truthStore.List("")
		for _, c := range claims {
			k := KindClaim
			if c.Pinned {
				k = KindLesson
			}
			if !kindAllow[k] {
				continue
			}
			if branch != "" && !c.Pinned && c.Branch != "" && c.Branch != branch {
				continue
			}
			isStale := c.Status == truth.ClaimStale || c.Status == truth.ClaimSuperseded
			if isStale && !includeStale {
				filteredStale++
				continue
			}

			var evPaths []string
			for _, ev := range c.Evidence {
				if ev.Path != "" {
					evPaths = append(evPaths, ev.Path)
				}
			}
			var bodyParts []string
			if c.Reason != "" {
				bodyParts = append(bodyParts, c.Reason)
			}
			if len(c.Tags) > 0 {
				bodyParts = append(bodyParts, strings.Join(c.Tags, " "))
			}
			if len(evPaths) > 0 {
				bodyParts = append(bodyParts, strings.Join(evPaths, " "))
			}

			epW := 1.0
			switch {
			case isStale:
				epW = 0.75
			case c.Pinned:
				epW = 1.05
			case c.Status == truth.ClaimActive:
				epW = 1.02
			}
			ts := c.UpdatedAt
			if ts.IsZero() {
				ts = c.CreatedAt
			}
			hit := Hit{
				Kind:      k,
				ID:        c.ID,
				StepID:    c.StepID,
				Branch:    c.Branch,
				Status:    string(c.Status),
				Pinned:    c.Pinned,
				Title:     c.Summary,
				Snippet:   truncateSnippet(c.Reason, 140),
				Tags:      append([]string(nil), c.Tags...),
				Evidence:  evPaths,
				Timestamp: ts,
			}
			titleText := c.Summary
			if len(c.Tags) > 0 {
				titleText += " " + strings.Join(c.Tags, " ")
			}
			docs = append(docs, buildDocument(hit, titleText, strings.Join(bodyParts, " ")+" "+c.ID+" "+c.StepID+" "+c.Branch, epW))
		}
	}

	return docs, filteredStale, nil
}

func buildDocument(hit Hit, titleText, bodyText string, epistemicW float64) document {
	tToks := countTokens(tokenize(titleText))
	bToks := countTokens(tokenize(bodyText))
	tokLen := 0
	for _, c := range tToks {
		tokLen += c
	}
	for _, c := range bToks {
		tokLen += c
	}
	full := titleText + " " + bodyText
	return document{
		hit:         hit,
		titleText:   titleText,
		bodyText:    bodyText,
		fullLower:   strings.ToLower(full),
		titleTokens: tToks,
		bodyTokens:  bToks,
		tokenLen:    tokLen,
		ngrams:      extractNGrams(full),
		rawWords:    extractRawWords(full),
		epistemicW:  epistemicW,
	}
}
