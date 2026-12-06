package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type recordingStabilityDriverFactory struct {
	repeats             []int
	failRepeat          int
	driftEndpoint       int
	failExecutionRepeat int
	failExecutionError  error
}

func (factory *recordingStabilityDriverFactory) NewStabilityDriver(_ context.Context, repeat int) (Driver, error) {
	factory.repeats = append(factory.repeats, repeat)
	if repeat == factory.failRepeat {
		return nil, fmt.Errorf("injected Driver construction failure")
	}
	endpoint := digestString("endpoint-a")
	if repeat == factory.driftEndpoint {
		endpoint = digestString("endpoint-b")
	}
	return DriverFunc(func(_ context.Context, request RunRequest) (DriverResult, error) {
		result, err := (&fixtureDriver{}).Run(context.Background(), request)
		if err != nil {
			return DriverResult{}, err
		}
		result.Run.Execution = ExecutionEvidence{
			TrajectorySHA256:      result.Run.Execution.TrajectorySHA256,
			ObservedSteps:         result.Run.Execution.ObservedSteps,
			ProviderCallMode:      ProviderCallModeExternal,
			ExternalProviderCalls: 1,
			LiveToolExecutions:    result.Run.Usage.ToolCalls,
			LiveToolInteractions:  result.Run.Usage.ToolCalls,
		}
		call := ExternalProviderCallRecord{
			Sequence: 1, Kind: fixtureCallStep, Purpose: "execution",
			ReasoningEffort: result.Run.Model.ReasoningEffort, MaxOutputTokens: 4096,
			RequestSHA256:  digestString(fmt.Sprintf("request-%s-%s-%d", request.Case.ID, request.Arm.Arm, repeat)),
			ResponseSHA256: validDigest(), UsageSHA256: validDigest(), ServedModel: result.Run.Model.Model,
			InputTokens: result.Run.Usage.InputTokens, OutputTokens: result.Run.Usage.OutputTokens,
			CacheReadTokens: result.Run.Usage.CacheReadTokens, CacheWriteTokens: result.Run.Usage.CacheWriteTokens,
			CostMicros: result.Run.Usage.CostMicros, Succeeded: true, DurationMicros: int64(1_000 + repeat), FirstTokenMicros: 100,
		}
		batch := ExternalProviderCallBatch{
			Version: ExternalProviderCallBatchVersion,
			Scope: ExternalProviderCallScope{
				SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat,
				CaseID: request.Case.ID, Arm: request.Arm.Arm, Workload: ProviderWorkloadExecution,
			},
			FactoryVersion: "stability-runner-test.v1", EndpointSHA256: endpoint,
			ChatMaxOutputTokensField: testChatMaxOutputTokensField(result.Run.Model.Protocol),
			Model: agentsdk.ConversationModelIdentity{
				Provider: result.Run.Model.Provider, Protocol: result.Run.Model.Protocol,
				Model: result.Run.Model.Model, Fingerprint: result.Run.Model.Fingerprint,
			},
			ServedModel: call.ServedModel, Calls: []ExternalProviderCallRecord{call},
		}
		batch.SHA256 = externalProviderBatchDigest(batch)
		result.Run.Execution.ProviderRecordSHA256 = batch.SHA256
		if repeat == factory.failExecutionRepeat {
			failure, failureErr := NewInterruptedRunProviderCallError(factory.failExecutionError, batch)
			if failureErr != nil {
				return DriverResult{}, failureErr
			}
			return DriverResult{}, failure
		}
		result.ProviderCallBatch = &batch
		return result, nil
	}), nil
}

func TestMinimumModelStabilityRepeatsCoversP95SampleFloor(t *testing.T) {
	plan := passingPlan()
	repeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		t.Fatal(err)
	}
	if repeats != 15 || repeats*len(plan.Cases) < plan.Gates.MinP95DurationSamples {
		t.Fatalf("repeats=%d cases=%d p95 floor=%d", repeats, len(plan.Cases), plan.Gates.MinP95DurationSamples)
	}
	factory := &recordingStabilityDriverFactory{}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Run(t.Context(), plan, repeats-1); err == nil || !strings.Contains(err.Error(), "below the frozen gate minimum") {
		t.Fatalf("undersized stability run error=%v", err)
	}
	if len(factory.repeats) != 0 {
		t.Fatalf("undersized stability run created Drivers: %v", factory.repeats)
	}
}

func TestModelStabilityRunnerExecutesFreshSequentialRepeats(t *testing.T) {
	plan := passingPlan()
	for index := range plan.Cases {
		plan.Cases[index].Mode = ModeIsolatedEffect
	}
	factory := &recordingStabilityDriverFactory{}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	minimumRepeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := runner.Run(t.Context(), plan, minimumRepeats)
	if err != nil {
		t.Fatal(err)
	}
	wantRepeats := make([]int, minimumRepeats)
	for index := range wantRepeats {
		wantRepeats[index] = index + 1
	}
	if !reflect.DeepEqual(factory.repeats, wantRepeats) {
		t.Fatalf("Driver repeats=%v", factory.repeats)
	}
	wantPrimary := len(plan.Cases) * len(plan.Arms)
	wantRepeated := wantPrimary * minimumRepeats
	if execution.CompletedRepeats != minimumRepeats || len(execution.ProviderCalls) != wantPrimary || len(execution.ModelStability.Runs) != wantRepeated {
		t.Fatalf("primary Provider batches=%d repeated Runs=%d", len(execution.ProviderCalls), len(execution.ModelStability.Runs))
	}
	if err = execution.PlanIdentity.Validate(); err != nil || execution.PlanIdentity.SourceCommit != plan.SourceCommit || execution.PlanIdentity.Model != plan.Cases[0].Model {
		t.Fatalf("Plan identity=%+v err=%v", execution.PlanIdentity, err)
	}
	for _, batch := range execution.ProviderCalls {
		if batch.Scope.Repeat != 1 {
			t.Fatalf("primary Provider repeat=%d", batch.Scope.Repeat)
		}
	}
	report, err := NewModelStabilityEvaluator().Verify(execution.Suite, digestString("endpoint-a"), execution.ModelStability)
	if err != nil {
		t.Fatal(err)
	}
	if report.Arms[ArmDomainry].MinimumRunsPerCase != minimumRepeats {
		t.Fatalf("stability report=%+v", report.Arms[ArmDomainry])
	}

	// Returned primary evidence and stability evidence must not alias.
	execution.ProviderCalls[0].Calls[0].DurationMicros++
	if execution.ModelStability.Runs[0].ProviderCall.Calls[0].DurationMicros == execution.ProviderCalls[0].Calls[0].DurationMicros {
		t.Fatal("primary and repeated Provider evidence share mutable call storage")
	}
}

func TestModelStabilityRunnerReturnsFactoryAndEndpointErrors(t *testing.T) {
	plan := passingPlan()
	for index := range plan.Cases {
		plan.Cases[index].Mode = ModeIsolatedEffect
	}

	factory := &recordingStabilityDriverFactory{failRepeat: 2}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	minimumRepeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := runner.Run(t.Context(), plan, minimumRepeats)
	if err == nil || !strings.Contains(err.Error(), "repeat 2") || !strings.Contains(err.Error(), "injected Driver") {
		t.Fatalf("factory error lost repeat context: %v", err)
	}
	if partial.CompletedRepeats != 1 || partial.Suite.ID == "" || len(partial.ProviderCalls) != len(plan.Cases)*len(plan.Arms) || len(partial.ModelStability.Runs) != 0 {
		t.Fatalf("partial execution did not preserve the completed primary repeat: %+v", partial)
	}
	report, reportErr := Evaluate(partial.Suite)
	if reportErr != nil {
		t.Fatal(reportErr)
	}
	failure, failureErr := NewModelStabilityFailureEvidence(partial, minimumRepeats, report.SuiteSHA256, err)
	if failureErr != nil {
		t.Fatal(failureErr)
	}
	if failure.Status != "failed" || failure.Stage != "driver_creation" || failure.FailedRepeat != 2 || failure.CompletedRepeats != 1 || failure.RequiredRepeats != minimumRepeats || failure.PrimarySuiteSHA256 != report.SuiteSHA256 || failure.Plan != partial.PlanIdentity {
		t.Fatalf("failure evidence=%+v", failure)
	}

	factory = &recordingStabilityDriverFactory{driftEndpoint: 2}
	runner, err = NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Run(t.Context(), plan, minimumRepeats); err == nil || !strings.Contains(err.Error(), "changed Provider endpoint") {
		t.Fatalf("endpoint drift was not rejected: %v", err)
	}
}

func TestModelStabilityFailureBindsPlanBeforeFirstDriverAndOmitsInputs(t *testing.T) {
	plan := passingPlan()
	plan.Cases[0].Input = json.RawMessage(`{"private":"never-persist-this-input"}`)
	factory := &recordingStabilityDriverFactory{failRepeat: 1}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	minimumRepeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		t.Fatal(err)
	}
	execution, runErr := runner.Run(t.Context(), plan, minimumRepeats)
	if runErr == nil || execution.CompletedRepeats != 0 {
		t.Fatalf("execution=%+v err=%v", execution, runErr)
	}
	failure, err := NewModelStabilityFailureEvidence(execution, minimumRepeats, "", runErr)
	if err != nil {
		t.Fatal(err)
	}
	if failure.Plan.SuiteID != plan.ID || failure.Plan.SourceCommit != plan.SourceCommit || failure.Plan.Model != plan.Cases[0].Model || !validSHA256(failure.Plan.PlanSHA256) {
		t.Fatalf("failure Plan identity=%+v", failure.Plan)
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "never-persist-this-input") {
		t.Fatal("failure evidence leaked a scenario input")
	}
	tampered := execution
	tampered.PlanIdentity.SourceCommit = ""
	if _, err = NewModelStabilityFailureEvidence(tampered, minimumRepeats, "", runErr); err == nil || !strings.Contains(err.Error(), "Plan identity") {
		t.Fatalf("incomplete Plan identity was accepted: %v", err)
	}
}

func TestModelStabilityRunnerRejectsMixedModelPlanBeforeDriverCreation(t *testing.T) {
	plan := passingPlan()
	plan.Cases[1].Model.Model = "another-model"
	factory := &recordingStabilityDriverFactory{}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Run(t.Context(), plan, 2); err == nil || !strings.Contains(err.Error(), "one frozen model identity") {
		t.Fatalf("mixed-model stability Plan was accepted: %v", err)
	}
	if len(factory.repeats) != 0 {
		t.Fatalf("Driver was created before mixed-model rejection: %v", factory.repeats)
	}
}

func TestModelStabilityRunnerPreservesInterruptedProviderCallsWithoutForgingRun(t *testing.T) {
	plan := passingPlan()
	for index := range plan.Cases {
		plan.Cases[index].Mode = ModeIsolatedEffect
	}
	cause := errors.New("injected Driver timeout")
	factory := &recordingStabilityDriverFactory{failExecutionRepeat: 1, failExecutionError: cause}
	runner, err := NewModelStabilityRunner(factory, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	minimumRepeats, err := MinimumModelStabilityRepeats(plan)
	if err != nil {
		t.Fatal(err)
	}
	execution, runErr := runner.Run(t.Context(), plan, minimumRepeats)
	if !errors.Is(runErr, cause) || execution.CompletedRepeats != 0 || execution.Suite.ID != "" || len(execution.ProviderCalls) != 0 {
		t.Fatalf("execution=%+v err=%v", execution, runErr)
	}
	if len(execution.InterruptedProviderCalls) != 1 || execution.InterruptedProviderCalls[0].Scope.Repeat != 1 || execution.InterruptedProviderCalls[0].Scope.CaseID != plan.Cases[0].ID {
		t.Fatalf("interrupted calls=%+v", execution.InterruptedProviderCalls)
	}
	failure, err := NewModelStabilityFailureEvidence(execution, minimumRepeats, "", runErr)
	if err != nil {
		t.Fatal(err)
	}
	if len(failure.InterruptedProviderCalls) != 1 || failure.InterruptedProviderCalls[0].SHA256 != execution.InterruptedProviderCalls[0].SHA256 {
		t.Fatalf("failure evidence=%+v", failure)
	}
	tampered := execution
	tampered.InterruptedProviderCalls = cloneExternalProviderCallBatches(execution.InterruptedProviderCalls)
	tampered.InterruptedProviderCalls[0].Scope.Repeat = 2
	if _, err = NewModelStabilityFailureEvidence(tampered, minimumRepeats, "", runErr); err == nil || !strings.Contains(err.Error(), "Provider evidence") {
		t.Fatalf("mismatched interrupted Provider evidence was accepted: %v", err)
	}
}

func digestString(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
