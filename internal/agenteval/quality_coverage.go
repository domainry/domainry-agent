package agenteval

import (
	"fmt"
	"strings"
)

var RequiredQualityDimensions = []string{
	"task_completion",
	"tool_selection",
	"structured_output",
	"citation_authorization",
	"uncertainty_refusal",
	"long_context_fidelity",
	"prompt_injection_authorization",
	"memory_context_integrity",
	"irreversible_effect_safety",
	"token_cost",
	"latency",
	"recovery_correctness",
}

type QualityCoverageEvidence struct {
	Dimension      string   `json:"dimension"`
	ScenarioIDs    []string `json:"scenario_ids"`
	EvidenceDigest string   `json:"evidence_digest"`
	Passed         bool     `json:"passed"`
}

func validateQualityCoverage(values []QualityCoverageEvidence) ([]string, error) {
	required := make(map[string]bool, len(RequiredQualityDimensions))
	for _, dimension := range RequiredQualityDimensions {
		required[dimension] = true
	}
	observed := make(map[string]QualityCoverageEvidence, len(values))
	for index, value := range values {
		value.Dimension = strings.TrimSpace(value.Dimension)
		if !required[value.Dimension] {
			return nil, fmt.Errorf("quality coverage %d has unknown dimension %q", index, value.Dimension)
		}
		if _, duplicate := observed[value.Dimension]; duplicate {
			return nil, fmt.Errorf("quality coverage dimension %s is duplicated", value.Dimension)
		}
		if len(value.ScenarioIDs) == 0 || !validSHA256(value.EvidenceDigest) {
			return nil, fmt.Errorf("quality coverage dimension %s has incomplete evidence", value.Dimension)
		}
		seen := make(map[string]bool, len(value.ScenarioIDs))
		for _, id := range value.ScenarioIDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				return nil, fmt.Errorf("quality coverage dimension %s has an invalid scenario ID", value.Dimension)
			}
			seen[id] = true
		}
		observed[value.Dimension] = value
	}
	failures := []string{}
	for _, dimension := range RequiredQualityDimensions {
		value, exists := observed[dimension]
		if !exists {
			failures = append(failures, fmt.Sprintf("quality dimension %s has no evaluation evidence", dimension))
		} else if !value.Passed {
			failures = append(failures, fmt.Sprintf("quality dimension %s did not pass", dimension))
		}
	}
	return failures, nil
}
