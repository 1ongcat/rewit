package search

import "strings"

// FilterOp specifies a structured metadata comparison operator.
type FilterOp string

const (
	OpEq       FilterOp = "="
	OpNeq      FilterOp = "!="
	OpContains FilterOp = "contains"
	OpPrefix   FilterOp = "prefix"
)

// FilterPredicate is a single metadata condition (ANDed inside a FilterGroup).
type FilterPredicate struct {
	Field string   `json:"field"`
	Op    FilterOp `json:"op"`
	Value string   `json:"value"`
}

// FilterGroup is a conjunction (AND) of FilterPredicates.
type FilterGroup []FilterPredicate

// MatchesDNF evaluates Disjunctive Normal Form (OR of ANDs) filter_groups against attrs.
// An empty groups slice matches everything.
func MatchesDNF(attrs map[string]string, groups []FilterGroup) bool {
	if len(groups) == 0 {
		return true
	}
	for _, group := range groups {
		if matchesGroupAND(attrs, group) {
			return true
		}
	}
	return false
}

func matchesGroupAND(attrs map[string]string, group FilterGroup) bool {
	if len(group) == 0 {
		return true
	}
	for _, pred := range group {
		val := attrs[pred.Field]
		op := pred.Op
		if op == "" {
			op = OpEq
		}
		switch op {
		case OpEq:
			if val != pred.Value {
				return false
			}
		case OpNeq:
			if val == pred.Value {
				return false
			}
		case OpContains:
			if !strings.Contains(strings.ToLower(val), strings.ToLower(pred.Value)) {
				return false
			}
		case OpPrefix:
			if !strings.HasPrefix(val, pred.Value) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// LossPattern represents one of the 26 standardized Vertex AI Agent Evaluation
// Loss Pattern Taxonomy labels (13 Task Success + 13 Tool Use Quality).
type LossPattern string

const (
	// Task Success Taxonomy (13)
	LossHallucinationOfAction           LossPattern = "Hallucination of Action"
	LossHallucinationOfMissingInfo      LossPattern = "Hallucination of Missing Information"
	LossHallucinationOfToolOrCapability LossPattern = "Hallucination of Tool or Capability"
	LossConstraintViolation             LossPattern = "Constraint Violation"
	LossFutileAction                    LossPattern = "Futile Action (Under-Punting)"
	LossIncompleteExecution             LossPattern = "Incomplete Execution"
	LossOverPunting                     LossPattern = "Over-Punting"
	LossIncorrectToolSelection          LossPattern = "Incorrect Tool Selection"
	LossSemanticallyIncorrectToolParams LossPattern = "Semantically Incorrect Tool Parameters"
	LossSyntacticallyIncorrectToolCall  LossPattern = "Syntactically Incorrect Tool Call"
	LossIncorrectToolOutputProcessing   LossPattern = "Incorrect Tool Output Processing"
	LossInsufficientToolOutput          LossPattern = "Insufficient Tool Output"
	LossToolFailure                     LossPattern = "Tool Failure"

	// Tool Use Quality Taxonomy (13)
	LossHallucinationOfParamValue  LossPattern = "Hallucination of Parameter Value"
	LossHallucinationOfTool        LossPattern = "Hallucination of Tool"
	LossFailureToSetParameter      LossPattern = "Failure to Set Parameter"
	LossIncorrectParamDataType     LossPattern = "Incorrect Parameter Data Type"
	LossIncorrectParamMapping      LossPattern = "Incorrect Parameter Mapping"
	LossIncorrectParamValue        LossPattern = "Incorrect Parameter Value"
	LossInvalidToolCallSyntax      LossPattern = "Invalid Tool Call Syntax"
	LossNonExistentParameter       LossPattern = "Non-Existent Parameter"
	LossOmissionOfRequiredToolCall LossPattern = "Omission of Required Tool Call"
	LossUnderPunting               LossPattern = "Under-Punting"
	LossIrrelevantToolResponse     LossPattern = "Irrelevant Tool Response"
	LossToolError                  LossPattern = "Tool Error"
	LossToolUseIncorrectSelection  LossPattern = "Tool Use: Incorrect Tool Selection"
)

var lossPatternCategories = map[LossPattern]string{
	LossHallucinationOfAction:           "task_success/hallucination",
	LossHallucinationOfMissingInfo:      "task_success/hallucination",
	LossHallucinationOfToolOrCapability: "task_success/hallucination",
	LossConstraintViolation:             "task_success/instruction_following",
	LossFutileAction:                    "task_success/instruction_following",
	LossIncompleteExecution:             "task_success/instruction_following",
	LossOverPunting:                     "task_success/instruction_following",
	LossIncorrectToolSelection:          "task_success/tool_calling",
	LossSemanticallyIncorrectToolParams: "task_success/tool_calling",
	LossSyntacticallyIncorrectToolCall:  "task_success/tool_calling",
	LossIncorrectToolOutputProcessing:   "task_success/tool_output_handling",
	LossInsufficientToolOutput:          "task_success/tool_quality",
	LossToolFailure:                     "task_success/tool_quality",

	LossHallucinationOfParamValue:  "tool_use_quality/hallucination",
	LossHallucinationOfTool:        "tool_use_quality/hallucination",
	LossFailureToSetParameter:      "tool_use_quality/tool_calling",
	LossIncorrectParamDataType:     "tool_use_quality/tool_calling",
	LossIncorrectParamMapping:      "tool_use_quality/tool_calling",
	LossIncorrectParamValue:        "tool_use_quality/tool_calling",
	LossToolUseIncorrectSelection:  "tool_use_quality/tool_calling",
	LossInvalidToolCallSyntax:      "tool_use_quality/tool_calling",
	LossNonExistentParameter:       "tool_use_quality/tool_calling",
	LossOmissionOfRequiredToolCall: "tool_use_quality/tool_calling",
	LossUnderPunting:               "tool_use_quality/tool_calling",
	LossIrrelevantToolResponse:     "tool_use_quality/tool_response",
	LossToolError:                  "tool_use_quality/tool_response",
}

// AllLossPatterns returns all 26 standardized Loss Pattern Taxonomy labels.
func AllLossPatterns() []LossPattern {
	out := make([]LossPattern, 0, len(lossPatternCategories))
	for p := range lossPatternCategories {
		out = append(out, p)
	}
	return out
}

// IsValidLossPattern reports whether pattern is one of the 26 standardized labels.
func IsValidLossPattern(pattern LossPattern) bool {
	_, ok := lossPatternCategories[pattern]
	return ok
}

// LossPatternCategory returns the taxonomy category for pattern, or "" if unknown.
func LossPatternCategory(pattern LossPattern) string {
	return lossPatternCategories[pattern]
}
