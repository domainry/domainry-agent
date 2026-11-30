package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	"github.com/domainry/domainry-agent/internal/agentevalsqlite"
)

func main() {
	input := flag.String("input", "", "path to a Domainry Agent Eval suite JSON file")
	coreRoot := flag.String("core-root", "", "new directory for an isolated seven-category core evaluation")
	coreSplit := flag.String("core-split", "development", "core evaluation split: development or holdout")
	suiteOutput := flag.String("suite-output", "", "new path for the executed core suite JSON")
	reportOutput := flag.String("report-output", "", "new path for the executed core report JSON")
	failureOutput := flag.String("failure-report", "", "new path for the deterministic failure distribution JSON")
	sourceCommit := flag.String("source-commit", "", "source commit evaluated by -core-root")
	baselineConfig := flag.String("baseline-config", "baseline-v01", "baseline configuration version for -core-root")
	domainryConfig := flag.String("domainry-config", "domainry-v01", "Domainry configuration version for -core-root")
	flag.Parse()
	if (*input == "") == (*coreRoot == "") {
		fatal(fmt.Errorf("exactly one of -input or -core-root is required"))
	}
	if *coreRoot != "" {
		runCore(*coreRoot, *coreSplit, *suiteOutput, *reportOutput, *failureOutput, *sourceCommit, *baselineConfig, *domainryConfig)
		return
	}
	scoreSuite(*input, *failureOutput)
}

func scoreSuite(input, failureOutput string) {
	raw, err := os.ReadFile(input)
	if err != nil {
		fatal(err)
	}
	var suite agenteval.Suite
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&suite); err != nil {
		fatal(err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("input contains multiple JSON values")
		}
		fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		fatal(err)
	}
	if failureOutput != "" {
		distribution, distributionErr := agenteval.AnalyzeFailureDistribution(suite)
		if distributionErr != nil {
			fatal(distributionErr)
		}
		if distributionErr = writeNewJSON(failureOutput, distribution); distributionErr != nil {
			fatal(distributionErr)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

func runCore(root, split, suiteOutput, reportOutput, failureOutput, sourceCommit, baselineConfig, domainryConfig string) {
	if suiteOutput == "" || reportOutput == "" || sourceCommit == "" {
		fatal(fmt.Errorf("-suite-output, -report-output and -source-commit are required with -core-root"))
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "v01-eval-runtime", WorkspaceID: "v01-eval-workspace", UserID: "v01-eval-user"}
	driver, err := agentevalsqlite.NewCoreDriver(root, authority)
	if err != nil {
		fatal(err)
	}
	options := agenteval.CorePlanOptions{
		SourceCommit: sourceCommit, BaselineConfigVersion: baselineConfig, DomainryConfigVersion: domainryConfig,
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "v01-deterministic", Fingerprint: "v01-deterministic-1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	}
	var plan agenteval.Plan
	switch split {
	case "development":
		plan, err = agenteval.NewCoreDevelopmentPlan(options)
	case "holdout":
		plan, err = agenteval.NewCoreHoldoutPlan(options)
	default:
		fatal(fmt.Errorf("-core-split must be development or holdout"))
	}
	if err != nil {
		fatal(err)
	}
	suite, err := agenteval.Execute(context.Background(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		fatal(err)
	}
	if failureOutput != "" {
		distribution, distributionErr := agenteval.AnalyzeFailureDistribution(suite)
		if distributionErr != nil {
			fatal(distributionErr)
		}
		if distributionErr = writeNewJSON(failureOutput, distribution); distributionErr != nil {
			fatal(distributionErr)
		}
	}
	if err = writeNewJSON(suiteOutput, suite); err != nil {
		fatal(err)
	}
	if err = writeNewJSON(reportOutput, report); err != nil {
		fatal(err)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		fatal(err)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

func writeNewJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create immutable evaluation output %s: %w", path, err)
	}
	remove := true
	defer func() {
		_ = file.Close()
		if remove {
			_ = os.Remove(path)
		}
	}()
	if _, err = file.Write(raw); err != nil {
		return fmt.Errorf("write immutable evaluation output %s: %w", path, err)
	}
	if err = file.Sync(); err != nil {
		return fmt.Errorf("sync immutable evaluation output %s: %w", path, err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close immutable evaluation output %s: %w", path, err)
	}
	remove = false
	return nil
}

func fatal(err error) {
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(2)
}
