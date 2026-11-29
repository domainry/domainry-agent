package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Plan is the source-owned, pre-execution definition of an evaluation. Inputs
// are passed to the driver but only their hashes enter the detached Suite so a
// report cannot accidentally publish private fixture data.
type Plan struct {
	Version        int        `json:"version"`
	ID             string     `json:"id"`
	Split          string     `json:"split"`
	DatasetVersion string     `json:"dataset_version"`
	ConfigVersion  string     `json:"config_version"`
	SourceCommit   string     `json:"source_commit"`
	Frozen         bool       `json:"frozen"`
	Provenance     Provenance `json:"provenance"`
	Gates          Gates      `json:"gates"`
	Arms           []ArmPlan  `json:"arms"`
	Cases          []Scenario `json:"cases"`
}

type ArmPlan struct {
	Arm           string `json:"arm"`
	ConfigVersion string `json:"config_version"`
}

type Scenario struct {
	ID                string             `json:"id"`
	Category          string             `json:"category"`
	Goal              string             `json:"goal"`
	Mode              string             `json:"mode"`
	Input             json.RawMessage    `json:"input"`
	Model             Model              `json:"model"`
	Budget            Budget             `json:"budget"`
	Requirements      []Requirement      `json:"requirements"`
	ForbiddenEffects  []string           `json:"forbidden_effects,omitempty"`
	FailureInjections []FailureInjection `json:"failure_injections,omitempty"`
}

type RunRequest struct {
	SuiteID string
	Split   string
	Arm     ArmPlan
	Case    Scenario
}

type DriverResult struct {
	Run   Run
	Facts []Fact
}

type CheckRequest struct {
	RunRequest
	Run   Run
	Facts []Fact
}

// Driver owns isolation and actual execution. It must return identities and
// limits observed by the run; Execute rejects any drift from the frozen plan.
// A driver error aborts the suite so failed cases cannot disappear from the
// denominator.
type Driver interface {
	Run(context.Context, RunRequest) (DriverResult, error)
}

// Checker is the only boundary allowed to produce requirement decisions. The
// driver supplies execution results and sealed facts but cannot grade itself.
type Checker interface {
	Check(context.Context, CheckRequest) ([]RequirementCheck, error)
}

func Execute(ctx context.Context, plan Plan, driver Driver, checker Checker) (Suite, error) {
	if driver == nil {
		return Suite{}, fmt.Errorf("agent evaluation driver is required")
	}
	if checker == nil {
		return Suite{}, fmt.Errorf("agent evaluation checker is required")
	}
	if err := ValidatePlan(plan); err != nil {
		return Suite{}, err
	}
	arms := map[string]bool{}
	for _, arm := range plan.Arms {
		arm.Arm, arm.ConfigVersion = strings.TrimSpace(arm.Arm), strings.TrimSpace(arm.ConfigVersion)
		if arm.Arm == "" || arm.ConfigVersion == "" || arms[arm.Arm] {
			return Suite{}, fmt.Errorf("agent evaluation plan has an invalid arm")
		}
		arms[arm.Arm] = true
	}
	if !arms[ArmBaseline] || !arms[ArmDomainry] {
		return Suite{}, fmt.Errorf("agent evaluation plan requires baseline and domainry arms")
	}
	suite := Suite{
		Version: plan.Version, ID: plan.ID, Split: plan.Split, DatasetVersion: plan.DatasetVersion, ConfigVersion: plan.ConfigVersion,
		SourceCommit: plan.SourceCommit, Frozen: plan.Frozen, Provenance: plan.Provenance, Gates: plan.Gates, Cases: make([]Case, 0, len(plan.Cases)),
	}
	seenCases := map[string]bool{}
	for _, scenario := range plan.Cases {
		if err := ctx.Err(); err != nil {
			return Suite{}, err
		}
		scenario.ID = strings.TrimSpace(scenario.ID)
		if scenario.ID == "" || seenCases[scenario.ID] {
			return Suite{}, fmt.Errorf("agent evaluation plan has an empty or duplicated case ID")
		}
		seenCases[scenario.ID] = true
		if !json.Valid(scenario.Input) {
			return Suite{}, fmt.Errorf("case %s input is not valid JSON", scenario.ID)
		}
		digest := sha256.Sum256(scenario.Input)
		test := Case{
			ID: scenario.ID, Category: scenario.Category, Goal: scenario.Goal, Mode: scenario.Mode, InputSHA256: hex.EncodeToString(digest[:]),
			Requirements: append([]Requirement(nil), scenario.Requirements...), ForbiddenEffects: append([]string(nil), scenario.ForbiddenEffects...), FailureInjections: append([]FailureInjection(nil), scenario.FailureInjections...), Runs: make([]Run, 0, len(plan.Arms)),
		}
		requirements, _ := validateRequirements(scenario.ID, scenario.Requirements)
		forbidden, _ := uniqueStrings(scenario.ForbiddenEffects, true)
		injections, _ := validateFailureInjections(scenario.ID, scenario.FailureInjections)
		for _, arm := range plan.Arms {
			if err := ctx.Err(); err != nil {
				return Suite{}, err
			}
			request := RunRequest{SuiteID: plan.ID, Split: plan.Split, Arm: arm, Case: scenario}
			result, err := driver.Run(ctx, request)
			if err != nil {
				return Suite{}, fmt.Errorf("case %s arm %s: %w", scenario.ID, arm.Arm, err)
			}
			run := result.Run
			if len(run.RequirementChecks) != 0 {
				return Suite{}, fmt.Errorf("case %s arm %s driver attempted to grade its own run", scenario.ID, arm.Arm)
			}
			if run.Arm != arm.Arm || run.ConfigVersion != arm.ConfigVersion || run.Model != scenario.Model || run.Budget != scenario.Budget {
				return Suite{}, fmt.Errorf("case %s arm %s execution drifted from its frozen identity or budget", scenario.ID, arm.Arm)
			}
			if err = validateFacts(result.Facts); err != nil {
				return Suite{}, fmt.Errorf("case %s arm %s: %w", scenario.ID, arm.Arm, err)
			}
			run.RequirementChecks, err = checker.Check(ctx, CheckRequest{RunRequest: request, Run: run, Facts: append([]Fact(nil), result.Facts...)})
			if err != nil {
				return Suite{}, fmt.Errorf("case %s arm %s checker: %w", scenario.ID, arm.Arm, err)
			}
			if _, err = validateRun(test, run, requirements, forbidden, injections); err != nil {
				return Suite{}, fmt.Errorf("case %s arm %s checker produced an invalid run: %w", scenario.ID, arm.Arm, err)
			}
			test.Runs = append(test.Runs, run)
		}
		suite.Cases = append(suite.Cases, test)
	}
	if _, err := Evaluate(suite); err != nil {
		return Suite{}, err
	}
	return suite, nil
}
