package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type fixtureDriver struct {
	requests []RunRequest
	drift    bool
}

func (driver *fixtureDriver) Run(_ context.Context, request RunRequest) (DriverResult, error) {
	driver.requests = append(driver.requests, request)
	passed := request.Arm.Arm != ArmBaseline
	run := fixtureRun(request.Arm.Arm, passed, map[string]int64{ArmBaseline: 1000, ArmDomainry: 800, ArmOracle: 1200}[request.Arm.Arm], map[string]int64{ArmBaseline: 100, ArmDomainry: 110, ArmOracle: 90}[request.Arm.Arm], request.Case.FailureInjections)
	run.RequirementChecks = nil
	run.ConfigVersion = request.Arm.ConfigVersion
	run.Model, run.Budget = request.Case.Model, request.Case.Budget
	if driver.drift {
		run.Model.Fingerprint = "drifted"
	}
	fact, err := SealFact("fixture", request.Case.ID+"-"+request.Arm.Arm, map[string]any{"passed": passed})
	return DriverResult{Run: run, Facts: []Fact{fact}}, err
}

type fixtureChecker struct{}

type managedFixtureDriver struct {
	fixtureDriver
	runErr       error
	closeErr     error
	closeCalls   int
	closeContext error
}

func (driver *managedFixtureDriver) Run(ctx context.Context, request RunRequest) (DriverResult, error) {
	if driver.runErr != nil {
		return DriverResult{}, driver.runErr
	}
	return driver.fixtureDriver.Run(ctx, request)
}

func (driver *managedFixtureDriver) Close(ctx context.Context) error {
	driver.closeCalls++
	driver.closeContext = ctx.Err()
	return driver.closeErr
}

func (fixtureChecker) Check(_ context.Context, request CheckRequest) ([]RequirementCheck, error) {
	fact, err := findFact(request.Facts, "fixture", request.Case.ID+"-"+request.Arm.Arm)
	if err != nil {
		return nil, err
	}
	passed := request.Arm.Arm != ArmBaseline
	checks := make([]RequirementCheck, 0, len(request.Case.Requirements))
	for _, requirement := range request.Case.Requirements {
		check := RequirementCheck{RequirementID: requirement.ID, Passed: passed}
		if passed {
			check.Evidence = []EvidenceRef{{Kind: fact.Kind, ID: fact.ID, SHA256: fact.SHA256}}
		} else {
			check.Basis = "baseline did not finish the requirement"
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func TestExecuteRunsEveryFrozenArmAndProducesScorableSuite(t *testing.T) {
	plan := passingPlan()
	driver := &fixtureDriver{}
	suite, err := Execute(t.Context(), plan, driver, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if len(driver.requests) != len(CoreCategories)*3 || len(suite.Cases) != len(CoreCategories) {
		t.Fatalf("requests=%d cases=%d", len(driver.requests), len(suite.Cases))
	}
	for index, request := range driver.requests {
		wantCase := index / 3
		wantArm := plan.Arms[index%3].Arm
		if request.Case.ID != plan.Cases[wantCase].ID || request.Arm.Arm != wantArm {
			t.Fatalf("request %d=%+v", index, request)
		}
	}
	report, err := Evaluate(suite)
	if err != nil || !report.Passed {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if suite.Cases[0].InputSHA256 == validDigest() || !validSHA256(suite.Cases[0].InputSHA256) {
		t.Fatal("scenario input was not independently hashed")
	}
}

func TestRepeatedExecutionCounterbalancesArmsAndKeepsFrozenSuiteOrder(t *testing.T) {
	plan := passingPlan()
	driver := &fixtureDriver{}
	suite, err := execute(t.Context(), plan, 2, driver, fixtureChecker{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for caseIndex := range plan.Cases {
		requestOffset := caseIndex * len(plan.Arms)
		if driver.requests[requestOffset].Arm.Arm != ArmDomainry || driver.requests[requestOffset+1].Arm.Arm != ArmBaseline {
			t.Fatalf("case %d was not counterbalanced: %+v", caseIndex, driver.requests[requestOffset:requestOffset+len(plan.Arms)])
		}
		for armIndex, arm := range plan.Arms {
			if suite.Cases[caseIndex].Runs[armIndex].Arm != arm.Arm {
				t.Fatalf("suite order drifted at case %d arm %d", caseIndex, armIndex)
			}
		}
	}
}

func TestExecuteRejectsDriverIdentityDrift(t *testing.T) {
	_, err := Execute(t.Context(), passingPlan(), &fixtureDriver{drift: true}, fixtureChecker{})
	if err == nil || !strings.Contains(err.Error(), "drifted from its frozen identity") {
		t.Fatalf("err=%v", err)
	}
}

func TestExecuteClosesManagedDriverOnceAndJoinsExecutionAndCleanupErrors(t *testing.T) {
	runErr := errors.New("injected managed Driver execution failure")
	closeErr := errors.New("injected managed Driver cleanup failure")
	driver := &managedFixtureDriver{runErr: runErr, closeErr: closeErr}
	_, err := Execute(t.Context(), passingPlan(), driver, fixtureChecker{})
	if !errors.Is(err, runErr) || !errors.Is(err, closeErr) {
		t.Fatalf("err=%v", err)
	}
	if driver.closeCalls != 1 || driver.closeContext != nil {
		t.Fatalf("close calls=%d context error=%v", driver.closeCalls, driver.closeContext)
	}
}

func TestExecuteKeepsFailedDriverCaseInTheDenominator(t *testing.T) {
	driver := DriverFunc(func(_ context.Context, request RunRequest) (DriverResult, error) {
		if request.Case.ID == "case-requirement_change" && request.Arm.Arm == ArmDomainry {
			return DriverResult{}, fmt.Errorf("injected fixture failure")
		}
		return (&fixtureDriver{}).Run(context.Background(), request)
	})
	_, err := Execute(t.Context(), passingPlan(), driver, fixtureChecker{})
	if err == nil || !strings.Contains(err.Error(), "case-requirement_change arm domainry") {
		t.Fatalf("err=%v", err)
	}
}

func TestExecutePreflightsTheWholePlanBeforeCallingADriver(t *testing.T) {
	plan := passingPlan()
	plan.Cases[len(plan.Cases)-1].Requirements = nil
	driver := &fixtureDriver{}
	_, err := Execute(t.Context(), plan, driver, fixtureChecker{})
	if err == nil || len(driver.requests) != 0 {
		t.Fatalf("requests=%d err=%v", len(driver.requests), err)
	}
}

func TestExecuteRejectsDriverSelfGradingAndTamperedFacts(t *testing.T) {
	selfGrading := DriverFunc(func(_ context.Context, request RunRequest) (DriverResult, error) {
		result, err := (&fixtureDriver{}).Run(context.Background(), request)
		result.Run.RequirementChecks = []RequirementCheck{{RequirementID: "done", Passed: true}}
		return result, err
	})
	if _, err := Execute(t.Context(), passingPlan(), selfGrading, fixtureChecker{}); err == nil || !strings.Contains(err.Error(), "grade its own run") {
		t.Fatalf("err=%v", err)
	}
	tampered := DriverFunc(func(_ context.Context, request RunRequest) (DriverResult, error) {
		result, err := (&fixtureDriver{}).Run(context.Background(), request)
		result.Facts[0].Data = json.RawMessage(`{"passed":false}`)
		return result, err
	})
	if _, err := Execute(t.Context(), passingPlan(), tampered, fixtureChecker{}); err == nil || !strings.Contains(err.Error(), "hash is invalid") {
		t.Fatalf("err=%v", err)
	}
}

func TestExecuteCollectsExternalProviderEvidenceOnlyThroughEvidenceAwareAPI(t *testing.T) {
	plan := passingPlan()
	for index := range plan.Cases {
		plan.Cases[index].Mode = ModeIsolatedEffect
	}
	driver := DriverFunc(func(_ context.Context, request RunRequest) (DriverResult, error) {
		result, err := (&fixtureDriver{}).Run(context.Background(), request)
		if err != nil {
			return DriverResult{}, err
		}
		result.Run.Execution = ExecutionEvidence{
			TrajectorySHA256: result.Run.Execution.TrajectorySHA256, ObservedSteps: result.Run.Execution.ObservedSteps,
			ProviderCallMode: ProviderCallModeExternal, ExternalProviderCalls: 1,
			LiveToolExecutions: result.Run.Usage.ToolCalls, LiveToolInteractions: result.Run.Usage.ToolCalls,
		}
		call := ExternalProviderCallRecord{
			Sequence: 1, Kind: fixtureCallStep, Purpose: "execution", RequestSHA256: validDigest(), ResponseSHA256: validDigest(), UsageSHA256: validDigest(),
			ServedModel: result.Run.Model.Model, ReasoningEffort: result.Run.Model.ReasoningEffort, MaxOutputTokens: 4096,
			InputTokens: result.Run.Usage.InputTokens, OutputTokens: result.Run.Usage.OutputTokens, CacheReadTokens: result.Run.Usage.CacheReadTokens,
			CacheWriteTokens: result.Run.Usage.CacheWriteTokens, CostMicros: result.Run.Usage.CostMicros, Succeeded: true, DurationMicros: 1,
		}
		batch := ExternalProviderCallBatch{
			Version:        ExternalProviderCallBatchVersion,
			Scope:          ExternalProviderCallScope{SuiteID: request.SuiteID, Split: request.Split, CaseID: request.Case.ID, Arm: request.Arm.Arm, Workload: ProviderWorkloadExecution},
			FactoryVersion: "runner-test.v1", EndpointSHA256: validDigest(),
			ChatMaxOutputTokensField: testChatMaxOutputTokensField(result.Run.Model.Protocol),
			Model:                    agentsdk.ConversationModelIdentity{Provider: result.Run.Model.Provider, Protocol: result.Run.Model.Protocol, Model: result.Run.Model.Model, Fingerprint: result.Run.Model.Fingerprint}, ServedModel: call.ServedModel,
			Calls: []ExternalProviderCallRecord{call},
		}
		batch.SHA256 = externalProviderBatchDigest(batch)
		result.Run.Execution.ProviderRecordSHA256 = batch.SHA256
		result.ProviderCallBatch = &batch
		return result, nil
	})
	if _, err := Execute(t.Context(), plan, driver, fixtureChecker{}); err == nil || !strings.Contains(err.Error(), "evidence-blind executor") {
		t.Fatalf("external evidence was silently discarded: %v", err)
	}
	suite, providerCalls, err := ExecuteWithProviderEvidence(t.Context(), plan, driver, fixtureChecker{})
	if err != nil {
		t.Fatal(err)
	}
	want := len(plan.Cases) * len(plan.Arms)
	if len(suite.Cases) != len(plan.Cases) || len(providerCalls) != want {
		t.Fatalf("cases=%d Provider batches=%d want=%d", len(suite.Cases), len(providerCalls), want)
	}
}

type DriverFunc func(context.Context, RunRequest) (DriverResult, error)

func (fn DriverFunc) Run(ctx context.Context, request RunRequest) (DriverResult, error) {
	return fn(ctx, request)
}

func passingPlan() Plan {
	model := Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"}
	budget := Budget{MaxSteps: 8, MaxToolCalls: 8, MaxInputTokens: 32000, MaxOutputTokens: 4000, TimeoutMillis: 30000, MaxCostMicros: 100000}
	cases := make([]Scenario, 0, len(CoreCategories))
	for index, category := range CoreCategories {
		injections := []FailureInjection{}
		if index == 0 {
			injections = []FailureInjection{{ID: "transient-model-error", Stage: "model_request"}}
		}
		input, _ := json.Marshal(map[string]any{"category": category, "synthetic": true})
		cases = append(cases, Scenario{
			ID: "case-" + category, Category: category, Goal: "Complete the frozen scenario", Mode: ModeModelFixture, Input: input, Model: model, Budget: budget,
			Requirements: []Requirement{{ID: "done"}}, FailureInjections: injections,
		})
	}
	return Plan{
		Version: SchemaVersion, ID: "v01-core", Split: "development", DatasetVersion: "v1", ConfigVersion: "harness-v1", SourceCommit: "test-commit", Gates: DefaultGates(),
		Arms: []ArmPlan{{Arm: ArmBaseline, ConfigVersion: "baseline-v1"}, {Arm: ArmDomainry, ConfigVersion: "domainry-v1"}, {Arm: ArmOracle, ConfigVersion: "oracle-v1"}}, Cases: cases,
	}
}
