package agenteval

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestCompactionExperimentRunnerUsesOneBatchBoundaryAndOwnsEvidence(t *testing.T) {
	suite := passingSuite()
	originalCaseID := suite.Cases[0].ID
	verifierDigest, endpointDigest := validDigest(), validDigest()
	runtime, semanticTemplates := passingCompactionRuntime(suite, endpointDigest)
	executor := &recordingCompactionBatchExecutor{executions: compactionExecutionsFromRuntime(runtime)}
	verifier := &recordingCompactionBatchVerifier{templates: semanticTemplates}
	runner, err := NewCompactionExperimentRunner(executor, verifier, verifierDigest, endpointDigest)
	if err != nil {
		t.Fatal(err)
	}
	specs := make([]CompactionExperimentSpec, len(runtime))
	for index, record := range runtime {
		specs[index] = CompactionExperimentSpec{CaseID: record.CaseID, Arm: record.Arm, Mode: record.Mode}
	}

	result, err := runner.Run(context.Background(), suite, specs)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Passed || len(result.Failures) != 0 {
		t.Fatalf("Compaction experiment result=%+v", result)
	}
	if executor.calls != 1 || verifier.calls != 1 {
		t.Fatalf("Compaction batch calls executor=%d verifier=%d", executor.calls, verifier.calls)
	}
	if len(executor.specs) != len(compactionModes) || len(verifier.runtime) != len(compactionModes) {
		t.Fatalf("Compaction batch sizes executor=%d verifier=%d", len(executor.specs), len(verifier.runtime))
	}
	if suite.Cases[0].ID != originalCaseID {
		t.Fatalf("external dependency mutated caller suite: %q", suite.Cases[0].ID)
	}
	if result.Evidence.Runtime[0].Compacted.Run.Compactions[0].AfterBytes == 999 {
		t.Fatal("verifier mutation escaped its owned runtime clone")
	}
	executor.executions[0].Compacted.ProviderCall.Calls[0].InputTokens++
	if _, err = NewCompactionEvaluator().Verify(suite, verifierDigest, endpointDigest, result.Evidence); err != nil {
		t.Fatalf("executor retained mutable ownership of evidence: %v", err)
	}
}

func TestCompactionExperimentRunnerPreservesBatchErrors(t *testing.T) {
	suite := passingSuite()
	endpointDigest := validDigest()
	runtime, semanticTemplates := passingCompactionRuntime(suite, endpointDigest)
	specs := []CompactionExperimentSpec{{CaseID: runtime[0].CaseID, Arm: runtime[0].Arm, Mode: runtime[0].Mode}}

	t.Run("executor", func(t *testing.T) {
		batchErr := errors.New("executor unavailable")
		runner, err := NewCompactionExperimentRunner(
			&recordingCompactionBatchExecutor{err: batchErr},
			&recordingCompactionBatchVerifier{templates: semanticTemplates},
			validDigest(), endpointDigest,
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runner.Run(context.Background(), suite, specs)
		if !errors.Is(err, batchErr) || !strings.Contains(err.Error(), "execute Compaction experiment batch") {
			t.Fatalf("executor error=%v", err)
		}
	})

	t.Run("verifier", func(t *testing.T) {
		batchErr := errors.New("verifier unavailable")
		runner, err := NewCompactionExperimentRunner(
			&recordingCompactionBatchExecutor{executions: compactionExecutionsFromRuntime(runtime[:1])},
			&recordingCompactionBatchVerifier{err: batchErr},
			validDigest(), endpointDigest,
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runner.Run(context.Background(), suite, specs)
		if !errors.Is(err, batchErr) || !strings.Contains(err.Error(), "assess Compaction experiment batch") {
			t.Fatalf("verifier error=%v", err)
		}
	})
}

func TestCompactionExperimentRunnerRejectsIncompleteBatch(t *testing.T) {
	suite := passingSuite()
	endpointDigest := validDigest()
	runtime, semanticTemplates := passingCompactionRuntime(suite, endpointDigest)
	specs := []CompactionExperimentSpec{
		{CaseID: runtime[0].CaseID, Arm: runtime[0].Arm, Mode: runtime[0].Mode},
		{CaseID: runtime[1].CaseID, Arm: runtime[1].Arm, Mode: runtime[1].Mode},
	}
	runner, err := NewCompactionExperimentRunner(
		&recordingCompactionBatchExecutor{executions: compactionExecutionsFromRuntime(runtime[:1])},
		&recordingCompactionBatchVerifier{templates: semanticTemplates},
		validDigest(), endpointDigest,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Run(context.Background(), suite, specs); err == nil || !strings.Contains(err.Error(), "returned 1 executions for 2 specifications") {
		t.Fatalf("incomplete Compaction batch error=%v", err)
	}
}

type recordingCompactionBatchExecutor struct {
	calls      int
	specs      []CompactionExperimentSpec
	executions []CompactionExperimentExecution
	err        error
}

func (executor *recordingCompactionBatchExecutor) ExecuteCompactionBatch(_ context.Context, suite Suite, specs []CompactionExperimentSpec) ([]CompactionExperimentExecution, error) {
	executor.calls++
	executor.specs = append([]CompactionExperimentSpec(nil), specs...)
	if len(suite.Cases) > 0 {
		suite.Cases[0].ID = "executor-mutated"
	}
	if executor.err != nil {
		return nil, executor.err
	}
	return executor.executions, nil
}

type recordingCompactionBatchVerifier struct {
	calls     int
	runtime   []CompactionRuntimeRecord
	templates []CompactionSemanticAssessment
	err       error
}

func (verifier *recordingCompactionBatchVerifier) AssessCompactionBatch(_ context.Context, suite Suite, runtime []CompactionRuntimeRecord) ([]CompactionSemanticAssessment, error) {
	verifier.calls++
	verifier.runtime = runtime
	if len(suite.Cases) > 0 {
		suite.Cases[0].ID = "verifier-mutated"
	}
	if verifier.err != nil {
		return nil, verifier.err
	}
	templates := make(map[string]CompactionSemanticAssessment, len(verifier.templates))
	for _, assessment := range verifier.templates {
		templates[compactionExperimentKey(assessment.CaseID, assessment.Arm, assessment.Mode)] = assessment
	}
	assessments := make([]CompactionSemanticAssessment, len(runtime))
	for index, record := range runtime {
		assessment, ok := templates[compactionExperimentKey(record.CaseID, record.Arm, record.Mode)]
		if !ok {
			return nil, errors.New("semantic template is missing")
		}
		assessment.RuntimeSHA256 = record.SHA256
		assessments[index] = assessment
	}
	if len(runtime) > 0 && len(runtime[0].Compacted.Run.Compactions) > 0 {
		runtime[0].Compacted.Run.Compactions[0].AfterBytes = 999
	}
	return assessments, nil
}

func compactionExecutionsFromRuntime(runtime []CompactionRuntimeRecord) []CompactionExperimentExecution {
	executions := make([]CompactionExperimentExecution, len(runtime))
	for index, record := range runtime {
		executions[index] = CompactionExperimentExecution{
			CaseID: record.CaseID,
			Arm:    record.Arm,
			Mode:   record.Mode,
			Uncompacted: CompactionVariantExecution{
				Run: compactionRunFromAudit(record.Uncompacted.Run), ProviderCall: record.Uncompacted.ProviderCall,
			},
			Oracle: CompactionVariantExecution{
				Run: compactionRunFromAudit(record.Oracle.Run), ProviderCall: record.Oracle.ProviderCall,
			},
			Compacted: CompactionVariantExecution{
				Run: compactionRunFromAudit(record.Compacted.Run), ProviderCall: record.Compacted.ProviderCall,
			},
			Replay: CompactionVariantExecution{
				Run: compactionRunFromAudit(record.Replay.Run), ProviderCall: record.Replay.ProviderCall,
			},
		}
	}
	return executions
}

func compactionRunFromAudit(audit CompactionRunAuditEvidence) agentsdk.ConversationRun {
	return agentsdk.ConversationRun{
		ID: audit.RunID, ConversationID: audit.ConversationID, Status: audit.Status, Attempt: audit.Attempt,
		Metrics: audit.Metrics, Compactions: audit.Compactions, ModelAttempts: audit.ModelAttempts,
		Audit: audit.Audit, AuditComplete: audit.AuditComplete, DurationMilliseconds: audit.DurationMilliseconds,
	}
}

func compactionExperimentKey(caseID, arm, mode string) string {
	return caseID + "\x00" + arm + "\x00" + mode
}
