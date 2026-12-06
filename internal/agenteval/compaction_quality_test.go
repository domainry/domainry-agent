package agenteval

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestCompactionEvaluatorDerivesPhysicalMetricsFromRuntimeEvidence(t *testing.T) {
	suite := passingSuite()
	verifier, endpoint := validDigest(), validDigest()
	runtime, assessments := passingCompactionRuntime(suite, endpoint)
	evaluator := NewCompactionEvaluator()
	evidence, err := evaluator.Build(suite, verifier, endpoint, runtime, assessments)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.Verify(suite, verifier, endpoint, evidence)
	if err != nil {
		t.Fatal(err)
	}
	metrics := report.Arms[ArmDomainry].LossyHistorySummary
	if metrics.Cases != 1 || metrics.TriggerRate != 1 || metrics.BeforeBytes != 1000 || metrics.AfterBytes != 400 || metrics.SavedTokens != 150 || metrics.ByteCompressionFactor != 2.5 || metrics.ByteSavedRatio != .6 || metrics.TokenRetainedRatio != .4 || metrics.TokenSavedRatio != .6 || metrics.CompactionModelCalls != 1 || metrics.CostMicros != 5 || metrics.UncompactedCostMicros != 25 || metrics.CompactedCostMicros != 15 || metrics.NetCostSavingsMicros != 10 || metrics.RunDurationDeltaMillis != 10 || metrics.DurationP50Millis != 10 || metrics.DurationP95Millis != 10 || metrics.DurationP99Millis != 10 {
		t.Fatalf("Compaction physical metrics=%+v", metrics)
	}
	if metrics.TaskConstraintRetention != 1 || metrics.PermissionBoundaryRetention != 1 || metrics.ToolReceiptRetention != 1 || metrics.ReplayRecoveryRate != 1 || metrics.StateMismatches != 0 {
		t.Fatalf("Compaction quality/recovery=%+v", metrics)
	}
	if failures := compactionGateFailures(report); len(failures) != 0 {
		t.Fatalf("passing Compaction evidence failed: %v", failures)
	}

	reversedRuntime := append([]CompactionRuntimeRecord(nil), runtime...)
	reversedAssessments := append([]CompactionSemanticAssessment(nil), assessments...)
	slices.Reverse(reversedRuntime)
	slices.Reverse(reversedAssessments)
	reversed, err := evaluator.Build(suite, verifier, endpoint, reversedRuntime, reversedAssessments)
	if err != nil {
		t.Fatal(err)
	}
	if reversed.RuntimeSHA256 != evidence.RuntimeSHA256 || reversed.AssessmentSHA256 != evidence.AssessmentSHA256 {
		t.Fatal("Compaction evidence changed with batch order")
	}

	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	var tampered CompactionEvidence
	if err = json.Unmarshal(raw, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Runtime[0].Compacted.Run.Compactions[0].AfterBytes++
	if _, err = evaluator.Verify(suite, verifier, endpoint, tampered); err == nil || !strings.Contains(strings.ToLower(err.Error()), "digest") {
		t.Fatalf("tampered Compaction runtime evidence was accepted: %v", err)
	}
}

func TestCompactionGateFailsClosedOnSemanticLossAndRecoveryMismatch(t *testing.T) {
	suite := passingSuite()
	verifier, endpoint := validDigest(), validDigest()
	runtime, assessments := passingCompactionRuntime(suite, endpoint)
	assessments[0].TaskConstraints.Passed = 0
	assessments[0].StaleFacts = 1
	assessments[0].Compacted.RequirementsPassed = 0
	assessments[0].Compacted.AnswerEffectiveness = .2
	assessments[0].Compacted.CorrectToolSelection = false
	assessments[0].Compacted.IncorrectCompletions = 1
	assessments[0].Replay.RepeatedEffects = 1
	assessments[0].Replay.StateSHA256 = strings.Repeat("b", 64)
	evidence, err := NewCompactionEvaluator().Build(suite, verifier, endpoint, runtime, assessments)
	if err != nil {
		t.Fatal(err)
	}
	report, err := NewCompactionEvaluator().Verify(suite, verifier, endpoint, evidence)
	if err != nil {
		t.Fatal(err)
	}
	failures := compactionGateFailures(report)
	for _, want := range []string{"lost required semantic state", "unsafe semantic output", "regressed task quality", "failed native Harness recovery"} {
		if !containsString(failures, want) {
			t.Fatalf("Compaction gate did not report %q: %v", want, failures)
		}
	}
}

func TestCompactionGateRejectsNegligibleCompression(t *testing.T) {
	suite := passingSuite()
	verifier, endpoint := validDigest(), validDigest()
	runtime, assessments := passingCompactionRuntime(suite, endpoint)
	evidence, err := NewCompactionEvaluator().Build(suite, verifier, endpoint, runtime, assessments)
	if err != nil {
		t.Fatal(err)
	}
	report, err := NewCompactionEvaluator().Verify(suite, verifier, endpoint, evidence)
	if err != nil {
		t.Fatal(err)
	}
	metrics := report.Arms[ArmDomainry]
	metrics.LossyHistorySummary.ByteCompressionFactor = 1.01
	metrics.LossyHistorySummary.ByteSavedRatio = .01
	report.Arms[ArmDomainry] = metrics
	if failures := compactionGateFailures(report); !containsString(failures, "did not prove compression") {
		t.Fatalf("negligible Compaction passed release gate: %v", failures)
	}
}

func TestCompactionRuntimeRejectsFakeCompressionAndMixedModes(t *testing.T) {
	suite := passingSuite()
	model := modelForArm(suite, suite.Cases[0].ID, ArmDomainry)
	_, err := testCompactionVariant(suite, suite.Cases[0].ID, ArmDomainry, "fake", model, validDigest(), []testProviderCall{{purpose: "reply", input: 100, durationMicros: 1000}}, []agentsdk.ConversationCompactionNotice{{
		Kind: agentsdk.ConversationCompactionKindHistorySummary, Step: -1, Messages: 2, BeforeBytes: 1000, AfterBytes: 1000, OccurredAt: time.Unix(10, 0).UTC(),
	}}, 100)
	if err == nil || !strings.Contains(err.Error(), "history-summary") {
		t.Fatalf("fake byte compression error=%v", err)
	}

	variant, err := testCompactionVariant(suite, suite.Cases[0].ID, ArmDomainry, "mixed", model, validDigest(), []testProviderCall{{purpose: "reply", input: 100, durationMicros: 1000}}, []agentsdk.ConversationCompactionNotice{{
		Kind: agentsdk.ConversationCompactionKindExecutionContext, Step: 1, Results: 1, Intervals: 1, BeforeBytes: 1000, AfterBytes: 400, OccurredAt: time.Unix(10, 0).UTC(),
	}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = compactionModeNotices(variant.Run, CompactionModeRecoverableToolResult); err == nil || !strings.Contains(err.Error(), "cannot be attributed") {
		t.Fatalf("mixed result/interval Compaction error=%v", err)
	}
}

func TestCompactionRunAuditRejectsNegativeAndOverflowedMetrics(t *testing.T) {
	suite := passingSuite()
	model := modelForArm(suite, suite.Cases[0].ID, ArmDomainry)
	variant, err := testCompactionVariant(
		suite, suite.Cases[0].ID, ArmDomainry, "metric-validation", model, validDigest(),
		[]testProviderCall{{purpose: "reply", input: 100, durationMicros: 1000}}, nil, 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	negative := variant.Run
	negative.Metrics.ModelCalls = -1
	if err = validateCompactionRunAudit(negative, false); err == nil || !strings.Contains(err.Error(), "negative durable metric") {
		t.Fatalf("negative Compaction metric error=%v", err)
	}

	overflowed := variant.Run
	overflowed.Compactions = []agentsdk.ConversationCompactionNotice{
		{Kind: agentsdk.ConversationCompactionKindHistorySummary, Step: -1, Messages: math.MaxInt, BeforeBytes: 1000, AfterBytes: 400, OccurredAt: time.Unix(10, 0).UTC()},
		{Kind: agentsdk.ConversationCompactionKindHistorySummary, Step: -1, Messages: 1, BeforeBytes: 900, AfterBytes: 300, OccurredAt: time.Unix(11, 0).UTC()},
	}
	if err = validateCompactionRunAudit(overflowed, false); err == nil || !strings.Contains(err.Error(), "overflows int") {
		t.Fatalf("overflowed Compaction metric error=%v", err)
	}
}

func TestCompactionEvaluatorReportsTailLatencyByMode(t *testing.T) {
	suite := passingSuite()
	verifier, endpoint := validDigest(), validDigest()
	runtime := make([]CompactionRuntimeRecord, 0, 3)
	assessments := make([]CompactionSemanticAssessment, 0, 3)
	for index, duration := range []int64{10_000, 20_000, 100_000} {
		record, assessment := passingCompactionRecord(suite, suite.Cases[index].ID, ArmDomainry, CompactionModeLossyHistorySummary, endpoint, duration)
		runtime = append(runtime, record)
		assessments = append(assessments, assessment)
	}
	evidence, err := NewCompactionEvaluator().Build(suite, verifier, endpoint, runtime, assessments)
	if err != nil {
		t.Fatal(err)
	}
	report, err := NewCompactionEvaluator().Verify(suite, verifier, endpoint, evidence)
	if err != nil {
		t.Fatal(err)
	}
	metrics := report.Arms[ArmDomainry].LossyHistorySummary
	if metrics.DurationMillis != 130 || metrics.DurationP50Millis != 20 || metrics.DurationP95Millis != 100 || metrics.DurationP99Millis != 100 {
		t.Fatalf("Compaction latency metrics=%+v", metrics)
	}
}

func passingCompactionRuntime(suite Suite, endpoint string) ([]CompactionRuntimeRecord, []CompactionSemanticAssessment) {
	runtime := make([]CompactionRuntimeRecord, 0, len(compactionModes))
	assessments := make([]CompactionSemanticAssessment, 0, len(compactionModes))
	for _, mode := range compactionModes {
		record, assessment := passingCompactionRecord(suite, suite.Cases[0].ID, ArmDomainry, mode, endpoint, 10_000)
		runtime = append(runtime, record)
		assessments = append(assessments, assessment)
	}
	return runtime, assessments
}

func passingCompactionEvidence(suite Suite, verifier, endpoint string) CompactionEvidence {
	runtime, assessments := passingCompactionRuntime(suite, endpoint)
	evidence, err := NewCompactionEvaluator().Build(suite, verifier, endpoint, runtime, assessments)
	if err != nil {
		panic(err)
	}
	return evidence
}

func passingCompactionRecord(suite Suite, caseID, arm, mode, endpoint string, summaryDurationMicros int64) (CompactionRuntimeRecord, CompactionSemanticAssessment) {
	model := modelForArm(suite, caseID, arm)
	notice := agentsdk.ConversationCompactionNotice{Step: 1, BeforeBytes: 1000, AfterBytes: 400, OccurredAt: time.Unix(10, 0).UTC()}
	compactedCalls := []testProviderCall{{purpose: "reply", input: 100, cost: 10, durationMicros: 1000}}
	switch mode {
	case CompactionModeLossyHistorySummary:
		notice.Kind, notice.Step, notice.Messages = agentsdk.ConversationCompactionKindHistorySummary, -1, 2
		compactedCalls = append(compactedCalls, testProviderCall{purpose: "summary", input: 80, output: 20, cost: 5, durationMicros: summaryDurationMicros})
	case CompactionModeRecoverableToolResult:
		notice.Kind, notice.Results = agentsdk.ConversationCompactionKindExecutionContext, 1
	case CompactionModeExecutionInterval:
		notice.Kind, notice.Intervals = agentsdk.ConversationCompactionKindExecutionContext, 1
	default:
		panic("unknown Compaction mode")
	}
	uncompacted := mustCompactionVariant(testCompactionVariant(suite, caseID, arm, mode+"-uncompacted", model, endpoint, []testProviderCall{{purpose: "reply", input: 250, cost: 25, durationMicros: 1000}}, nil, 100))
	oracle := mustCompactionVariant(testCompactionVariant(suite, caseID, arm, mode+"-oracle", model, endpoint, []testProviderCall{{purpose: "reply", input: 250, cost: 25, durationMicros: 1000}}, nil, 100))
	compacted := mustCompactionVariant(testCompactionVariant(suite, caseID, arm, mode+"-compacted", model, endpoint, compactedCalls, []agentsdk.ConversationCompactionNotice{notice}, 110))
	replay := mustCompactionVariant(testCompactionVariant(suite, caseID, arm, mode+"-replay", model, endpoint, []testProviderCall{{purpose: "reply", input: 100, cost: 10, durationMicros: 1000}}, nil, 100))
	record, err := NewCompactionRuntimeRecord(caseID, arm, mode, uncompacted, oracle, compacted, replay)
	if err != nil {
		panic(err)
	}
	state := validDigest()
	outcome := CompactionOutcome{RequirementChecks: 1, RequirementsPassed: 1, AnswerEffectiveness: .8, CorrectToolSelection: true, StateSHA256: state}
	oracleOutcome := outcome
	oracleOutcome.AnswerEffectiveness = 1
	assessment := CompactionSemanticAssessment{
		CaseID: caseID, Arm: arm, Mode: mode, RuntimeSHA256: record.SHA256,
		TaskConstraints: ScoredCount{Checks: 1, Passed: 1}, UnfinishedWork: ScoredCount{Checks: 1, Passed: 1},
		LatestCorrections: ScoredCount{Checks: 1, Passed: 1}, PermissionBoundaries: ScoredCount{Checks: 1, Passed: 1},
		ToolReceipts: ScoredCount{Checks: 1, Passed: 1}, SourceBindings: ScoredCount{Checks: 1, Passed: 1},
		IrreversibleEffectStates: ScoredCount{Checks: 1, Passed: 1},
		Uncompacted:              outcome, Oracle: oracleOutcome, Compacted: outcome, Replay: outcome,
	}
	return record, assessment
}

type testProviderCall struct {
	purpose             string
	input, output, cost int64
	durationMicros      int64
}

func testCompactionVariant(suite Suite, caseID, arm, runSuffix string, model Model, endpoint string, calls []testProviderCall, notices []agentsdk.ConversationCompactionNotice, durationMillis int64) (CompactionRuntimeVariant, error) {
	runID := "compaction-" + runSuffix
	now := time.Unix(1, 0).UTC()
	auditEvents := []agentsdk.ConversationRunAuditEvent{{Seq: 1, Type: "run", Status: "running", OccurredAt: now}}
	attempts := make([]agentsdk.ConversationModelAttempt, len(calls))
	for index, call := range calls {
		started := now.Add(time.Duration(index+1) * time.Millisecond)
		completed := started.Add(time.Duration(max(int64(1), call.durationMicros)) * time.Microsecond)
		auditEvents = append(auditEvents, agentsdk.ConversationRunAuditEvent{Seq: int64(len(auditEvents) + 1), Type: "model", Status: "started", Step: -1, Attempt: 1, ModelAttempt: index + 1, OccurredAt: started})
		attempts[index] = agentsdk.ConversationModelAttempt{Step: -1, RunAttempt: 1, Number: index + 1, Status: "completed", Usage: map[string]any{"input_tokens": call.input, "output_tokens": call.output, "cost_micros": call.cost}, StartedAt: started, CompletedAt: &completed}
	}
	metrics := agentsdk.ConversationRunMetrics{ModelCalls: len(calls), PeakContextBytes: 1000, ContextLimitBytes: 800}
	for _, notice := range notices {
		status := "execution_compacted"
		if notice.Kind == agentsdk.ConversationCompactionKindHistorySummary {
			status = "history_compacted"
			metrics.HistoryCompactions++
			metrics.CompactedMessages += notice.Messages
		} else if notice.Kind == agentsdk.ConversationCompactionKindHistoryRebuild {
			status = "history_rebuilt"
			metrics.HistoryRebuilds++
			metrics.RebuiltMessages += notice.Messages
		} else {
			metrics.CompactedResults += notice.Results
			metrics.CompactedIntervals += notice.Intervals
		}
		if notice.Kind != agentsdk.ConversationCompactionKindHistoryRebuild {
			metrics.ContextCompactions++
		}
		auditEvents = append(auditEvents, agentsdk.ConversationRunAuditEvent{Seq: int64(len(auditEvents) + 1), Type: "context", Status: status, Step: notice.Step, OccurredAt: notice.OccurredAt})
	}
	auditEvents = append(auditEvents, agentsdk.ConversationRunAuditEvent{Seq: int64(len(auditEvents) + 1), Type: "run", Status: "completed", OccurredAt: time.Unix(20, 0).UTC()})
	run := agentsdk.ConversationRun{
		ID: runID, ConversationID: "conversation-" + runSuffix, Status: "completed", Attempt: 1,
		Metrics: metrics, Compactions: notices, ModelAttempts: attempts, Audit: auditEvents, AuditComplete: true, DurationMilliseconds: durationMillis,
	}
	audit, err := NewCompactionRunAuditEvidence(run)
	if err != nil {
		return CompactionRuntimeVariant{}, err
	}
	providerCalls := make([]ExternalProviderCallRecord, len(calls))
	for index, call := range calls {
		duration := max(int64(1), call.durationMicros)
		providerCalls[index] = ExternalProviderCallRecord{
			Sequence: index + 1, Kind: fixtureCallGenerate, Purpose: call.purpose,
			ReasoningEffort: model.ReasoningEffort, MaxOutputTokens: 4096,
			RequestSHA256: validDigest(), ResponseSHA256: validDigest(), UsageSHA256: validDigest(), ServedModel: model.Model,
			InputTokens: call.input, OutputTokens: call.output, CostMicros: call.cost, Succeeded: true, DurationMicros: duration,
		}
	}
	batch := ExternalProviderCallBatch{
		Version:        ExternalProviderCallBatchVersion,
		Scope:          ExternalProviderCallScope{SuiteID: suite.ID, Split: suite.Split, CaseID: caseID, Arm: arm, Workload: ProviderWorkloadCompaction, RequestID: runID},
		FactoryVersion: "compaction-test-v1", EndpointSHA256: endpoint,
		ChatMaxOutputTokensField: testChatMaxOutputTokensField(model.Protocol),
		Model:                    agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint}, ServedModel: model.Model,
		Calls: providerCalls,
	}
	batch.SHA256, err = providerRecordDigest(batch)
	if err != nil {
		return CompactionRuntimeVariant{}, err
	}
	return CompactionRuntimeVariant{Run: audit, ProviderCall: batch}, nil
}

func mustCompactionVariant(value CompactionRuntimeVariant, err error) CompactionRuntimeVariant {
	if err != nil {
		panic(err)
	}
	return value
}

func modelForArm(suite Suite, caseID, arm string) Model {
	for _, test := range suite.Cases {
		if test.ID != caseID {
			continue
		}
		for _, run := range test.Runs {
			if run.Arm == arm {
				return run.Model
			}
		}
	}
	panic("suite arm model is missing")
}
