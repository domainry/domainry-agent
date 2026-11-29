package agenteval

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ValidatePlan performs the complete read-only preflight before a driver may
// contact a model, tool or isolated database. Deferring these checks until the
// detached suite is scored could execute effects for a malformed benchmark and
// only reject the result afterwards.
func ValidatePlan(plan Plan) error {
	if plan.Version != SchemaVersion {
		return fmt.Errorf("agent evaluation plan version must be %d", SchemaVersion)
	}
	if strings.TrimSpace(plan.ID) == "" || strings.TrimSpace(plan.DatasetVersion) == "" || strings.TrimSpace(plan.ConfigVersion) == "" || strings.TrimSpace(plan.SourceCommit) == "" {
		return fmt.Errorf("agent evaluation plan identity is incomplete")
	}
	split := strings.TrimSpace(plan.Split)
	if split != "development" && split != "holdout" {
		return fmt.Errorf("agent evaluation plan split must be development or holdout")
	}
	if split == "holdout" && (!plan.Frozen || !validSHA256(plan.Provenance.DatasetSHA256) || !validSHA256(plan.Provenance.MethodSHA256) || strings.TrimSpace(plan.Provenance.ScorerVersion) == "") {
		return fmt.Errorf("holdout plan requires frozen dataset, method and scorer provenance")
	}
	gates := plan.Gates
	if emptyGates(gates) {
		gates = DefaultGates()
	}
	if err := validateGates(gates); err != nil {
		return err
	}
	arms := map[string]bool{}
	for _, arm := range plan.Arms {
		name := strings.TrimSpace(arm.Arm)
		if name == "" || strings.TrimSpace(arm.ConfigVersion) == "" || arms[name] {
			return fmt.Errorf("agent evaluation plan has an invalid arm")
		}
		arms[name] = true
	}
	if !arms[ArmBaseline] || !arms[ArmDomainry] {
		return fmt.Errorf("agent evaluation plan requires baseline and domainry arms")
	}
	if len(plan.Cases) == 0 {
		return fmt.Errorf("agent evaluation plan requires at least one case")
	}
	caseIDs, categories := map[string]bool{}, map[string]int{}
	for _, scenario := range plan.Cases {
		id, category := strings.TrimSpace(scenario.ID), strings.TrimSpace(scenario.Category)
		if id == "" || caseIDs[id] {
			return fmt.Errorf("agent evaluation plan has an empty or duplicated case ID")
		}
		caseIDs[id] = true
		if category == "" || strings.TrimSpace(scenario.Goal) == "" {
			return fmt.Errorf("case %s category or goal is empty", id)
		}
		categories[category]++
		if scenario.Mode != ModeModelFixture && scenario.Mode != ModeIsolatedEffect {
			return fmt.Errorf("case %s has unsupported mode %q", id, scenario.Mode)
		}
		if !json.Valid(scenario.Input) {
			return fmt.Errorf("case %s input is not valid JSON", id)
		}
		if strings.TrimSpace(scenario.Model.Provider) == "" || strings.TrimSpace(scenario.Model.Protocol) == "" || strings.TrimSpace(scenario.Model.Model) == "" || strings.TrimSpace(scenario.Model.Fingerprint) == "" || strings.TrimSpace(scenario.Model.ReasoningEffort) == "" {
			return fmt.Errorf("case %s model identity is incomplete", id)
		}
		if scenario.Budget.MaxSteps < 1 || scenario.Budget.MaxToolCalls < 0 || scenario.Budget.MaxInputTokens < 1 || scenario.Budget.MaxOutputTokens < 1 || scenario.Budget.TimeoutMillis < 1 || scenario.Budget.MaxCostMicros < 0 {
			return fmt.Errorf("case %s budget is invalid", id)
		}
		if _, err := validateRequirements(id, scenario.Requirements); err != nil {
			return err
		}
		if _, err := uniqueStrings(scenario.ForbiddenEffects, true); err != nil {
			return fmt.Errorf("case %s forbidden effects: %w", id, err)
		}
		if _, err := validateFailureInjections(id, scenario.FailureInjections); err != nil {
			return err
		}
	}
	for _, category := range gates.RequiredCategories {
		if categories[category] < gates.MinCasesPerCategory {
			return fmt.Errorf("category %s has %d cases, requires %d", category, categories[category], gates.MinCasesPerCategory)
		}
	}
	return nil
}
