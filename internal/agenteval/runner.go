package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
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
	// Repeat is zero for a normal suite execution and one-based for an
	// independently isolated stability execution. It is propagated into the
	// immutable Provider scope so two otherwise identical live calls remain
	// distinguishable without relying on timing noise.
	Repeat int
	Arm    ArmPlan
	Case   Scenario
}

type DriverResult struct {
	Run               Run
	Facts             []Fact
	ProviderCallBatch *ExternalProviderCallBatch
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

// ManagedDriver owns disposable resources shared by every Run in one suite.
// Execute closes it exactly once after the complete suite or the first error,
// using a cleanup context that is not canceled with the caller. Close errors
// remain part of the returned error chain instead of being logged or dropped.
type ManagedDriver interface {
	Driver
	Close(context.Context) error
}

// Checker is the only boundary allowed to produce requirement decisions. The
// driver supplies execution results and sealed facts but cannot grade itself.
type Checker interface {
	Check(context.Context, CheckRequest) ([]RequirementCheck, error)
}

func Execute(ctx context.Context, plan Plan, driver Driver, checker Checker) (Suite, error) {
	return execute(ctx, plan, 0, driver, checker, nil)
}

func ExecuteWithProviderEvidence(ctx context.Context, plan Plan, driver Driver, checker Checker) (Suite, []ExternalProviderCallBatch, error) {
	providerCalls := make([]ExternalProviderCallBatch, 0, len(plan.Cases)*len(plan.Arms))
	suite, err := execute(ctx, plan, 0, driver, checker, &providerCalls)
	if err != nil {
		return Suite{}, nil, err
	}
	return suite, providerCalls, nil
}

func execute(ctx context.Context, plan Plan, repeat int, driver Driver, checker Checker, providerCalls *[]ExternalProviderCallBatch) (suite Suite, returnErr error) {
	if repeat < 0 {
		return Suite{}, fmt.Errorf("agent evaluation repeat must not be negative")
	}
	if driver == nil {
		return Suite{}, fmt.Errorf("agent evaluation driver is required")
	}
	if managed, ok := driver.(ManagedDriver); ok {
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			if err := managed.Close(cleanupCtx); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close agent evaluation Driver: %w", err))
			}
		}()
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
	suite = Suite{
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
		requirements, err := validateRequirements(scenario.ID, scenario.Requirements)
		if err != nil {
			return Suite{}, err
		}
		forbidden, err := uniqueStrings(scenario.ForbiddenEffects, true)
		if err != nil {
			return Suite{}, err
		}
		injections, err := validateFailureInjections(scenario.ID, scenario.FailureInjections)
		if err != nil {
			return Suite{}, err
		}
		runsByArm := make(map[string]Run, len(plan.Arms))
		for _, arm := range counterbalancedArms(plan.Arms, repeat) {
			if err := ctx.Err(); err != nil {
				return Suite{}, err
			}
			request := RunRequest{SuiteID: plan.ID, Split: plan.Split, Repeat: repeat, Arm: arm, Case: scenario}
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
			if err = validateDriverProviderEvidence(request, run, result.ProviderCallBatch); err != nil {
				return Suite{}, fmt.Errorf("case %s arm %s: %w", scenario.ID, arm.Arm, err)
			}
			if result.ProviderCallBatch != nil {
				if providerCalls == nil {
					return Suite{}, fmt.Errorf("case %s arm %s produced external Provider evidence through an evidence-blind executor", scenario.ID, arm.Arm)
				}
				*providerCalls = append(*providerCalls, *result.ProviderCallBatch)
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
			runsByArm[arm.Arm] = run
		}
		// Execution order is counterbalanced for live repeats, while the
		// detached Suite remains in the frozen Plan order. This removes a
		// systematic baseline-first Provider timing bias without making suite
		// identity depend on which arm happened to execute first.
		for _, arm := range plan.Arms {
			test.Runs = append(test.Runs, runsByArm[arm.Arm])
		}
		suite.Cases = append(suite.Cases, test)
	}
	if _, err := Evaluate(suite); err != nil {
		return Suite{}, err
	}
	return suite, nil
}

func counterbalancedArms(arms []ArmPlan, repeat int) []ArmPlan {
	ordered := append([]ArmPlan(nil), arms...)
	if repeat < 1 || repeat%2 != 0 {
		return ordered
	}
	baseline, domainry := -1, -1
	for index, arm := range ordered {
		switch arm.Arm {
		case ArmBaseline:
			baseline = index
		case ArmDomainry:
			domainry = index
		}
	}
	if baseline >= 0 && domainry >= 0 {
		ordered[baseline], ordered[domainry] = ordered[domainry], ordered[baseline]
	}
	return ordered
}

func validateDriverProviderEvidence(request RunRequest, run Run, batch *ExternalProviderCallBatch) error {
	if run.Execution.ProviderCallMode != ProviderCallModeExternal {
		if batch != nil {
			return fmt.Errorf("non-external execution returned a Provider call batch")
		}
		return nil
	}
	if batch == nil {
		return fmt.Errorf("external execution returned no Provider call batch")
	}
	if err := validateExternalProviderCallBatch(*batch); err != nil {
		return fmt.Errorf("invalid Provider call batch: %w", err)
	}
	wantModel := run.Model
	if batch.Scope.SuiteID != request.SuiteID || batch.Scope.Split != request.Split || batch.Scope.Repeat != request.Repeat || batch.Scope.CaseID != request.Case.ID || batch.Scope.Arm != request.Arm.Arm || batch.Scope.Workload != ProviderWorkloadExecution || batch.Model.Provider != wantModel.Provider || batch.Model.Protocol != wantModel.Protocol || batch.Model.Model != wantModel.Model || batch.Model.Fingerprint != wantModel.Fingerprint || batch.SHA256 != run.Execution.ProviderRecordSHA256 || len(batch.Calls) != run.Execution.ExternalProviderCalls {
		return fmt.Errorf("Provider call batch does not match execution identity")
	}
	return nil
}
