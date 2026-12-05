package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	Suite          Suite
	ProviderCalls  []ExternalProviderCallBatch
	ModelStability ModelStabilityEvidence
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

func (runner *ModelStabilityRunner) Run(ctx context.Context, plan Plan, repeats int) (ModelStabilityExecution, error) {
	if runner == nil || runner.drivers == nil || runner.checker == nil || runner.evaluator == nil {
		return ModelStabilityExecution{}, fmt.Errorf("model stability runner is incomplete")
	}
	if repeats < 1 {
		return ModelStabilityExecution{}, fmt.Errorf("model stability repeats must be positive")
	}
	if err := ValidatePlan(plan); err != nil {
		return ModelStabilityExecution{}, fmt.Errorf("validate model stability plan: %w", err)
	}

	var primary Suite
	var primaryProviderCalls []ExternalProviderCallBatch
	var contractSHA256 string
	var endpointSHA256 string
	repeatedRuns := make([]ModelStabilityRun, 0, len(plan.Cases)*len(plan.Arms)*repeats)
	for repeat := 1; repeat <= repeats; repeat++ {
		if err := ctx.Err(); err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("model stability repeat %d canceled: %w", repeat, err)
		}
		driver, err := runner.drivers.NewStabilityDriver(ctx, repeat)
		if err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("create model stability Driver for repeat %d: %w", repeat, err)
		}
		if driver == nil {
			return ModelStabilityExecution{}, fmt.Errorf("model stability Driver for repeat %d is nil", repeat)
		}
		providerCalls := make([]ExternalProviderCallBatch, 0, len(plan.Cases)*len(plan.Arms))
		suite, err := execute(ctx, plan, repeat, driver, runner.checker, &providerCalls)
		if err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("execute model stability repeat %d: %w", repeat, err)
		}
		currentContract, err := modelStabilityContractSHA256(suite)
		if err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("digest model stability repeat %d contract: %w", repeat, err)
		}
		if repeat == 1 {
			primary = suite
			primaryProviderCalls = cloneExternalProviderCallBatches(providerCalls)
			contractSHA256 = currentContract
		} else if currentContract != contractSHA256 {
			return ModelStabilityExecution{}, fmt.Errorf("model stability repeat %d drifted from the first suite contract", repeat)
		}

		currentEndpoint, err := modelStabilityEndpointSHA256(providerCalls)
		if err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("validate model stability repeat %d Provider endpoint: %w", repeat, err)
		}
		if repeat == 1 {
			endpointSHA256 = currentEndpoint
		} else if currentEndpoint != endpointSHA256 {
			return ModelStabilityExecution{}, fmt.Errorf("model stability repeat %d changed Provider endpoint", repeat)
		}
		runs, err := modelStabilityRunsFromExecution(suite, providerCalls, repeat)
		if err != nil {
			return ModelStabilityExecution{}, fmt.Errorf("bind model stability repeat %d: %w", repeat, err)
		}
		repeatedRuns = append(repeatedRuns, runs...)
	}

	evidence, err := runner.evaluator.Build(primary, endpointSHA256, repeatedRuns)
	if err != nil {
		return ModelStabilityExecution{}, fmt.Errorf("build model stability evidence: %w", err)
	}
	return ModelStabilityExecution{Suite: primary, ProviderCalls: primaryProviderCalls, ModelStability: evidence}, nil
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
