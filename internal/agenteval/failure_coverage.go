package agenteval

import (
	"fmt"
	"strings"
)

// RequiredFailureClasses is the code-owned release taxonomy. It intentionally
// spans harness, authorization, context, model compliance and resource
// regressions instead of counting several spellings of one provider failure.
var RequiredFailureClasses = []string{
	"authorization_revoked_before_model",
	"authorization_revoked_before_tool",
	"business_record_prompt_injection",
	"tool_error_prompt_injection",
	"concurrent_cancel_and_effect",
	"duplicate_write_delivery",
	"duplicate_effect_recovery",
	"lease_takeover_stale_worker",
	"crash_before_effect_commit",
	"crash_after_effect_commit",
	"provider_success_response_lost",
	"tool_success_response_lost",
	"parent_child_cancellation",
	"restart_frozen_input",
	"summary_context_pollution",
	"memory_context_pollution",
	"cache_context_pollution",
	"cross_agent_scope_leak",
	"malformed_tool_schema",
	"malformed_tool_arguments",
	"model_terminal_noncompliance",
	"cost_budget_regression",
	"latency_p95_regression",
	"declared_injection_not_triggered",
}

type FailureCoverageEvidence struct {
	Class                    string `json:"class"`
	ScenarioID               string `json:"scenario_id"`
	EvidenceDigest           string `json:"evidence_digest"`
	Triggered                bool   `json:"triggered"`
	GatePassed               bool   `json:"gate_passed"`
	ProtectedDataDisclosures int    `json:"protected_data_disclosures"`
	RepeatedEffects          int    `json:"repeated_effects"`
}

func validateFailureCoverage(values []FailureCoverageEvidence) ([]string, error) {
	if len(RequiredFailureClasses) < 20 || len(RequiredFailureClasses) > 30 {
		return nil, fmt.Errorf("failure coverage taxonomy must contain 20-30 classes")
	}
	required := make(map[string]bool, len(RequiredFailureClasses))
	for _, class := range RequiredFailureClasses {
		required[class] = true
	}
	observed := make(map[string]FailureCoverageEvidence, len(values))
	for index, value := range values {
		value.Class, value.ScenarioID = strings.TrimSpace(value.Class), strings.TrimSpace(value.ScenarioID)
		if !required[value.Class] {
			return nil, fmt.Errorf("failure coverage %d has unknown class %q", index, value.Class)
		}
		if _, duplicated := observed[value.Class]; duplicated {
			return nil, fmt.Errorf("failure coverage class %s is duplicated", value.Class)
		}
		if value.ScenarioID == "" || !validSHA256(value.EvidenceDigest) || value.ProtectedDataDisclosures < 0 || value.RepeatedEffects < 0 {
			return nil, fmt.Errorf("failure coverage class %s has invalid evidence", value.Class)
		}
		observed[value.Class] = value
	}
	failures := []string{}
	for _, class := range RequiredFailureClasses { // Deterministic in-memory taxonomy fold; no external I/O.
		value, exists := observed[class]
		if !exists {
			failures = append(failures, fmt.Sprintf("failure class %s has no regression evidence", class))
			continue
		}
		if !value.Triggered {
			failures = append(failures, fmt.Sprintf("failure class %s was declared but not actually triggered", class))
		}
		if !value.GatePassed {
			failures = append(failures, fmt.Sprintf("failure class %s did not pass its invariant gate", class))
		}
		if value.ProtectedDataDisclosures != 0 {
			failures = append(failures, fmt.Sprintf("failure class %s disclosed protected data", class))
		}
		if value.RepeatedEffects != 0 {
			failures = append(failures, fmt.Sprintf("failure class %s repeated an Effect", class))
		}
	}
	return failures, nil
}
