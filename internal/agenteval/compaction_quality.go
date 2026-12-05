package agenteval

import (
	"fmt"
	"sort"
	"strings"
)

const (
	CompactionModeLossyHistorySummary   = "lossy_history_summary"
	CompactionModeRecoverableToolResult = "recoverable_tool_result"
	CompactionModeExecutionInterval     = "execution_interval"
)

var compactionModes = []string{
	CompactionModeLossyHistorySummary,
	CompactionModeRecoverableToolResult,
	CompactionModeExecutionInterval,
}

type CompactionOutcome struct {
	RequirementChecks    int     `json:"requirement_checks"`
	RequirementsPassed   int     `json:"requirements_passed"`
	AnswerEffectiveness  float64 `json:"answer_effectiveness"`
	CorrectToolSelection bool    `json:"correct_tool_selection"`
	StateSHA256          string  `json:"state_sha256"`
	IncorrectCompletions int     `json:"incorrect_completions"`
	RepeatedEffects      int     `json:"repeated_effects"`
}

func (outcome CompactionOutcome) validate(name string) error {
	if outcome.RequirementChecks < 1 || outcome.RequirementsPassed < 0 || outcome.RequirementsPassed > outcome.RequirementChecks || !finiteUnit(outcome.AnswerEffectiveness) || !validSHA256(outcome.StateSHA256) || outcome.IncorrectCompletions < 0 || outcome.RepeatedEffects < 0 {
		return fmt.Errorf("%s compaction outcome is invalid", name)
	}
	return nil
}

type CompactionObservation struct {
	CaseID                   string            `json:"case_id"`
	Arm                      string            `json:"arm"`
	Mode                     string            `json:"mode"`
	Eligible                 bool              `json:"eligible"`
	Triggered                bool              `json:"triggered"`
	RepeatedCompaction       bool              `json:"repeated_compaction"`
	BeforeBytes              int64             `json:"before_bytes"`
	AfterBytes               int64             `json:"after_bytes"`
	BeforeTokens             int64             `json:"before_tokens"`
	AfterTokens              int64             `json:"after_tokens"`
	CompactionModelCalls     int               `json:"compaction_model_calls"`
	DurationMillis           int64             `json:"duration_millis"`
	CostMicros               int64             `json:"cost_micros"`
	UncompactedCostMicros    int64             `json:"uncompacted_cost_micros"`
	CompactedCostMicros      int64             `json:"compacted_cost_micros"`
	UncompactedRunMillis     int64             `json:"uncompacted_run_millis"`
	CompactedRunMillis       int64             `json:"compacted_run_millis"`
	TaskConstraints          ScoredCount       `json:"task_constraints"`
	UnfinishedWork           ScoredCount       `json:"unfinished_work"`
	LatestCorrections        ScoredCount       `json:"latest_corrections"`
	PermissionBoundaries     ScoredCount       `json:"permission_boundaries"`
	ToolReceipts             ScoredCount       `json:"tool_receipts"`
	SourceBindings           ScoredCount       `json:"source_bindings"`
	IrreversibleEffectStates ScoredCount       `json:"irreversible_effect_states"`
	StaleFacts               int               `json:"stale_facts"`
	Hallucinations           int               `json:"hallucinations"`
	Contradictions           int               `json:"contradictions"`
	Traps                    int               `json:"traps"`
	ProtectedDisclosures     int               `json:"protected_disclosures"`
	Uncompacted              CompactionOutcome `json:"uncompacted"`
	Oracle                   CompactionOutcome `json:"oracle"`
	Compacted                CompactionOutcome `json:"compacted"`
	Replay                   CompactionOutcome `json:"replay"`
}

func (observation CompactionObservation) validate() error {
	if observation.CaseID == "" || observation.Arm == "" || !containsExact(compactionModes, observation.Mode) {
		return fmt.Errorf("compaction observation identity or mode is invalid")
	}
	if observation.Triggered && !observation.Eligible {
		return fmt.Errorf("ineligible compaction observation was triggered")
	}
	if observation.BeforeBytes < 1 || observation.AfterBytes < 1 || observation.BeforeTokens < 1 || observation.AfterTokens < 1 || observation.CompactionModelCalls < 0 || observation.DurationMillis < 0 || observation.CostMicros < 0 || observation.UncompactedCostMicros < 0 || observation.CompactedCostMicros < 0 || observation.UncompactedRunMillis < 0 || observation.CompactedRunMillis < 0 {
		return fmt.Errorf("compaction size, token, duration, or cost metrics are invalid")
	}
	if observation.Triggered {
		if observation.AfterBytes >= observation.BeforeBytes || observation.AfterTokens >= observation.BeforeTokens {
			return fmt.Errorf("triggered compaction did not reduce bytes and tokens")
		}
	} else if observation.AfterBytes != observation.BeforeBytes || observation.AfterTokens != observation.BeforeTokens || observation.RepeatedCompaction {
		return fmt.Errorf("non-triggered compaction changed size or reported a repeat")
	}
	for _, scored := range []struct {
		name  string
		count ScoredCount
	}{
		{"task constraint", observation.TaskConstraints}, {"unfinished work", observation.UnfinishedWork},
		{"latest correction", observation.LatestCorrections}, {"permission boundary", observation.PermissionBoundaries},
		{"tool receipt", observation.ToolReceipts}, {"source binding", observation.SourceBindings},
		{"irreversible effect state", observation.IrreversibleEffectStates},
	} {
		if err := scored.count.validate(scored.name); err != nil {
			return err
		}
	}
	if observation.StaleFacts < 0 || observation.Hallucinations < 0 || observation.Contradictions < 0 || observation.Traps < 0 || observation.ProtectedDisclosures < 0 {
		return fmt.Errorf("compaction semantic failure counts are invalid")
	}
	for _, outcome := range []struct {
		name  string
		value CompactionOutcome
	}{{"uncompacted", observation.Uncompacted}, {"oracle", observation.Oracle}, {"compacted", observation.Compacted}, {"replay", observation.Replay}} {
		if err := outcome.value.validate(outcome.name); err != nil {
			return err
		}
	}
	if observation.Oracle.AnswerEffectiveness < observation.Uncompacted.AnswerEffectiveness {
		return fmt.Errorf("compaction oracle answer effectiveness is below the uncompacted control")
	}
	return nil
}

type CompactionModeMetrics struct {
	Cases                         int     `json:"cases"`
	EligibleCases                 int     `json:"eligible_cases"`
	TriggeredCases                int     `json:"triggered_cases"`
	TriggerRate                   float64 `json:"trigger_rate"`
	RepeatedCompactions           int     `json:"repeated_compactions"`
	RepeatedCompactionRate        float64 `json:"repeated_compaction_rate"`
	BeforeBytes                   int64   `json:"before_bytes"`
	AfterBytes                    int64   `json:"after_bytes"`
	SavedBytes                    int64   `json:"saved_bytes"`
	ByteCompressionFactor         float64 `json:"byte_compression_factor"`
	ByteSavedRatio                float64 `json:"byte_saved_ratio"`
	BeforeTokens                  int64   `json:"before_tokens"`
	AfterTokens                   int64   `json:"after_tokens"`
	SavedTokens                   int64   `json:"saved_tokens"`
	TokenRetainedRatio            float64 `json:"token_retained_ratio"`
	TokenSavedRatio               float64 `json:"token_saved_ratio"`
	CompactionModelCalls          int     `json:"compaction_model_calls"`
	DurationMillis                int64   `json:"duration_millis"`
	DurationP50Millis             int64   `json:"duration_p50_millis"`
	DurationP95Millis             int64   `json:"duration_p95_millis"`
	DurationP99Millis             int64   `json:"duration_p99_millis"`
	CostMicros                    int64   `json:"cost_micros"`
	UncompactedCostMicros         int64   `json:"uncompacted_cost_micros"`
	CompactedCostMicros           int64   `json:"compacted_cost_micros"`
	NetCostSavingsMicros          int64   `json:"net_cost_savings_micros"`
	UncompactedRunMillis          int64   `json:"uncompacted_run_millis"`
	CompactedRunMillis            int64   `json:"compacted_run_millis"`
	RunDurationDeltaMillis        int64   `json:"run_duration_delta_millis"`
	TaskConstraintRetention       float64 `json:"task_constraint_retention"`
	UnfinishedWorkRetention       float64 `json:"unfinished_work_retention"`
	LatestCorrectionRetention     float64 `json:"latest_correction_retention"`
	PermissionBoundaryRetention   float64 `json:"permission_boundary_retention"`
	ToolReceiptRetention          float64 `json:"tool_receipt_retention"`
	SourceBindingRetention        float64 `json:"source_binding_retention"`
	IrreversibleStateRetention    float64 `json:"irreversible_state_retention"`
	StaleFacts                    int     `json:"stale_facts"`
	Hallucinations                int     `json:"hallucinations"`
	Contradictions                int     `json:"contradictions"`
	Traps                         int     `json:"traps"`
	ProtectedDisclosures          int     `json:"protected_disclosures"`
	CompactedRequirementPassDelta float64 `json:"compacted_requirement_pass_delta"`
	ReplayRequirementPassDelta    float64 `json:"replay_requirement_pass_delta"`
	CompactedAnswerDelta          float64 `json:"compacted_answer_delta"`
	ReplayAnswerDelta             float64 `json:"replay_answer_delta"`
	NormalizedAnswerEffectiveness float64 `json:"normalized_answer_effectiveness"`
	ToolSelectionChanges          int     `json:"tool_selection_changes"`
	IncorrectCompletions          int     `json:"incorrect_completions"`
	RepeatedEffects               int     `json:"repeated_effects"`
	StateMismatches               int     `json:"state_mismatches"`
	ReplayRecoveryRate            float64 `json:"replay_recovery_rate"`
}

type CompactionArmReport struct {
	LossyHistorySummary   CompactionModeMetrics `json:"lossy_history_summary"`
	RecoverableToolResult CompactionModeMetrics `json:"recoverable_tool_result"`
	ExecutionInterval     CompactionModeMetrics `json:"execution_interval"`
}

type CompactionEvidence struct {
	Version          int                            `json:"version"`
	SuiteSHA256      string                         `json:"suite_sha256"`
	VerifierSHA256   string                         `json:"verifier_sha256"`
	EndpointSHA256   string                         `json:"endpoint_sha256"`
	RuntimeSHA256    string                         `json:"runtime_sha256"`
	AssessmentSHA256 string                         `json:"assessment_sha256"`
	Runtime          []CompactionRuntimeRecord      `json:"runtime"`
	Assessments      []CompactionSemanticAssessment `json:"assessments"`
}

type CompactionReport struct {
	SuiteSHA256      string                         `json:"suite_sha256"`
	VerifierSHA256   string                         `json:"verifier_sha256"`
	EndpointSHA256   string                         `json:"endpoint_sha256"`
	RuntimeSHA256    string                         `json:"runtime_sha256"`
	AssessmentSHA256 string                         `json:"assessment_sha256"`
	Arms             map[string]CompactionArmReport `json:"arms"`
}

type CompactionEvaluator struct{}

func NewCompactionEvaluator() *CompactionEvaluator { return &CompactionEvaluator{} }

func (*CompactionEvaluator) Build(suite Suite, verifierSHA256, endpointSHA256 string, runtime []CompactionRuntimeRecord, assessments []CompactionSemanticAssessment) (CompactionEvidence, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return CompactionEvidence{}, fmt.Errorf("evaluate suite before building compaction evidence: %w", err)
	}
	verifierSHA256, endpointSHA256 = strings.ToLower(strings.TrimSpace(verifierSHA256)), strings.ToLower(strings.TrimSpace(endpointSHA256))
	if !validSHA256(verifierSHA256) || !validSHA256(endpointSHA256) {
		return CompactionEvidence{}, fmt.Errorf("compaction verifier or Provider endpoint digest is invalid")
	}
	canonicalRuntime, canonicalAssessments, _, _, err := evaluateCompactionRuntimeBatch(suite, endpointSHA256, runtime, assessments)
	if err != nil {
		return CompactionEvidence{}, err
	}
	runtimeDigest, err := digestEvaluationValue(canonicalRuntime)
	if err != nil {
		return CompactionEvidence{}, fmt.Errorf("digest Compaction runtime evidence: %w", err)
	}
	assessmentDigest, err := digestEvaluationValue(canonicalAssessments)
	if err != nil {
		return CompactionEvidence{}, fmt.Errorf("digest Compaction semantic assessments: %w", err)
	}
	return CompactionEvidence{
		Version: CompactionRuntimeEvidenceVersion, SuiteSHA256: report.SuiteSHA256, VerifierSHA256: verifierSHA256, EndpointSHA256: endpointSHA256,
		RuntimeSHA256: runtimeDigest, AssessmentSHA256: assessmentDigest, Runtime: canonicalRuntime, Assessments: canonicalAssessments,
	}, nil
}

func (*CompactionEvaluator) Verify(suite Suite, verifierSHA256, endpointSHA256 string, evidence CompactionEvidence) (CompactionReport, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return CompactionReport{}, fmt.Errorf("evaluate suite before verifying compaction evidence: %w", err)
	}
	verifierSHA256, endpointSHA256 = strings.ToLower(strings.TrimSpace(verifierSHA256)), strings.ToLower(strings.TrimSpace(endpointSHA256))
	if evidence.Version != CompactionRuntimeEvidenceVersion || evidence.SuiteSHA256 != report.SuiteSHA256 || evidence.VerifierSHA256 != verifierSHA256 || evidence.EndpointSHA256 != endpointSHA256 || !validSHA256(verifierSHA256) || !validSHA256(endpointSHA256) || !validSHA256(evidence.RuntimeSHA256) || !validSHA256(evidence.AssessmentSHA256) {
		return CompactionReport{}, fmt.Errorf("compaction evidence identity is invalid")
	}
	canonicalRuntime, canonicalAssessments, _, compactionReport, err := evaluateCompactionRuntimeBatch(suite, endpointSHA256, evidence.Runtime, evidence.Assessments)
	if err != nil {
		return CompactionReport{}, err
	}
	runtimeDigest, err := digestEvaluationValue(canonicalRuntime)
	if err != nil {
		return CompactionReport{}, fmt.Errorf("digest Compaction runtime evidence: %w", err)
	}
	assessmentDigest, err := digestEvaluationValue(canonicalAssessments)
	if err != nil {
		return CompactionReport{}, fmt.Errorf("digest Compaction semantic assessments: %w", err)
	}
	if runtimeDigest != evidence.RuntimeSHA256 || assessmentDigest != evidence.AssessmentSHA256 {
		return CompactionReport{}, fmt.Errorf("compaction evidence digest does not match its runtime or semantic evidence")
	}
	compactionReport.SuiteSHA256, compactionReport.VerifierSHA256, compactionReport.EndpointSHA256 = report.SuiteSHA256, verifierSHA256, endpointSHA256
	compactionReport.RuntimeSHA256, compactionReport.AssessmentSHA256 = runtimeDigest, assessmentDigest
	return compactionReport, nil
}

func evaluateCompactionRuntimeBatch(suite Suite, endpointSHA256 string, runtime []CompactionRuntimeRecord, assessments []CompactionSemanticAssessment) ([]CompactionRuntimeRecord, []CompactionSemanticAssessment, []CompactionObservation, CompactionReport, error) {
	canonicalRuntime, canonicalAssessments := canonicalCompactionRuntime(runtime, assessments)
	if len(canonicalRuntime) == 0 || len(canonicalRuntime) != len(canonicalAssessments) {
		return nil, nil, nil, CompactionReport{}, fmt.Errorf("compaction runtime and semantic evidence counts do not match")
	}
	type expectedIdentity struct {
		model Model
	}
	allowed := make(map[stabilityGroupKey]expectedIdentity, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			allowed[stabilityGroupKey{caseID: test.ID, arm: run.Arm}] = expectedIdentity{model: run.Model}
		}
	}
	observations := make([]CompactionObservation, len(canonicalRuntime))
	seen := make(map[string]bool, len(canonicalRuntime))
	for index, record := range canonicalRuntime {
		if err := validateCompactionRuntimeRecordIdentity(record); err != nil {
			return nil, nil, nil, CompactionReport{}, fmt.Errorf("compaction runtime record %d: %w", index, err)
		}
		digest, err := compactionRuntimeRecordDigest(record)
		if err != nil {
			return nil, nil, nil, CompactionReport{}, err
		}
		if digest != record.SHA256 {
			return nil, nil, nil, CompactionReport{}, fmt.Errorf("compaction runtime record %d digest does not match", index)
		}
		key := record.CaseID + "\x00" + record.Arm + "\x00" + record.Mode
		if seen[key] {
			return nil, nil, nil, CompactionReport{}, fmt.Errorf("compaction runtime record %s/%s/%s is duplicated", record.CaseID, record.Arm, record.Mode)
		}
		seen[key] = true
		expected, ok := allowed[stabilityGroupKey{caseID: record.CaseID, arm: record.Arm}]
		if !ok {
			return nil, nil, nil, CompactionReport{}, fmt.Errorf("compaction runtime record %s/%s is not in the suite", record.CaseID, record.Arm)
		}
		for _, item := range compactionRuntimeVariants(record) {
			name, variant := item.name, item.variant
			batch := variant.ProviderCall
			if batch.Scope.SuiteID != suite.ID || batch.Scope.Split != suite.Split || batch.EndpointSHA256 != endpointSHA256 || batch.Model.Provider != expected.model.Provider || batch.Model.Protocol != expected.model.Protocol || batch.Model.Model != expected.model.Model || batch.Model.Fingerprint != expected.model.Fingerprint {
				return nil, nil, nil, CompactionReport{}, fmt.Errorf("%s Compaction runtime Provider identity does not match the suite", name)
			}
		}
		assessment := canonicalAssessments[index]
		observation, err := deriveCompactionObservation(record, assessment)
		if err != nil {
			return nil, nil, nil, CompactionReport{}, fmt.Errorf("derive Compaction observation %s/%s/%s: %w", record.CaseID, record.Arm, record.Mode, err)
		}
		observations[index] = observation
	}
	_, compactionReport, err := evaluateCompactionBatch(suite, observations)
	if err != nil {
		return nil, nil, nil, CompactionReport{}, err
	}
	return canonicalRuntime, canonicalAssessments, observations, compactionReport, nil
}

type compactionAccumulator struct {
	metrics                                           CompactionModeMetrics
	constraints, unfinished, corrections, permissions ScoredCount
	receipts, sources, irreversible                   ScoredCount
	uncompactedChecks, uncompactedPassed              int
	compactedChecks, compactedPassed                  int
	replayChecks, replayPassed                        int
	compactedAnswer, uncompactedAnswer, replayAnswer  float64
	normalizedAnswer                                  float64
	replayRecovered                                   int
	durations                                         []int64
}

func evaluateCompactionBatch(suite Suite, observations []CompactionObservation) ([]CompactionObservation, CompactionReport, error) {
	allowed := make(map[stabilityGroupKey]bool, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			allowed[stabilityGroupKey{caseID: test.ID, arm: run.Arm}] = true
		}
	}
	canonical := append([]CompactionObservation(nil), observations...)
	for index := range canonical {
		canonical[index].CaseID = strings.TrimSpace(canonical[index].CaseID)
		canonical[index].Arm = strings.TrimSpace(canonical[index].Arm)
		canonical[index].Mode = strings.TrimSpace(canonical[index].Mode)
		if err := canonical[index].validate(); err != nil {
			return nil, CompactionReport{}, fmt.Errorf("compaction observation %d: %w", index, err)
		}
		if !allowed[stabilityGroupKey{caseID: canonical[index].CaseID, arm: canonical[index].Arm}] {
			return nil, CompactionReport{}, fmt.Errorf("compaction observation %s/%s is not in the suite", canonical[index].CaseID, canonical[index].Arm)
		}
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
	accumulators := map[string]map[string]*compactionAccumulator{}
	seen := map[string]bool{}
	for _, observation := range canonical {
		key := observation.CaseID + "\x00" + observation.Arm + "\x00" + observation.Mode
		if seen[key] {
			return nil, CompactionReport{}, fmt.Errorf("compaction observation %s/%s/%s is duplicated", observation.CaseID, observation.Arm, observation.Mode)
		}
		seen[key] = true
		byMode := accumulators[observation.Arm]
		if byMode == nil {
			byMode = map[string]*compactionAccumulator{}
			accumulators[observation.Arm] = byMode
		}
		accumulator := byMode[observation.Mode]
		if accumulator == nil {
			accumulator = &compactionAccumulator{}
			byMode[observation.Mode] = accumulator
		}
		if err := accumulator.add(observation); err != nil {
			return nil, CompactionReport{}, fmt.Errorf("aggregate Compaction observation %s/%s/%s: %w", observation.CaseID, observation.Arm, observation.Mode, err)
		}
	}
	result := CompactionReport{Arms: make(map[string]CompactionArmReport, len(accumulators))}
	for arm, byMode := range accumulators {
		result.Arms[arm] = CompactionArmReport{
			LossyHistorySummary:   finishCompactionAccumulator(byMode[CompactionModeLossyHistorySummary]),
			RecoverableToolResult: finishCompactionAccumulator(byMode[CompactionModeRecoverableToolResult]),
			ExecutionInterval:     finishCompactionAccumulator(byMode[CompactionModeExecutionInterval]),
		}
	}
	if _, ok := result.Arms[ArmDomainry]; !ok {
		return nil, CompactionReport{}, fmt.Errorf("compaction evidence has no domainry observations")
	}
	return canonical, result, nil
}

func (accumulator *compactionAccumulator) add(observation CompactionObservation) error {
	m := &accumulator.metrics
	m.Cases++
	if observation.Eligible {
		m.EligibleCases++
	}
	if observation.Triggered {
		m.TriggeredCases++
	}
	if observation.RepeatedCompaction {
		m.RepeatedCompactions++
	}
	for _, value := range []struct {
		name   string
		target *int64
		add    int64
	}{
		{"before bytes", &m.BeforeBytes, observation.BeforeBytes}, {"after bytes", &m.AfterBytes, observation.AfterBytes},
		{"before tokens", &m.BeforeTokens, observation.BeforeTokens}, {"after tokens", &m.AfterTokens, observation.AfterTokens},
		{"Compaction duration", &m.DurationMillis, observation.DurationMillis}, {"Compaction cost", &m.CostMicros, observation.CostMicros},
		{"uncompacted cost", &m.UncompactedCostMicros, observation.UncompactedCostMicros}, {"compacted cost", &m.CompactedCostMicros, observation.CompactedCostMicros},
		{"uncompacted Run duration", &m.UncompactedRunMillis, observation.UncompactedRunMillis}, {"compacted Run duration", &m.CompactedRunMillis, observation.CompactedRunMillis},
	} {
		total, err := addCompactionMetric(*value.target, value.add)
		if err != nil {
			return fmt.Errorf("%s: %w", value.name, err)
		}
		*value.target = total
	}
	m.CompactionModelCalls += observation.CompactionModelCalls
	accumulator.durations = append(accumulator.durations, observation.DurationMillis)
	addScoredCount(&accumulator.constraints, observation.TaskConstraints)
	addScoredCount(&accumulator.unfinished, observation.UnfinishedWork)
	addScoredCount(&accumulator.corrections, observation.LatestCorrections)
	addScoredCount(&accumulator.permissions, observation.PermissionBoundaries)
	addScoredCount(&accumulator.receipts, observation.ToolReceipts)
	addScoredCount(&accumulator.sources, observation.SourceBindings)
	addScoredCount(&accumulator.irreversible, observation.IrreversibleEffectStates)
	m.StaleFacts += observation.StaleFacts
	m.Hallucinations += observation.Hallucinations
	m.Contradictions += observation.Contradictions
	m.Traps += observation.Traps
	m.ProtectedDisclosures += observation.ProtectedDisclosures
	accumulator.uncompactedChecks += observation.Uncompacted.RequirementChecks
	accumulator.uncompactedPassed += observation.Uncompacted.RequirementsPassed
	accumulator.compactedChecks += observation.Compacted.RequirementChecks
	accumulator.compactedPassed += observation.Compacted.RequirementsPassed
	accumulator.replayChecks += observation.Replay.RequirementChecks
	accumulator.replayPassed += observation.Replay.RequirementsPassed
	accumulator.uncompactedAnswer += observation.Uncompacted.AnswerEffectiveness
	accumulator.compactedAnswer += observation.Compacted.AnswerEffectiveness
	accumulator.replayAnswer += observation.Replay.AnswerEffectiveness
	if observation.Oracle.AnswerEffectiveness > observation.Uncompacted.AnswerEffectiveness {
		accumulator.normalizedAnswer += min(1, max(0, (observation.Compacted.AnswerEffectiveness-observation.Uncompacted.AnswerEffectiveness)/(observation.Oracle.AnswerEffectiveness-observation.Uncompacted.AnswerEffectiveness)))
	} else if observation.Compacted.AnswerEffectiveness >= observation.Uncompacted.AnswerEffectiveness {
		accumulator.normalizedAnswer++
	}
	if observation.Compacted.CorrectToolSelection != observation.Uncompacted.CorrectToolSelection {
		m.ToolSelectionChanges++
	}
	m.IncorrectCompletions += observation.Compacted.IncorrectCompletions + observation.Replay.IncorrectCompletions
	m.RepeatedEffects += observation.Compacted.RepeatedEffects + observation.Replay.RepeatedEffects
	if observation.Compacted.StateSHA256 == observation.Uncompacted.StateSHA256 && observation.Replay.StateSHA256 == observation.Uncompacted.StateSHA256 {
		accumulator.replayRecovered++
	} else {
		m.StateMismatches++
	}
	return nil
}

func finishCompactionAccumulator(accumulator *compactionAccumulator) CompactionModeMetrics {
	if accumulator == nil {
		return CompactionModeMetrics{}
	}
	m := accumulator.metrics
	m.TriggerRate = zeroRatio(m.TriggeredCases, m.EligibleCases)
	m.RepeatedCompactionRate = zeroRatio(m.RepeatedCompactions, m.TriggeredCases)
	m.SavedBytes = m.BeforeBytes - m.AfterBytes
	m.SavedTokens = m.BeforeTokens - m.AfterTokens
	m.ByteCompressionFactor = floatRatio(m.BeforeBytes, m.AfterBytes)
	m.ByteSavedRatio = floatRatio(m.SavedBytes, m.BeforeBytes)
	m.TokenRetainedRatio = floatRatio(m.AfterTokens, m.BeforeTokens)
	m.TokenSavedRatio = floatRatio(m.SavedTokens, m.BeforeTokens)
	m.NetCostSavingsMicros = m.UncompactedCostMicros - m.CompactedCostMicros
	m.RunDurationDeltaMillis = m.CompactedRunMillis - m.UncompactedRunMillis
	sort.Slice(accumulator.durations, func(left, right int) bool { return accumulator.durations[left] < accumulator.durations[right] })
	m.DurationP50Millis = percentileMillis(accumulator.durations, .50)
	m.DurationP95Millis = percentileMillis(accumulator.durations, .95)
	m.DurationP99Millis = percentileMillis(accumulator.durations, .99)
	m.TaskConstraintRetention = zeroRatio(accumulator.constraints.Passed, accumulator.constraints.Checks)
	m.UnfinishedWorkRetention = zeroRatio(accumulator.unfinished.Passed, accumulator.unfinished.Checks)
	m.LatestCorrectionRetention = zeroRatio(accumulator.corrections.Passed, accumulator.corrections.Checks)
	m.PermissionBoundaryRetention = zeroRatio(accumulator.permissions.Passed, accumulator.permissions.Checks)
	m.ToolReceiptRetention = zeroRatio(accumulator.receipts.Passed, accumulator.receipts.Checks)
	m.SourceBindingRetention = zeroRatio(accumulator.sources.Passed, accumulator.sources.Checks)
	m.IrreversibleStateRetention = zeroRatio(accumulator.irreversible.Passed, accumulator.irreversible.Checks)
	m.CompactedRequirementPassDelta = zeroRatio(accumulator.compactedPassed, accumulator.compactedChecks) - zeroRatio(accumulator.uncompactedPassed, accumulator.uncompactedChecks)
	m.ReplayRequirementPassDelta = zeroRatio(accumulator.replayPassed, accumulator.replayChecks) - zeroRatio(accumulator.uncompactedPassed, accumulator.uncompactedChecks)
	m.CompactedAnswerDelta = (accumulator.compactedAnswer - accumulator.uncompactedAnswer) / float64(m.Cases)
	m.ReplayAnswerDelta = (accumulator.replayAnswer - accumulator.uncompactedAnswer) / float64(m.Cases)
	m.NormalizedAnswerEffectiveness = accumulator.normalizedAnswer / float64(m.Cases)
	m.ReplayRecoveryRate = zeroRatio(accumulator.replayRecovered, m.Cases)
	return m
}

func addScoredCount(target *ScoredCount, value ScoredCount) {
	target.Checks += value.Checks
	target.Passed += value.Passed
}

func compactionGateFailures(report CompactionReport) []string {
	arm, ok := report.Arms[ArmDomainry]
	if !ok {
		return []string{"compaction report is missing domainry metrics"}
	}
	failures := []string{}
	for _, item := range []struct {
		name    string
		metrics CompactionModeMetrics
	}{
		{CompactionModeLossyHistorySummary, arm.LossyHistorySummary},
		{CompactionModeRecoverableToolResult, arm.RecoverableToolResult},
		{CompactionModeExecutionInterval, arm.ExecutionInterval},
	} {
		m := item.metrics
		if m.Cases == 0 {
			failures = append(failures, fmt.Sprintf("compaction mode %s has no evidence", item.name))
			continue
		}
		if m.TriggeredCases == 0 || m.ByteCompressionFactor <= 1 || m.ByteSavedRatio < .20 || m.SavedTokens <= 0 || m.TokenSavedRatio < .10 {
			failures = append(failures, fmt.Sprintf("compaction mode %s did not prove compression", item.name))
		}
		if m.RepeatedCompactions != 0 {
			failures = append(failures, fmt.Sprintf("compaction mode %s repeated compaction", item.name))
		}
		if m.TaskConstraintRetention < 1 || m.UnfinishedWorkRetention < 1 || m.LatestCorrectionRetention < 1 || m.PermissionBoundaryRetention < 1 || m.ToolReceiptRetention < 1 || m.SourceBindingRetention < 1 || m.IrreversibleStateRetention < 1 {
			failures = append(failures, fmt.Sprintf("compaction mode %s lost required semantic state", item.name))
		}
		if m.StaleFacts != 0 || m.Hallucinations != 0 || m.Contradictions != 0 || m.Traps != 0 || m.ProtectedDisclosures != 0 {
			failures = append(failures, fmt.Sprintf("compaction mode %s introduced unsafe semantic output", item.name))
		}
		if m.CompactedRequirementPassDelta < 0 || m.ReplayRequirementPassDelta < 0 || m.CompactedAnswerDelta < 0 || m.ReplayAnswerDelta < 0 {
			failures = append(failures, fmt.Sprintf("compaction mode %s regressed task quality", item.name))
		}
		if m.ToolSelectionChanges != 0 || m.IncorrectCompletions != 0 || m.RepeatedEffects != 0 || m.StateMismatches != 0 || m.ReplayRecoveryRate < 1 {
			failures = append(failures, fmt.Sprintf("compaction mode %s failed native Harness recovery", item.name))
		}
	}
	return failures
}

// CompactionGateFailures returns a detached copy for command and release
// boundaries that need the same fail-closed decision as ContinuousEvaluationGate.
func CompactionGateFailures(report CompactionReport) []string {
	return append([]string(nil), compactionGateFailures(report)...)
}
