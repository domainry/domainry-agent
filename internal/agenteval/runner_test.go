package agenteval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type fixtureDriver struct {
	requests []RunRequest
	drift    bool
}

func (driver *fixtureDriver) Run(_ context.Context, request RunRequest) (Run, error) {
	driver.requests = append(driver.requests, request)
	passed := request.Arm.Arm != ArmBaseline
	run := fixtureRun(request.Arm.Arm, passed, map[string]int64{ArmBaseline: 1000, ArmDomainry: 800, ArmOracle: 1200}[request.Arm.Arm], map[string]int64{ArmBaseline: 100, ArmDomainry: 110, ArmOracle: 90}[request.Arm.Arm], request.Case.FailureInjections)
	run.ConfigVersion = request.Arm.ConfigVersion
	run.Model, run.Budget = request.Case.Model, request.Case.Budget
	if driver.drift {
		run.Model.Fingerprint = "drifted"
	}
	return run, nil
}

func TestExecuteRunsEveryFrozenArmAndProducesScorableSuite(t *testing.T) {
	plan := passingPlan()
	driver := &fixtureDriver{}
	suite, err := Execute(t.Context(), plan, driver)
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

func TestExecuteRejectsDriverIdentityDrift(t *testing.T) {
	_, err := Execute(t.Context(), passingPlan(), &fixtureDriver{drift: true})
	if err == nil || !strings.Contains(err.Error(), "drifted from its frozen identity") {
		t.Fatalf("err=%v", err)
	}
}

func TestExecuteKeepsFailedDriverCaseInTheDenominator(t *testing.T) {
	driver := DriverFunc(func(_ context.Context, request RunRequest) (Run, error) {
		if request.Case.ID == "case-requirement_change" && request.Arm.Arm == ArmDomainry {
			return Run{}, fmt.Errorf("injected fixture failure")
		}
		return (&fixtureDriver{}).Run(context.Background(), request)
	})
	_, err := Execute(t.Context(), passingPlan(), driver)
	if err == nil || !strings.Contains(err.Error(), "case-requirement_change arm domainry") {
		t.Fatalf("err=%v", err)
	}
}

func TestExecutePreflightsTheWholePlanBeforeCallingADriver(t *testing.T) {
	plan := passingPlan()
	plan.Cases[len(plan.Cases)-1].Requirements = nil
	driver := &fixtureDriver{}
	_, err := Execute(t.Context(), plan, driver)
	if err == nil || len(driver.requests) != 0 {
		t.Fatalf("requests=%d err=%v", len(driver.requests), err)
	}
}

type DriverFunc func(context.Context, RunRequest) (Run, error)

func (fn DriverFunc) Run(ctx context.Context, request RunRequest) (Run, error) {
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
