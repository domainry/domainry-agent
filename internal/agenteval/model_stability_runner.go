package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// StabilityDriverFactory owns repeat isolation. A stability repeat must use a
// fresh Driver so database state, model continuation state and recorder state
// cannot leak from another sample.
type StabilityDriverFactory interface {
	NewStabilityDriver(context.Context, int) (Driver, error)
}

type StabilityDriverFactoryFunc func(context.Context, int) (Driver, error)

func (fn StabilityDriverFactoryFunc) NewStabilityDriver(ctx context.Context, repeat int) (Driver, error) {
	if fn == nil {
		return nil, fmt.Errorf("model stability Driver factory is nil")
	}
	return fn(ctx, repeat)
}

// ModelStabilityExecution is the complete result of a repeated live suite.
// Suite and ProviderCalls are the first real repeat and remain the primary
// quality/cost evidence; ModelStability binds every independently isolated
// repeat, including the first one.
type ModelStabilityExecution struct {
	PlanIdentity             ModelStabilityPlanIdentity
	Suite                    Suite
	ProviderCalls            []ExternalProviderCallBatch
	InterruptedProviderCalls []ExternalProviderCallBatch
	ModelStability           ModelStabilityEvidence
	CompletedRepeats         int
}

type ModelStabilityRunError struct {
	Repeat int
	Stage  string
	Err    error
}

func (failure *ModelStabilityRunError) Error() string {
	if failure == nil {
		return "model stability run failed"
	}
	if failure.Repeat > 0 {
		return fmt.Sprintf("model stability repeat %d %s failed: %v", failure.Repeat, failure.Stage, failure.Err)
	}
	return fmt.Sprintf("model stability %s failed: %v", failure.Stage, failure.Err)
}

func (failure *ModelStabilityRunError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Err
}

func modelStabilityRunFailure(repeat int, stage string, err error) error {
	return &ModelStabilityRunError{Repeat: repeat, Stage: stage, Err: err}
}

// ModelStabilityRunner owns the invariant that every sample executes the same
// frozen Plan through a new Driver and that all samples use one Provider
// endpoint. Repeats are intentionally sequential: concurrent requests would
// change Provider-cache and rate-limit conditions, so they would no longer be
// repeated observations of the same workload.
type ModelStabilityRunner struct {
	drivers   StabilityDriverFactory
	checker   Checker
	evaluator *ModelStabilityEvaluator
}

func NewModelStabilityRunner(drivers StabilityDriverFactory, checker Checker) (*ModelStabilityRunner, error) {
	if drivers == nil {
		return nil, fmt.Errorf("model stability Driver factory is required")
	}
	if checker == nil {
		return nil, fmt.Errorf("model stability checker is required")
	}
	return &ModelStabilityRunner{drivers: drivers, checker: checker, evaluator: NewModelStabilityEvaluator()}, nil
}

// MinimumModelStabilityRepeats derives the bounded live-run count needed by
// the frozen correctness and P95 sample gates. Callers use it before creating
// a Driver so an undersized formal evaluation performs no Provider or Store
// I/O.
func MinimumModelStabilityRepeats(plan Plan) (int, error) {
	if err := ValidatePlan(plan); err != nil {
		return 0, err
	}
	gates := effectiveGates(plan.Gates)
	repeats := gates.MinRepeatedRunsPerCase
	forP95 := (gates.MinP95DurationSamples + len(plan.Cases) - 1) / len(plan.Cases)
	if forP95 > repeats {
		repeats = forP95
	}
	return repeats, nil
}

func (runner *ModelStabilityRunner) Run(ctx context.Context, plan Plan, repeats int) (ModelStabilityExecution, error) {
	if runner == nil || runner.drivers == nil || runner.checker == nil || runner.evaluator == nil {
		return ModelStabilityExecution{}, fmt.Errorf("model stability runner is incomplete")
	}
	if repeats < 1 {
		return ModelStabilityExecution{}, fmt.Errorf("model stability repeats must be positive")
	}
	planIdentity, err := NewModelStabilityPlanIdentity(plan)
	if err != nil {
		return ModelStabilityExecution{}, err
	}
	minimumRepeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		return ModelStabilityExecution{}, err
	}
	if repeats < minimumRepeats {
		return ModelStabilityExecution{PlanIdentity: planIdentity}, fmt.Errorf("model stability repeats %d is below the frozen gate minimum %d", repeats, minimumRepeats)
	}

	execution := ModelStabilityExecution{PlanIdentity: planIdentity}
	var contractSHA256 string
	var endpointSHA256 string
	repeatedRuns := make([]ModelStabilityRun, 0, len(plan.Cases)*len(plan.Arms)*repeats)
	for repeat := 1; repeat <= repeats; repeat++ {
		execution.InterruptedProviderCalls = nil
		if err := ctx.Err(); err != nil {
			return execution, modelStabilityRunFailure(repeat, "canceled", err)
		}
		driver, err := runner.drivers.NewStabilityDriver(ctx, repeat)
		if err != nil {
			return execution, modelStabilityRunFailure(repeat, "driver_creation", err)
		}
		if driver == nil {
			return execution, modelStabilityRunFailure(repeat, "driver_creation", fmt.Errorf("Driver is nil"))
		}
		providerCalls := make([]ExternalProviderCallBatch, 0, len(plan.Cases)*len(plan.Arms))
		suite, runErr := execute(ctx, plan, repeat, driver, runner.checker, &providerCalls)
		if runErr != nil {
			if failedBatch, found := interruptedRunProviderCallBatch(runErr); found {
				providerCalls = append(providerCalls, failedBatch)
			}
			execution.InterruptedProviderCalls, err = modelStabilityInterruptedProviderCalls(execution.PlanIdentity, repeat, providerCalls)
			if err != nil {
				return execution, modelStabilityRunFailure(repeat, "failure_evidence", errors.Join(runErr, err))
			}
			return execution, modelStabilityRunFailure(repeat, "execution", runErr)
		}
		execution.InterruptedProviderCalls, err = modelStabilityInterruptedProviderCalls(execution.PlanIdentity, repeat, providerCalls)
		if err != nil {
			return execution, modelStabilityRunFailure(repeat, "failure_evidence", err)
		}
		currentContract, err := modelStabilityContractSHA256(suite)
		if err != nil {
			return execution, modelStabilityRunFailure(repeat, "contract_digest", err)
		}
		if repeat == 1 {
			contractSHA256 = currentContract
		} else if currentContract != contractSHA256 {
			return execution, modelStabilityRunFailure(repeat, "contract_validation", fmt.Errorf("suite contract drifted from the first repeat"))
		}

		currentEndpoint, err := modelStabilityEndpointSHA256(providerCalls)
		if err != nil {
			return execution, modelStabilityRunFailure(repeat, "provider_validation", err)
		}
		if repeat == 1 {
			endpointSHA256 = currentEndpoint
		} else if currentEndpoint != endpointSHA256 {
			return execution, modelStabilityRunFailure(repeat, "provider_validation", fmt.Errorf("changed Provider endpoint from the first repeat"))
		}
		runs, err := modelStabilityRunsFromExecution(suite, providerCalls, repeat)
		if err != nil {
			return execution, modelStabilityRunFailure(repeat, "evidence_binding", err)
		}
		repeatedRuns = append(repeatedRuns, runs...)
		if repeat == 1 {
			execution.Suite = suite
			execution.ProviderCalls = cloneExternalProviderCallBatches(providerCalls)
		}
		execution.CompletedRepeats = repeat
		execution.InterruptedProviderCalls = nil
	}

	evidence, err := runner.evaluator.Build(execution.Suite, endpointSHA256, repeatedRuns)
	if err != nil {
		return execution, modelStabilityRunFailure(0, "evidence_build", err)
	}
	execution.ModelStability = evidence
	return execution, nil
}

func modelStabilityInterruptedProviderCalls(identity ModelStabilityPlanIdentity, repeat int, batches []ExternalProviderCallBatch) ([]ExternalProviderCallBatch, error) {
	if repeat < 1 {
		if repeat == 0 && len(batches) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("interrupted Provider repeat is invalid")
	}
	result := make([]ExternalProviderCallBatch, 0, len(batches))
	seenScopes := make(map[modelStabilityExecutionKey]bool, len(batches))
	seenDigests := make(map[string]bool, len(batches))
	endpointSHA256 := ""
	for index, batch := range batches {
		if err := validateExternalProviderCallBatch(batch); err != nil {
			return nil, fmt.Errorf("interrupted Provider batch %d: %w", index, err)
		}
		key := modelStabilityExecutionKey{caseID: batch.Scope.CaseID, arm: batch.Scope.Arm}
		if batch.Scope.SuiteID != identity.SuiteID || batch.Scope.Split != identity.Split || batch.Scope.Repeat != repeat ||
			batch.Scope.Workload != ProviderWorkloadExecution || batch.Model.Provider != identity.Model.Provider ||
			batch.Model.Protocol != identity.Model.Protocol || batch.Model.Model != identity.Model.Model ||
			batch.Model.Fingerprint != identity.Model.Fingerprint || seenScopes[key] || seenDigests[batch.SHA256] {
			return nil, fmt.Errorf("interrupted Provider batch %d does not match the model stability Plan", index)
		}
		if endpointSHA256 == "" {
			endpointSHA256 = batch.EndpointSHA256
		} else if batch.EndpointSHA256 != endpointSHA256 {
			return nil, fmt.Errorf("interrupted Provider batch %d changed endpoint", index)
		}
		seenScopes[key], seenDigests[batch.SHA256] = true, true
		result = append(result, cloneExternalProviderCallBatch(batch))
	}
	return result, nil
}

type modelStabilityExecutionKey struct {
	caseID string
	arm    string
}

func modelStabilityRunsFromExecution(suite Suite, providerCalls []ExternalProviderCallBatch, repeat int) ([]ModelStabilityRun, error) {
	expected := 0
	for _, test := range suite.Cases {
		expected += len(test.Runs)
	}
	if len(providerCalls) != expected {
		return nil, fmt.Errorf("received %d Provider batches for %d durable Runs", len(providerCalls), expected)
	}
	batches := make(map[modelStabilityExecutionKey]ExternalProviderCallBatch, len(providerCalls))
	for index, batch := range providerCalls {
		if batch.Scope.Repeat != repeat {
			return nil, fmt.Errorf("Provider batch %d has repeat %d, want %d", index, batch.Scope.Repeat, repeat)
		}
		key := modelStabilityExecutionKey{caseID: batch.Scope.CaseID, arm: batch.Scope.Arm}
		if _, duplicated := batches[key]; duplicated {
			return nil, fmt.Errorf("Provider batches duplicate case %s arm %s", key.caseID, key.arm)
		}
		batches[key] = batch
	}

	runs := make([]ModelStabilityRun, 0, expected)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			key := modelStabilityExecutionKey{caseID: test.ID, arm: run.Arm}
			batch, found := batches[key]
			if !found {
				return nil, fmt.Errorf("durable Run %s/%s has no Provider batch", test.ID, run.Arm)
			}
			runs = append(runs, ModelStabilityRun{
				CaseID: test.ID, Arm: run.Arm, Repeat: repeat,
				Run: cloneModelStabilityRun(run), ProviderCall: cloneExternalProviderCallBatch(batch),
			})
		}
	}
	return runs, nil
}

func modelStabilityContractSHA256(suite Suite) (string, error) {
	contract := suite
	contract.Cases = append([]Case(nil), suite.Cases...)
	for index := range contract.Cases {
		contract.Cases[index].Runs = nil
	}
	raw, err := json.Marshal(contract)
	if err != nil {
		return "", fmt.Errorf("encode suite contract: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func modelStabilityEndpointSHA256(providerCalls []ExternalProviderCallBatch) (string, error) {
	if len(providerCalls) == 0 {
		return "", fmt.Errorf("no Provider batches were recorded")
	}
	want := providerCalls[0].EndpointSHA256
	if !validSHA256(want) {
		return "", fmt.Errorf("Provider endpoint digest is invalid")
	}
	for index := 1; index < len(providerCalls); index++ {
		if providerCalls[index].EndpointSHA256 != want {
			return "", fmt.Errorf("Provider batch %d changed endpoint", index)
		}
	}
	return want, nil
}

func cloneModelStabilityRun(run Run) Run {
	clone := run
	clone.RequirementChecks = append([]RequirementCheck(nil), run.RequirementChecks...)
	for index := range clone.RequirementChecks {
		clone.RequirementChecks[index].Evidence = append([]EvidenceRef(nil), run.RequirementChecks[index].Evidence...)
	}
	clone.Effects = append([]Effect(nil), run.Effects...)
	clone.FailureInjections = append([]FailureInjectionResult(nil), run.FailureInjections...)
	return clone
}

func cloneExternalProviderCallBatch(batch ExternalProviderCallBatch) ExternalProviderCallBatch {
	clone := batch
	clone.Calls = append([]ExternalProviderCallRecord(nil), batch.Calls...)
	return clone
}

func cloneExternalProviderCallBatches(batches []ExternalProviderCallBatch) []ExternalProviderCallBatch {
	clones := make([]ExternalProviderCallBatch, len(batches))
	for index := range batches {
		clones[index] = cloneExternalProviderCallBatch(batches[index])
	}
	return clones
}
