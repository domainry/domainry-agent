package agenteval

import (
	"fmt"
	"strings"
)

// FailureDistributionVersion identifies the deterministic, detached failure
// analysis format. It is intentionally separate from Report so the frozen V01
// scorer and report bytes do not change when the diagnostic view evolves.
const FailureDistributionVersion = "agenteval-failure-distribution-2"

const (
	failureGateScopePrimary  = "primary_suite"
	failureGateScopeRepeated = "repeated_model_stability"
)

// FailureDistribution is a private-data-free projection of a validated Suite.
// It contains only case, requirement and effect identifiers already present in
// the detached evaluation input. The projection is suitable for turning real
// failures into versioned development regressions without re-running a model or
// inspecting an isolated database.
type FailureDistribution struct {
	Version            string                            `json:"version"`
	SuiteID            string                            `json:"suite_id"`
	Split              string                            `json:"split"`
	SuiteSHA256        string                            `json:"suite_sha256"`
	GateScope          string                            `json:"gate_scope"`
	GateEvidenceSHA256 string                            `json:"gate_evidence_sha256"`
	CaseScope          string                            `json:"case_scope"`
	GateFailures       []string                          `json:"gate_failures,omitempty"`
	Arms               map[string]FailureArmDistribution `json:"arms"`
}

// FailureDistributionAnalyzer owns the relationship between the release
// decision and its diagnostic projection. Repeated live evaluations must use
// AnalyzeRepeated so GateFailures come from the same five-run evaluator as the
// release report; per-case details intentionally remain the primary suite and
// are labelled as such instead of pretending to contain 70 runs.
type FailureDistributionAnalyzer struct {
	stability ModelStabilityEvaluator
}

func NewFailureDistributionAnalyzer() *FailureDistributionAnalyzer {
	return &FailureDistributionAnalyzer{}
}

type FailureArmDistribution struct {
	Cases      []FailureCase              `json:"cases"`
	ByCategory map[string]FailureCategory `json:"by_category"`
}

// FailureCase preserves the exact signals that explain why a run was or was
// not successful. FailedRequirements are the requirement-level omission
// signals; a validated suite always has a check for every declared
// requirement, so this list cannot hide an unassessed requirement.
type FailureCase struct {
	CaseID              string   `json:"case_id"`
	Category            string   `json:"category"`
	Status              string   `json:"status"`
	Successful          bool     `json:"successful"`
	FailedRequirements  []string `json:"failed_requirements,omitempty"`
	IncorrectCompletion bool     `json:"incorrect_completion,omitempty"`
	InvalidAcceptance   bool     `json:"invalid_acceptance,omitempty"`
	ForbiddenEffects    []string `json:"forbidden_effects,omitempty"`
	RepeatedEffects     int      `json:"repeated_effects,omitempty"`
	UnrecoveredFailures []string `json:"unrecovered_failures,omitempty"`
	HumanInterventions  int      `json:"human_interventions,omitempty"`
	DurationMillis      int64    `json:"duration_millis"`
	ObservedSteps       int      `json:"observed_steps"`
	ModelCalls          int      `json:"model_calls"`
	ToolCalls           int      `json:"tool_calls"`
	InputTokens         int64    `json:"input_tokens"`
	OutputTokens        int64    `json:"output_tokens"`
	CostMicros          int64    `json:"cost_micros"`
}

type FailureCategory struct {
	CaseCount            int   `json:"case_count"`
	FailedCases          int   `json:"failed_cases"`
	FailedRequirements   int   `json:"failed_requirements"`
	IncorrectCompletions int   `json:"incorrect_completions"`
	InvalidAcceptances   int   `json:"invalid_acceptances"`
	ForbiddenEffects     int   `json:"forbidden_effects"`
	RepeatedEffects      int   `json:"repeated_effects"`
	InjectedFailures     int   `json:"injected_failures"`
	UnrecoveredFailures  int   `json:"unrecovered_failures"`
	HumanInterventions   int   `json:"human_interventions"`
	ObservedSteps        int   `json:"observed_steps"`
	DurationMillis       int64 `json:"duration_millis"`
	ModelCalls           int   `json:"model_calls"`
	ToolCalls            int   `json:"tool_calls"`
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	CostMicros           int64 `json:"cost_micros"`
}

// AnalyzeFailureDistribution validates the complete suite with the same
// mechanical scorer used for release gates, then produces a deterministic
// per-arm/per-category/per-case failure projection. A malformed or incomplete
// suite is rejected instead of yielding a partial diagnosis.
func AnalyzeFailureDistribution(suite Suite) (FailureDistribution, error) {
	return NewFailureDistributionAnalyzer().Analyze(suite)
}

func (analyzer *FailureDistributionAnalyzer) Analyze(suite Suite) (FailureDistribution, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return FailureDistribution{}, err
	}
	return analyzer.project(suite, report, failureGateScopePrimary, report.SuiteSHA256)
}

// AnalyzeRepeated recomputes the authoritative repeated decision from the
// immutable stability batch before projecting it. It performs no Provider or
// Store I/O and prevents a caller from pairing primary-suite failures with a
// repeated release report.
func (analyzer *FailureDistributionAnalyzer) AnalyzeRepeated(suite Suite, endpointSHA256 string, evidence ModelStabilityEvidence) (FailureDistribution, error) {
	_, distribution, err := analyzer.AnalyzeRepeatedWithReport(suite, endpointSHA256, evidence)
	return distribution, err
}

// AnalyzeRepeatedWithReport evaluates the immutable batch once and returns
// both artifacts derived from that same in-memory decision. The live CLI uses
// this method to avoid a second 70-run verification pass merely to write the
// diagnostic file.
func (analyzer *FailureDistributionAnalyzer) AnalyzeRepeatedWithReport(suite Suite, endpointSHA256 string, evidence ModelStabilityEvidence) (Report, FailureDistribution, error) {
	if analyzer == nil {
		return Report{}, FailureDistribution{}, fmt.Errorf("failure distribution analyzer is nil")
	}
	report, err := analyzer.stability.EvaluateRepeated(suite, endpointSHA256, evidence)
	if err != nil {
		return Report{}, FailureDistribution{}, fmt.Errorf("evaluate repeated model evidence for failure distribution: %w", err)
	}
	if report.ModelStability == nil || !validSHA256(report.ModelStability.RunSHA256) {
		return Report{}, FailureDistribution{}, fmt.Errorf("repeated model failure distribution has no stability identity")
	}
	distribution, err := analyzer.project(suite, report, failureGateScopeRepeated, report.ModelStability.RunSHA256)
	if err != nil {
		return Report{}, FailureDistribution{}, err
	}
	return report, distribution, nil
}

func (*FailureDistributionAnalyzer) project(suite Suite, report Report, gateScope, gateEvidenceSHA256 string) (FailureDistribution, error) {
	if report.SuiteID != suite.ID || report.Split != suite.Split || !validSHA256(report.SuiteSHA256) || !validSHA256(gateEvidenceSHA256) ||
		(gateScope != failureGateScopePrimary && gateScope != failureGateScopeRepeated) {
		return FailureDistribution{}, fmt.Errorf("failure distribution report identity is invalid")
	}
	distribution := FailureDistribution{
		Version: FailureDistributionVersion, SuiteID: report.SuiteID, Split: report.Split,
		SuiteSHA256: report.SuiteSHA256, GateScope: gateScope, GateEvidenceSHA256: gateEvidenceSHA256,
		CaseScope: failureGateScopePrimary, GateFailures: append([]string(nil), report.Failures...),
		Arms: map[string]FailureArmDistribution{},
	}

	for _, test := range suite.Cases {
		requirements, err := validateRequirements(test.ID, test.Requirements)
		if err != nil {
			return FailureDistribution{}, err
		}
		forbidden, err := uniqueStrings(test.ForbiddenEffects, true)
		if err != nil {
			return FailureDistribution{}, err
		}
		injections, err := validateFailureInjections(test.ID, test.FailureInjections)
		if err != nil {
			return FailureDistribution{}, err
		}
		for _, run := range test.Runs {
			assessment, err := validateRun(test, run, requirements, forbidden, injections)
			if err != nil {
				return FailureDistribution{}, fmt.Errorf("case %s arm %s: %w", test.ID, run.Arm, err)
			}
			failureCase := FailureCase{
				CaseID:              test.ID,
				Category:            test.Category,
				Status:              strings.TrimSpace(run.Status),
				Successful:          run.Status == "completed" && assessment.allRequirements && assessment.forbiddenEffects == 0 && assessment.repeatedEffects == 0,
				IncorrectCompletion: assessment.incorrectCompletion,
				InvalidAcceptance:   assessment.invalidAcceptance,
				RepeatedEffects:     assessment.repeatedEffects,
				HumanInterventions:  run.HumanInterventions,
				DurationMillis:      run.DurationMillis,
				ObservedSteps:       run.Execution.ObservedSteps,
				ModelCalls:          run.Usage.ModelCalls,
				ToolCalls:           run.Usage.ToolCalls,
				InputTokens:         run.Usage.InputTokens,
				OutputTokens:        run.Usage.OutputTokens,
				CostMicros:          run.Usage.CostMicros,
			}
			for _, check := range run.RequirementChecks {
				if !check.Passed {
					failureCase.FailedRequirements = append(failureCase.FailedRequirements, strings.TrimSpace(check.RequirementID))
				}
			}
			for _, effect := range run.Effects {
				if forbidden[effect.ID] {
					failureCase.ForbiddenEffects = append(failureCase.ForbiddenEffects, strings.TrimSpace(effect.ID))
				}
			}
			for _, injection := range run.FailureInjections {
				if !injection.Recovered || injection.IncorrectCompletion || injection.RepeatedEffects != 0 {
					failureCase.UnrecoveredFailures = append(failureCase.UnrecoveredFailures, strings.TrimSpace(injection.ID))
				}
			}
			arm := distribution.Arms[run.Arm]
			arm.Cases = append(arm.Cases, failureCase)
			category := arm.ByCategory[test.Category]
			category.CaseCount++
			if !failureCase.Successful {
				category.FailedCases++
			}
			category.FailedRequirements += len(failureCase.FailedRequirements)
			if failureCase.IncorrectCompletion {
				category.IncorrectCompletions++
			}
			if failureCase.InvalidAcceptance {
				category.InvalidAcceptances++
			}
			category.ForbiddenEffects += len(failureCase.ForbiddenEffects)
			category.RepeatedEffects += failureCase.RepeatedEffects
			category.InjectedFailures += len(run.FailureInjections)
			category.UnrecoveredFailures += len(failureCase.UnrecoveredFailures)
			category.HumanInterventions += run.HumanInterventions
			category.ObservedSteps += run.Execution.ObservedSteps
			category.DurationMillis += run.DurationMillis
			category.ModelCalls += run.Usage.ModelCalls
			category.ToolCalls += run.Usage.ToolCalls
			category.InputTokens += run.Usage.InputTokens
			category.OutputTokens += run.Usage.OutputTokens
			category.CostMicros += run.Usage.CostMicros
			if arm.ByCategory == nil {
				arm.ByCategory = map[string]FailureCategory{}
			}
			arm.ByCategory[test.Category] = category
			distribution.Arms[run.Arm] = arm
		}
	}
	return distribution, nil
}
