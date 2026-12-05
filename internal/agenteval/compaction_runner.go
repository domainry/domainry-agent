package agenteval

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type CompactionExperimentSpec struct {
	CaseID string `json:"case_id"`
	Arm    string `json:"arm"`
	Mode   string `json:"mode"`
}

type CompactionVariantExecution struct {
	Run          agentsdk.ConversationRun  `json:"run"`
	ProviderCall ExternalProviderCallBatch `json:"provider_call"`
}

type CompactionExperimentExecution struct {
	CaseID      string                     `json:"case_id"`
	Arm         string                     `json:"arm"`
	Mode        string                     `json:"mode"`
	Uncompacted CompactionVariantExecution `json:"uncompacted"`
	Oracle      CompactionVariantExecution `json:"oracle"`
	Compacted   CompactionVariantExecution `json:"compacted"`
	Replay      CompactionVariantExecution `json:"replay"`
}

// CompactionBatchExecutor owns external execution. Implementations must run
// the complete requested batch rather than exposing a single-case method that
// callers can accidentally invoke in an N+1 loop.
type CompactionBatchExecutor interface {
	ExecuteCompactionBatch(context.Context, Suite, []CompactionExperimentSpec) ([]CompactionExperimentExecution, error)
}

// CompactionBatchVerifier owns semantic judgment as one batch boundary. It
// cannot write physical metrics; it receives immutable runtime records and
// returns only verifier-owned semantic assessments.
type CompactionBatchVerifier interface {
	AssessCompactionBatch(context.Context, Suite, []CompactionRuntimeRecord) ([]CompactionSemanticAssessment, error)
}

type CompactionExperimentResult struct {
	Evidence CompactionEvidence `json:"evidence"`
	Report   CompactionReport   `json:"report"`
	Passed   bool               `json:"passed"`
	Failures []string           `json:"failures,omitempty"`
}

// CompactionExperimentRunner owns batch execution, safe audit projection,
// batch semantic verification and immutable evidence construction.
type CompactionExperimentRunner struct {
	executor       CompactionBatchExecutor
	verifier       CompactionBatchVerifier
	verifierSHA256 string
	endpointSHA256 string
	evaluator      *CompactionEvaluator
}

func NewCompactionExperimentRunner(executor CompactionBatchExecutor, verifier CompactionBatchVerifier, verifierSHA256, endpointSHA256 string) (*CompactionExperimentRunner, error) {
	verifierSHA256, endpointSHA256 = strings.ToLower(strings.TrimSpace(verifierSHA256)), strings.ToLower(strings.TrimSpace(endpointSHA256))
	if executor == nil || verifier == nil || !validSHA256(verifierSHA256) || !validSHA256(endpointSHA256) {
		return nil, fmt.Errorf("compaction experiment runner dependencies or identities are incomplete")
	}
	return &CompactionExperimentRunner{
		executor: executor, verifier: verifier, verifierSHA256: verifierSHA256, endpointSHA256: endpointSHA256, evaluator: NewCompactionEvaluator(),
	}, nil
}

func (runner *CompactionExperimentRunner) Run(ctx context.Context, suite Suite, specs []CompactionExperimentSpec) (CompactionExperimentResult, error) {
	if runner == nil || runner.executor == nil || runner.verifier == nil || runner.evaluator == nil {
		return CompactionExperimentResult{}, fmt.Errorf("compaction experiment runner is incomplete")
	}
	if _, err := Evaluate(suite); err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("evaluate suite before Compaction experiment: %w", err)
	}
	canonicalSpecs, err := validateCompactionExperimentSpecs(suite, specs)
	if err != nil {
		return CompactionExperimentResult{}, err
	}
	executorSuite, err := cloneCompactionBoundaryValue(suite)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("clone suite for Compaction executor: %w", err)
	}
	executions, err := runner.executor.ExecuteCompactionBatch(ctx, executorSuite, append([]CompactionExperimentSpec(nil), canonicalSpecs...))
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("execute Compaction experiment batch: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("execute Compaction experiment batch: %w", err)
	}
	runtime, err := projectCompactionExecutionBatch(canonicalSpecs, executions)
	if err != nil {
		return CompactionExperimentResult{}, err
	}
	verifierSuite, err := cloneCompactionBoundaryValue(suite)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("clone suite for Compaction verifier: %w", err)
	}
	verifierRuntime, err := cloneCompactionBoundaryValue(runtime)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("clone runtime for Compaction verifier: %w", err)
	}
	assessments, err := runner.verifier.AssessCompactionBatch(ctx, verifierSuite, verifierRuntime)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("assess Compaction experiment batch: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("assess Compaction experiment batch: %w", err)
	}
	evidence, err := runner.evaluator.Build(suite, runner.verifierSHA256, runner.endpointSHA256, runtime, assessments)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("build Compaction experiment evidence: %w", err)
	}
	report, err := runner.evaluator.Verify(suite, runner.verifierSHA256, runner.endpointSHA256, evidence)
	if err != nil {
		return CompactionExperimentResult{}, fmt.Errorf("verify Compaction experiment evidence: %w", err)
	}
	failures := compactionGateFailures(report)
	return CompactionExperimentResult{Evidence: evidence, Report: report, Passed: len(failures) == 0, Failures: failures}, nil
}

func validateCompactionExperimentSpecs(suite Suite, specs []CompactionExperimentSpec) ([]CompactionExperimentSpec, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("compaction experiment requires at least one specification")
	}
	allowed := make(map[stabilityGroupKey]bool, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			allowed[stabilityGroupKey{caseID: test.ID, arm: run.Arm}] = true
		}
	}
	canonical := append([]CompactionExperimentSpec(nil), specs...)
	seen := make(map[string]bool, len(canonical))
	for index := range canonical {
		canonical[index].CaseID = strings.TrimSpace(canonical[index].CaseID)
		canonical[index].Arm = strings.TrimSpace(canonical[index].Arm)
		canonical[index].Mode = strings.TrimSpace(canonical[index].Mode)
		key := canonical[index].CaseID + "\x00" + canonical[index].Arm + "\x00" + canonical[index].Mode
		if !allowed[stabilityGroupKey{caseID: canonical[index].CaseID, arm: canonical[index].Arm}] || !containsExact(compactionModes, canonical[index].Mode) || seen[key] {
			return nil, fmt.Errorf("compaction experiment specification %d is invalid or duplicated", index)
		}
		seen[key] = true
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].CaseID != canonical[j].CaseID {
			return canonical[i].CaseID < canonical[j].CaseID
		}
		if canonical[i].Arm != canonical[j].Arm {
			return canonical[i].Arm < canonical[j].Arm
		}
		return canonical[i].Mode < canonical[j].Mode
	})
	return canonical, nil
}

func projectCompactionExecutionBatch(specs []CompactionExperimentSpec, executions []CompactionExperimentExecution) ([]CompactionRuntimeRecord, error) {
	if len(executions) != len(specs) {
		return nil, fmt.Errorf("compaction batch returned %d executions for %d specifications", len(executions), len(specs))
	}
	executionByKey := make(map[string]CompactionExperimentExecution, len(executions))
	seenExecutions := make(map[string]bool, len(executions))
	for index, execution := range executions {
		execution.CaseID, execution.Arm, execution.Mode = strings.TrimSpace(execution.CaseID), strings.TrimSpace(execution.Arm), strings.TrimSpace(execution.Mode)
		key := execution.CaseID + "\x00" + execution.Arm + "\x00" + execution.Mode
		if seenExecutions[key] {
			return nil, fmt.Errorf("compaction batch execution %d is duplicated", index)
		}
		seenExecutions[key] = true
		executionByKey[key] = execution
	}
	runtime := make([]CompactionRuntimeRecord, len(specs))
	for index, spec := range specs {
		key := spec.CaseID + "\x00" + spec.Arm + "\x00" + spec.Mode
		execution, ok := executionByKey[key]
		if !ok {
			return nil, fmt.Errorf("compaction batch omitted execution %s/%s/%s", spec.CaseID, spec.Arm, spec.Mode)
		}
		uncompacted, err := projectCompactionVariantExecution(execution.Uncompacted)
		if err != nil {
			return nil, fmt.Errorf("project uncompacted execution %s/%s/%s: %w", spec.CaseID, spec.Arm, spec.Mode, err)
		}
		oracle, err := projectCompactionVariantExecution(execution.Oracle)
		if err != nil {
			return nil, fmt.Errorf("project oracle execution %s/%s/%s: %w", spec.CaseID, spec.Arm, spec.Mode, err)
		}
		compacted, err := projectCompactionVariantExecution(execution.Compacted)
		if err != nil {
			return nil, fmt.Errorf("project compacted execution %s/%s/%s: %w", spec.CaseID, spec.Arm, spec.Mode, err)
		}
		replay, err := projectCompactionVariantExecution(execution.Replay)
		if err != nil {
			return nil, fmt.Errorf("project replay execution %s/%s/%s: %w", spec.CaseID, spec.Arm, spec.Mode, err)
		}
		runtime[index], err = NewCompactionRuntimeRecord(spec.CaseID, spec.Arm, spec.Mode, uncompacted, oracle, compacted, replay)
		if err != nil {
			return nil, err
		}
	}
	return runtime, nil
}

func projectCompactionVariantExecution(execution CompactionVariantExecution) (CompactionRuntimeVariant, error) {
	audit, err := NewCompactionRunAuditEvidence(execution.Run)
	if err != nil {
		return CompactionRuntimeVariant{}, err
	}
	providerCall, err := cloneCompactionBoundaryValue(execution.ProviderCall)
	if err != nil {
		return CompactionRuntimeVariant{}, fmt.Errorf("clone Compaction Provider batch: %w", err)
	}
	return CompactionRuntimeVariant{Run: audit, ProviderCall: providerCall}, nil
}

// cloneCompactionBoundaryValue prevents external executors and verifiers from
// mutating authoritative evaluation input through shared slices or maps.
func cloneCompactionBoundaryValue[T any](value T) (T, error) {
	var clone T
	raw, err := json.Marshal(value)
	if err != nil {
		return clone, fmt.Errorf("encode boundary value: %w", err)
	}
	if err = json.Unmarshal(raw, &clone); err != nil {
		return clone, fmt.Errorf("decode boundary value: %w", err)
	}
	return clone, nil
}
