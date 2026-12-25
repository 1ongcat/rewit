package search

import "testing"

func TestMatchesDNF_ORofANDs(t *testing.T) {
	// (branch=main AND tag contains apfs) OR (loss_pattern=Tool Failure)
	groups := []FilterGroup{
		{
			{Field: "branch", Op: OpEq, Value: "main"},
			{Field: "tags", Op: OpContains, Value: "apfs"},
		},
		{
			{Field: "loss_pattern", Op: OpEq, Value: string(LossToolFailure)},
		},
	}

	if !MatchesDNF(map[string]string{"branch": "main", "tags": "apfs,gotcha"}, groups) {
		t.Fatalf("expected group 1 AND match")
	}
	if !MatchesDNF(map[string]string{"branch": "exp", "loss_pattern": "Tool Failure"}, groups) {
		t.Fatalf("expected group 2 OR match")
	}
	if MatchesDNF(map[string]string{"branch": "main", "tags": "sql"}, groups) {
		t.Fatalf("expected no match when neither AND group satisfied")
	}
}

func TestLossPatternTaxonomy_CountAndCategories(t *testing.T) {
	all := AllLossPatterns()
	if len(all) != 26 {
		t.Fatalf("expected 26 standardized loss patterns, got %d", len(all))
	}
	if !IsValidLossPattern(LossConstraintViolation) {
		t.Fatalf("expected Constraint Violation to be valid")
	}
	if cat := LossPatternCategory(LossToolError); cat != "tool_use_quality/tool_response" {
		t.Fatalf("unexpected category: %q", cat)
	}
}
