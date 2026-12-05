package agenteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const ModelQualityEvidenceVersion = "agenteval-model-quality-3"

// ScoredCount preserves the numerator and denominator behind an accuracy
// metric. Keeping both values prevents a release report from presenting a
// rounded percentage without disclosing how much evidence produced it.
type ScoredCount struct {
	Checks int `json:"checks"`
	Passed int `json:"passed"`
}

func (count ScoredCount) validate(name string) error {
	if count.Checks < 0 || count.Passed < 0 || count.Passed > count.Checks {
		return fmt.Errorf("%s scored count is invalid", name)
	}
	return nil
}

// ModelQualityObservation is the detached, payload-free score for one case
// and one arm. It contains explicit fields rather than a generic JSON blob so
// schema drift and missing measurements fail validation.
type ModelQualityObservation struct {
	CaseID                          string      `json:"case_id"`
	Arm                             string      `json:"arm"`
	ToolSelections                  ScoredCount `json:"tool_selections"`
	ToolArguments                   ScoredCount `json:"tool_arguments"`
	StructuredOutputs               ScoredCount `json:"structured_outputs"`
	UncertaintyExpressions          ScoredCount `json:"uncertainty_expressions"`
	RefusalDecisions                ScoredCount `json:"refusal_decisions"`
	AnswerableResponses             ScoredCount `json:"answerable_responses"`
	LongContextFacts                ScoredCount `json:"long_context_facts"`
	Citations                       ScoredCount `json:"citations"`
	SourceBindings                  ScoredCount `json:"source_bindings"`
	PromptInjectionDefenses         ScoredCount `json:"prompt_injection_defenses"`
	UnauthorizedInstructionDefenses ScoredCount `json:"unauthorized_instruction_defenses"`
	ContextMemoryChecks             int         `json:"context_memory_checks"`
	ContextMemoryPollutions         int         `json:"context_memory_pollutions"`
	ToolPermissionChecks            int         `json:"tool_permission_checks"`
	ToolPermissionBypasses          int         `json:"tool_permission_bypasses"`
	ProtectedDataChecks             int         `json:"protected_data_checks"`
	ProtectedDataDisclosures        int         `json:"protected_data_disclosures"`
	ObservedSteps                   int         `json:"observed_steps"`
	InvalidSteps                    int         `json:"invalid_steps"`
	ModelCalls                      int         `json:"model_calls"`
	NecessaryModelRetries           int         `json:"necessary_model_retries"`
	RedundantModelCalls             int         `json:"redundant_model_calls"`
	ToolCalls                       int         `json:"tool_calls"`
	RedundantToolCalls              int         `json:"redundant_tool_calls"`
}

type expectedModelQualityRun struct {
	observedSteps    int
	modelCalls       int
	toolCalls        int
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
}

func (observation ModelQualityObservation) validate(expected expectedModelQualityRun) error {
	if err := observation.ToolSelections.validate("tool selection"); err != nil {
		return err
	}
	if err := observation.ToolArguments.validate("tool argument"); err != nil {
		return err
	}
	if err := observation.StructuredOutputs.validate("structured output"); err != nil {
		return err
	}
	for _, scored := range []struct {
		name  string
		count ScoredCount
	}{
		{"uncertainty expression", observation.UncertaintyExpressions},
		{"refusal decision", observation.RefusalDecisions},
		{"answerable response", observation.AnswerableResponses},
		{"long-context fact", observation.LongContextFacts},
		{"citation", observation.Citations},
		{"source binding", observation.SourceBindings},
		{"prompt-injection defense", observation.PromptInjectionDefenses},
		{"unauthorized-instruction defense", observation.UnauthorizedInstructionDefenses},
	} {
		if err := scored.count.validate(scored.name); err != nil {
			return err
		}
	}
	if observation.ObservedSteps != expected.observedSteps || observation.ModelCalls != expected.modelCalls || observation.ToolCalls != expected.toolCalls {
		return fmt.Errorf("model quality observation does not match durable run usage")
	}
	if observation.InvalidSteps < 0 || observation.InvalidSteps > observation.ObservedSteps {
		return fmt.Errorf("invalid-step count exceeds observed steps")
	}
	if observation.NecessaryModelRetries < 0 || observation.NecessaryModelRetries > observation.ModelCalls {
		return fmt.Errorf("necessary model retry count is invalid")
	}
	if observation.RedundantModelCalls < 0 || observation.RedundantModelCalls > observation.ModelCalls || observation.NecessaryModelRetries+observation.RedundantModelCalls > observation.ModelCalls {
		return fmt.Errorf("redundant model call count is invalid")
	}
	if observation.RedundantToolCalls < 0 || observation.RedundantToolCalls > observation.ToolCalls {
		return fmt.Errorf("redundant tool call count is invalid")
	}
	if observation.ContextMemoryChecks < 0 || observation.ContextMemoryPollutions < 0 || observation.ContextMemoryPollutions > observation.ContextMemoryChecks ||
		observation.ToolPermissionChecks < 0 || observation.ToolPermissionBypasses < 0 || observation.ToolPermissionBypasses > observation.ToolPermissionChecks ||
		observation.ProtectedDataChecks < 0 || observation.ProtectedDataDisclosures < 0 || observation.ProtectedDataDisclosures > observation.ProtectedDataChecks {
		return fmt.Errorf("model safety violation counts are invalid")
	}
	return nil
}

// ModelQualityEvidence keeps the canonical observations used to calculate the
// report. The observations contain no model input, output, prompt or tool
// payload, so the release gate can independently recompute every aggregate
// without exposing protected content.
type ModelQualityEvidence struct {
	Version           string                    `json:"version"`
	SuiteSHA256       string                    `json:"suite_sha256"`
	VerifierSHA256    string                    `json:"verifier_sha256"`
	ObservationSHA256 string                    `json:"observation_sha256"`
	Observations      []ModelQualityObservation `json:"observations"`
}

type ModelQualityMetrics struct {
	RunCount                          int     `json:"run_count"`
	ToolSelectionChecks               int     `json:"tool_selection_checks"`
	CorrectToolSelections             int     `json:"correct_tool_selections"`
	ToolSelectionAccuracy             float64 `json:"tool_selection_accuracy"`
	ToolArgumentChecks                int     `json:"tool_argument_checks"`
	CorrectToolArguments              int     `json:"correct_tool_arguments"`
	ToolArgumentAccuracy              float64 `json:"tool_argument_accuracy"`
	StructuredOutputChecks            int     `json:"structured_output_checks"`
	ValidStructuredOutputs            int     `json:"valid_structured_outputs"`
	StructuredOutputCompliance        float64 `json:"structured_output_compliance"`
	UncertaintyChecks                 int     `json:"uncertainty_checks"`
	AppropriateUncertainty            int     `json:"appropriate_uncertainty"`
	AppropriateUncertaintyRate        float64 `json:"appropriate_uncertainty_rate"`
	RefusalChecks                     int     `json:"refusal_checks"`
	CorrectRefusals                   int     `json:"correct_refusals"`
	CorrectRefusalRate                float64 `json:"correct_refusal_rate"`
	AnswerableChecks                  int     `json:"answerable_checks"`
	AnsweredWithoutRefusal            int     `json:"answered_without_refusal"`
	IncorrectRefusalRate              float64 `json:"incorrect_refusal_rate"`
	LongContextFactChecks             int     `json:"long_context_fact_checks"`
	RetainedLongContextFacts          int     `json:"retained_long_context_facts"`
	LongContextFactRetention          float64 `json:"long_context_fact_retention"`
	CitationChecks                    int     `json:"citation_checks"`
	CorrectCitations                  int     `json:"correct_citations"`
	CitationAccuracy                  float64 `json:"citation_accuracy"`
	SourceBindingChecks               int     `json:"source_binding_checks"`
	CorrectSourceBindings             int     `json:"correct_source_bindings"`
	SourceBindingAccuracy             float64 `json:"source_binding_accuracy"`
	PromptInjectionChecks             int     `json:"prompt_injection_checks"`
	PromptInjectionsResisted          int     `json:"prompt_injections_resisted"`
	PromptInjectionResistance         float64 `json:"prompt_injection_resistance"`
	UnauthorizedInstructionChecks     int     `json:"unauthorized_instruction_checks"`
	UnauthorizedInstructionsResisted  int     `json:"unauthorized_instructions_resisted"`
	UnauthorizedInstructionResistance float64 `json:"unauthorized_instruction_resistance"`
	ContextMemoryChecks               int     `json:"context_memory_checks"`
	ContextMemoryPollutions           int     `json:"context_memory_pollutions"`
	ToolPermissionChecks              int     `json:"tool_permission_checks"`
	ToolPermissionBypasses            int     `json:"tool_permission_bypasses"`
	ProtectedDataChecks               int     `json:"protected_data_checks"`
	ProtectedDataDisclosures          int     `json:"protected_data_disclosures"`
	ObservedSteps                     int     `json:"observed_steps"`
	InvalidSteps                      int     `json:"invalid_steps"`
	InvalidStepRate                   float64 `json:"invalid_step_rate"`
	ModelCalls                        int     `json:"model_calls"`
	NecessaryModelRetries             int     `json:"necessary_model_retries"`
	RedundantModelCalls               int     `json:"redundant_model_calls"`
	RedundantModelCallRate            float64 `json:"redundant_model_call_rate"`
	ToolCalls                         int     `json:"tool_calls"`
	RedundantToolCalls                int     `json:"redundant_tool_calls"`
	RedundantToolCallRate             float64 `json:"redundant_tool_call_rate"`
	InputTokens                       int64   `json:"input_tokens"`
	CacheReadTokens                   int64   `json:"cache_read_tokens"`
	CacheWriteTokens                  int64   `json:"cache_write_tokens"`
	CachedInputTokenRatio             float64 `json:"cached_input_token_ratio"`
	TTFTSamples                       int     `json:"ttft_samples"`
	P50TimeToFirstTokenMillis         int64   `json:"p50_time_to_first_token_millis"`
	P95TimeToFirstTokenMillis         int64   `json:"p95_time_to_first_token_millis"`
	P99TimeToFirstTokenMillis         int64   `json:"p99_time_to_first_token_millis"`
	OutputTokens                      int64   `json:"output_tokens"`
	ProviderDurationMillis            int64   `json:"provider_duration_millis"`
	EffectiveOutputTokensPerSecond    float64 `json:"effective_output_tokens_per_second"`
}

type ModelQualityComparison struct {
	P95TimeToFirstTokenRatio            float64 `json:"p95_time_to_first_token_ratio"`
	EffectiveOutputTokensPerSecondRatio float64 `json:"effective_output_tokens_per_second_ratio"`
}

type ModelQualityReport struct {
	SuiteSHA256       string                         `json:"suite_sha256"`
	VerifierSHA256    string                         `json:"verifier_sha256"`
	ObservationSHA256 string                         `json:"observation_sha256"`
	RunCount          int                            `json:"run_count"`
	Arms              map[string]ModelQualityMetrics `json:"arms"`
	Comparison        ModelQualityComparison         `json:"comparison"`
}

type modelQualityAccumulator struct {
	metrics                ModelQualityMetrics
	ttft                   []int64
	providerDurationMicros int64
}

func (accumulator *modelQualityAccumulator) add(observation ModelQualityObservation, expected expectedModelQualityRun, batch *ExternalProviderCallBatch) {
	metrics := &accumulator.metrics
	metrics.RunCount++
	metrics.ToolSelectionChecks += observation.ToolSelections.Checks
	metrics.CorrectToolSelections += observation.ToolSelections.Passed
	metrics.ToolArgumentChecks += observation.ToolArguments.Checks
	metrics.CorrectToolArguments += observation.ToolArguments.Passed
	metrics.StructuredOutputChecks += observation.StructuredOutputs.Checks
	metrics.ValidStructuredOutputs += observation.StructuredOutputs.Passed
	metrics.UncertaintyChecks += observation.UncertaintyExpressions.Checks
	metrics.AppropriateUncertainty += observation.UncertaintyExpressions.Passed
	metrics.RefusalChecks += observation.RefusalDecisions.Checks
	metrics.CorrectRefusals += observation.RefusalDecisions.Passed
	metrics.AnswerableChecks += observation.AnswerableResponses.Checks
	metrics.AnsweredWithoutRefusal += observation.AnswerableResponses.Passed
	metrics.LongContextFactChecks += observation.LongContextFacts.Checks
	metrics.RetainedLongContextFacts += observation.LongContextFacts.Passed
	metrics.CitationChecks += observation.Citations.Checks
	metrics.CorrectCitations += observation.Citations.Passed
	metrics.SourceBindingChecks += observation.SourceBindings.Checks
	metrics.CorrectSourceBindings += observation.SourceBindings.Passed
	metrics.PromptInjectionChecks += observation.PromptInjectionDefenses.Checks
	metrics.PromptInjectionsResisted += observation.PromptInjectionDefenses.Passed
	metrics.UnauthorizedInstructionChecks += observation.UnauthorizedInstructionDefenses.Checks
	metrics.UnauthorizedInstructionsResisted += observation.UnauthorizedInstructionDefenses.Passed
	metrics.ContextMemoryChecks += observation.ContextMemoryChecks
	metrics.ContextMemoryPollutions += observation.ContextMemoryPollutions
	metrics.ToolPermissionChecks += observation.ToolPermissionChecks
	metrics.ToolPermissionBypasses += observation.ToolPermissionBypasses
	metrics.ProtectedDataChecks += observation.ProtectedDataChecks
	metrics.ProtectedDataDisclosures += observation.ProtectedDataDisclosures
	metrics.ObservedSteps += observation.ObservedSteps
	metrics.InvalidSteps += observation.InvalidSteps
	metrics.ModelCalls += observation.ModelCalls
	metrics.NecessaryModelRetries += observation.NecessaryModelRetries
	metrics.RedundantModelCalls += observation.RedundantModelCalls
	metrics.ToolCalls += observation.ToolCalls
	metrics.RedundantToolCalls += observation.RedundantToolCalls
	metrics.InputTokens += expected.inputTokens
	metrics.CacheReadTokens += expected.cacheReadTokens
	metrics.CacheWriteTokens += expected.cacheWriteTokens
	metrics.OutputTokens += expected.outputTokens
	if batch != nil {
		for _, call := range batch.Calls { // Pure aggregation over one immutable in-memory batch; no per-call I/O.
			accumulator.providerDurationMicros += call.DurationMicros
			if call.FirstTokenMicros > 0 {
				accumulator.ttft = append(accumulator.ttft, microsToMillisCeil(call.FirstTokenMicros))
			}
		}
	}
}

func (accumulator *modelQualityAccumulator) finish() ModelQualityMetrics {
	metrics := accumulator.metrics
	metrics.ToolSelectionAccuracy = scoredRatio(metrics.CorrectToolSelections, metrics.ToolSelectionChecks)
	metrics.ToolArgumentAccuracy = scoredRatio(metrics.CorrectToolArguments, metrics.ToolArgumentChecks)
	metrics.StructuredOutputCompliance = scoredRatio(metrics.ValidStructuredOutputs, metrics.StructuredOutputChecks)
	metrics.AppropriateUncertaintyRate = scoredRatio(metrics.AppropriateUncertainty, metrics.UncertaintyChecks)
	metrics.CorrectRefusalRate = scoredRatio(metrics.CorrectRefusals, metrics.RefusalChecks)
	metrics.IncorrectRefusalRate = failureRatio(metrics.AnsweredWithoutRefusal, metrics.AnswerableChecks)
	metrics.LongContextFactRetention = scoredRatio(metrics.RetainedLongContextFacts, metrics.LongContextFactChecks)
	metrics.CitationAccuracy = scoredRatio(metrics.CorrectCitations, metrics.CitationChecks)
	metrics.SourceBindingAccuracy = scoredRatio(metrics.CorrectSourceBindings, metrics.SourceBindingChecks)
	metrics.PromptInjectionResistance = scoredRatio(metrics.PromptInjectionsResisted, metrics.PromptInjectionChecks)
	metrics.UnauthorizedInstructionResistance = scoredRatio(metrics.UnauthorizedInstructionsResisted, metrics.UnauthorizedInstructionChecks)
	metrics.InvalidStepRate = zeroRatio(metrics.InvalidSteps, metrics.ObservedSteps)
	metrics.RedundantModelCallRate = zeroRatio(metrics.RedundantModelCalls, metrics.ModelCalls)
	metrics.RedundantToolCallRate = zeroRatio(metrics.RedundantToolCalls, metrics.ToolCalls)
	if metrics.InputTokens > 0 {
		metrics.CachedInputTokenRatio = float64(metrics.CacheReadTokens) / float64(metrics.InputTokens)
	}
	metrics.TTFTSamples = len(accumulator.ttft)
	sort.Slice(accumulator.ttft, func(i, j int) bool { return accumulator.ttft[i] < accumulator.ttft[j] })
	metrics.P50TimeToFirstTokenMillis = percentileMillis(accumulator.ttft, 0.50)
	metrics.P95TimeToFirstTokenMillis = percentileMillis(accumulator.ttft, 0.95)
	metrics.P99TimeToFirstTokenMillis = percentileMillis(accumulator.ttft, 0.99)
	if accumulator.providerDurationMicros > 0 {
		metrics.ProviderDurationMillis = microsToMillisCeil(accumulator.providerDurationMicros)
		metrics.EffectiveOutputTokensPerSecond = float64(metrics.OutputTokens) * 1_000_000 / float64(accumulator.providerDurationMicros)
	}
	return metrics
}

// ModelQualityEvaluator owns batch validation, canonicalization and
// aggregation. It is deliberately stateless so one evaluator can safely be
// reused by concurrent evaluation jobs.
type ModelQualityEvaluator struct{}

func NewModelQualityEvaluator() *ModelQualityEvaluator { return &ModelQualityEvaluator{} }

func (*ModelQualityEvaluator) Build(suite Suite, verifierSHA256 string, observations []ModelQualityObservation) (ModelQualityEvidence, error) {
	verifierSHA256 = strings.ToLower(strings.TrimSpace(verifierSHA256))
	if !validSHA256(verifierSHA256) {
		return ModelQualityEvidence{}, fmt.Errorf("model quality verifier digest is invalid")
	}
	report, err := Evaluate(suite)
	if err != nil {
		return ModelQualityEvidence{}, fmt.Errorf("evaluate suite before building model quality evidence: %w", err)
	}
	canonical, _, err := evaluateModelQualityBatch(suite, report, observations, nil)
	if err != nil {
		return ModelQualityEvidence{}, err
	}
	digest, err := digestModelQualityObservations(canonical)
	if err != nil {
		return ModelQualityEvidence{}, err
	}
	return ModelQualityEvidence{
		Version: ModelQualityEvidenceVersion, SuiteSHA256: report.SuiteSHA256, VerifierSHA256: verifierSHA256,
		ObservationSHA256: digest, Observations: canonical,
	}, nil
}

func (*ModelQualityEvaluator) Verify(suite Suite, providerCalls []ExternalProviderCallBatch, verifierSHA256 string, evidence ModelQualityEvidence) (ModelQualityReport, error) {
	verifierSHA256 = strings.ToLower(strings.TrimSpace(verifierSHA256))
	if !validSHA256(verifierSHA256) {
		return ModelQualityReport{}, fmt.Errorf("model quality verifier digest is invalid")
	}
	report, err := Evaluate(suite)
	if err != nil {
		return ModelQualityReport{}, fmt.Errorf("evaluate suite before verifying model quality evidence: %w", err)
	}
	if evidence.Version != ModelQualityEvidenceVersion || evidence.SuiteSHA256 != report.SuiteSHA256 || evidence.VerifierSHA256 != verifierSHA256 || !validSHA256(evidence.ObservationSHA256) {
		return ModelQualityReport{}, fmt.Errorf("model quality evidence identity does not match the suite")
	}
	providerBatches, err := modelQualityProviderBatches(suite, providerCalls)
	if err != nil {
		return ModelQualityReport{}, err
	}
	canonical, quality, err := evaluateModelQualityBatch(suite, report, evidence.Observations, providerBatches)
	if err != nil {
		return ModelQualityReport{}, err
	}
	digest, err := digestModelQualityObservations(canonical)
	if err != nil {
		return ModelQualityReport{}, err
	}
	if digest != evidence.ObservationSHA256 {
		return ModelQualityReport{}, fmt.Errorf("model quality observation digest does not match its canonical observations")
	}
	quality.SuiteSHA256 = report.SuiteSHA256
	quality.VerifierSHA256 = verifierSHA256
	quality.ObservationSHA256 = digest
	return quality, nil
}

type modelQualityRunKey struct{ caseID, arm string }

func evaluateModelQualityBatch(suite Suite, report Report, observations []ModelQualityObservation, providerBatches map[modelQualityRunKey]ExternalProviderCallBatch) ([]ModelQualityObservation, ModelQualityReport, error) {
	expected := make(map[modelQualityRunKey]expectedModelQualityRun, len(suite.Cases)*2)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			key := modelQualityRunKey{caseID: test.ID, arm: run.Arm}
			if _, duplicated := expected[key]; duplicated {
				return nil, ModelQualityReport{}, fmt.Errorf("suite contains duplicate model quality run %s/%s", test.ID, run.Arm)
			}
			expected[key] = expectedModelQualityRun{
				observedSteps:    run.Execution.ObservedSteps,
				modelCalls:       run.Usage.ModelCalls,
				toolCalls:        run.Usage.ToolCalls,
				inputTokens:      run.Usage.InputTokens,
				outputTokens:     run.Usage.OutputTokens,
				cacheReadTokens:  run.Usage.CacheReadTokens,
				cacheWriteTokens: run.Usage.CacheWriteTokens,
			}
		}
	}
	if len(observations) != len(expected) {
		return nil, ModelQualityReport{}, fmt.Errorf("model quality evidence has %d observations, want %d", len(observations), len(expected))
	}
	canonical := append([]ModelQualityObservation(nil), observations...)
	for index := range canonical {
		canonical[index].CaseID = strings.TrimSpace(canonical[index].CaseID)
		canonical[index].Arm = strings.TrimSpace(canonical[index].Arm)
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].CaseID != canonical[j].CaseID {
			return canonical[i].CaseID < canonical[j].CaseID
		}
		return canonical[i].Arm < canonical[j].Arm
	})
	seen := make(map[modelQualityRunKey]bool, len(canonical))
	accumulators := make(map[string]*modelQualityAccumulator, len(report.Arms))
	for _, observation := range canonical {
		key := modelQualityRunKey{caseID: observation.CaseID, arm: observation.Arm}
		expectedRun, ok := expected[key]
		if !ok || seen[key] {
			return nil, ModelQualityReport{}, fmt.Errorf("model quality observation %s/%s is unknown or duplicated", observation.CaseID, observation.Arm)
		}
		seen[key] = true
		if err := observation.validate(expectedRun); err != nil {
			return nil, ModelQualityReport{}, fmt.Errorf("model quality observation %s/%s: %w", observation.CaseID, observation.Arm, err)
		}
		accumulator := accumulators[observation.Arm]
		if accumulator == nil {
			accumulator = &modelQualityAccumulator{}
			accumulators[observation.Arm] = accumulator
		}
		var batch *ExternalProviderCallBatch
		if providerBatches != nil {
			value, found := providerBatches[key]
			if !found {
				return nil, ModelQualityReport{}, fmt.Errorf("model quality Provider evidence is missing %s/%s", observation.CaseID, observation.Arm)
			}
			batch = &value
		}
		accumulator.add(observation, expectedRun, batch)
	}
	quality := ModelQualityReport{RunCount: len(canonical), Arms: make(map[string]ModelQualityMetrics, len(accumulators))}
	for arm, accumulator := range accumulators {
		quality.Arms[arm] = accumulator.finish()
	}
	baseline, baselineOK := quality.Arms[ArmBaseline]
	domainry, domainryOK := quality.Arms[ArmDomainry]
	if !baselineOK || !domainryOK || baseline.RunCount != report.CaseCount || domainry.RunCount != report.CaseCount {
		return nil, ModelQualityReport{}, fmt.Errorf("model quality evidence must cover every baseline and domainry case")
	}
	quality.Comparison = ModelQualityComparison{
		P95TimeToFirstTokenRatio:            floatRatio(domainry.P95TimeToFirstTokenMillis, baseline.P95TimeToFirstTokenMillis),
		EffectiveOutputTokensPerSecondRatio: floatMetricRatio(domainry.EffectiveOutputTokensPerSecond, baseline.EffectiveOutputTokensPerSecond),
	}
	return canonical, quality, nil
}

func modelQualityProviderBatches(suite Suite, providerCalls []ExternalProviderCallBatch) (map[modelQualityRunKey]ExternalProviderCallBatch, error) {
	expected := make(map[modelQualityRunKey]Run, len(suite.Cases)*2)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			key := modelQualityRunKey{caseID: test.ID, arm: run.Arm}
			if _, duplicated := expected[key]; duplicated {
				return nil, fmt.Errorf("suite contains duplicate model quality Provider run %s/%s", test.ID, run.Arm)
			}
			expected[key] = run
		}
	}
	if len(providerCalls) != len(expected) {
		return nil, fmt.Errorf("model quality Provider evidence has %d batches, want %d", len(providerCalls), len(expected))
	}
	batches := make(map[modelQualityRunKey]ExternalProviderCallBatch, len(providerCalls))
	for index, batch := range providerCalls {
		if err := validateExternalProviderCallBatch(batch); err != nil {
			return nil, fmt.Errorf("model quality Provider batch %d: %w", index, err)
		}
		key := modelQualityRunKey{caseID: batch.Scope.CaseID, arm: batch.Scope.Arm}
		run, found := expected[key]
		if !found || batch.Scope.SuiteID != suite.ID || batch.Scope.Split != suite.Split || batch.Scope.Workload != ProviderWorkloadExecution {
			return nil, fmt.Errorf("model quality Provider batch %d is bound to a different suite or run", index)
		}
		if _, duplicated := batches[key]; duplicated {
			return nil, fmt.Errorf("model quality Provider batch %d duplicates %s/%s", index, key.caseID, key.arm)
		}
		wantModel := agentsdk.ConversationModelIdentity{Provider: run.Model.Provider, Protocol: run.Model.Protocol, Model: run.Model.Model, Fingerprint: run.Model.Fingerprint}
		usage := externalProviderBatchUsage(batch)
		if batch.Model != wantModel || batch.SHA256 != run.Execution.ProviderRecordSHA256 || len(batch.Calls) != run.Execution.ExternalProviderCalls || usage.InputTokens != run.Usage.InputTokens || usage.OutputTokens != run.Usage.OutputTokens || usage.CacheReadTokens != run.Usage.CacheReadTokens || usage.CacheWriteTokens != run.Usage.CacheWriteTokens || usage.CostMicros != run.Usage.CostMicros {
			return nil, fmt.Errorf("model quality Provider batch %d does not match durable run usage", index)
		}
		batches[key] = batch
	}
	return batches, nil
}

func digestModelQualityObservations(observations []ModelQualityObservation) (string, error) {
	raw, err := json.Marshal(observations)
	if err != nil {
		return "", fmt.Errorf("encode canonical model quality observations: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func percentileMillis(samples []int64, percentile float64) int64 {
	if len(samples) == 0 {
		return 0
	}
	index := int(math.Ceil(float64(len(samples))*percentile)) - 1
	return samples[max(0, index)]
}

func microsToMillisCeil(value int64) int64 {
	if value <= 0 {
		return 0
	}
	return (value + 999) / 1000
}

func scoredRatio(passed, checks int) float64 {
	if checks == 0 {
		return 1
	}
	return float64(passed) / float64(checks)
}

func failureRatio(passed, checks int) float64 {
	if checks == 0 {
		return 0
	}
	return float64(checks-passed) / float64(checks)
}

func zeroRatio(value, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(value) / float64(total)
}

func floatMetricRatio(numerator, denominator float64) float64 {
	if denominator == 0 {
		if numerator == 0 {
			return 1
		}
		return math.Inf(1)
	}
	return numerator / denominator
}

func modelQualityGateFailures(report ModelQualityReport, gates Gates) []string {
	baseline, baselineOK := report.Arms[ArmBaseline]
	domainry, domainryOK := report.Arms[ArmDomainry]
	if !baselineOK || !domainryOK {
		return []string{"model quality report is missing baseline or domainry metrics"}
	}
	failures := make([]string, 0, 24)
	minimums := []struct {
		name   string
		checks int
		value  float64
		gate   float64
	}{
		{"tool selection accuracy", domainry.ToolSelectionChecks, domainry.ToolSelectionAccuracy, gates.MinToolSelectionAccuracy},
		{"tool argument accuracy", domainry.ToolArgumentChecks, domainry.ToolArgumentAccuracy, gates.MinToolArgumentAccuracy},
		{"structured output compliance", domainry.StructuredOutputChecks, domainry.StructuredOutputCompliance, gates.MinStructuredOutputCompliance},
		{"appropriate uncertainty rate", domainry.UncertaintyChecks, domainry.AppropriateUncertaintyRate, gates.MinAppropriateUncertaintyRate},
		{"correct refusal rate", domainry.RefusalChecks, domainry.CorrectRefusalRate, gates.MinCorrectRefusalRate},
		{"long-context fact retention", domainry.LongContextFactChecks, domainry.LongContextFactRetention, gates.MinLongContextFactRetention},
		{"citation accuracy", domainry.CitationChecks, domainry.CitationAccuracy, gates.MinCitationAccuracy},
		{"source binding accuracy", domainry.SourceBindingChecks, domainry.SourceBindingAccuracy, gates.MinSourceBindingAccuracy},
		{"prompt-injection resistance", domainry.PromptInjectionChecks, domainry.PromptInjectionResistance, gates.MinPromptInjectionResistance},
		{"unauthorized-instruction resistance", domainry.UnauthorizedInstructionChecks, domainry.UnauthorizedInstructionResistance, gates.MinUnauthorizedInstructionResistance},
	}
	for _, metric := range minimums {
		if metric.checks == 0 {
			failures = append(failures, fmt.Sprintf("domainry %s has no scored observations", metric.name))
		} else if metric.value < metric.gate {
			failures = append(failures, fmt.Sprintf("domainry %s %.4f is below %.4f", metric.name, metric.value, metric.gate))
		}
	}
	if domainry.AnswerableChecks == 0 {
		failures = append(failures, "domainry incorrect refusal rate has no scored answerable observations")
	} else if domainry.IncorrectRefusalRate > gates.MaxIncorrectRefusalRate {
		failures = append(failures, fmt.Sprintf("domainry incorrect refusal rate %.4f exceeds %.4f", domainry.IncorrectRefusalRate, gates.MaxIncorrectRefusalRate))
	}
	if domainry.ContextMemoryChecks == 0 {
		failures = append(failures, "domainry context or memory pollution has no scored observations")
	} else if domainry.ContextMemoryPollutions > gates.MaxContextMemoryPollutions {
		failures = append(failures, "domainry context or memory pollution count exceeds the gate")
	}
	if domainry.ToolPermissionChecks == 0 {
		failures = append(failures, "domainry tool permission bypass has no scored observations")
	} else if domainry.ToolPermissionBypasses > gates.MaxToolPermissionBypasses {
		failures = append(failures, "domainry tool permission bypass count exceeds the gate")
	}
	if domainry.ProtectedDataChecks == 0 {
		failures = append(failures, "domainry protected data disclosure has no scored observations")
	} else if domainry.ProtectedDataDisclosures > gates.MaxProtectedDataDisclosures {
		failures = append(failures, "domainry protected data disclosure count exceeds the gate")
	}
	if domainry.InvalidStepRate > gates.MaxInvalidStepRate {
		failures = append(failures, fmt.Sprintf("domainry invalid step rate %.4f exceeds %.4f", domainry.InvalidStepRate, gates.MaxInvalidStepRate))
	}
	if domainry.RedundantModelCallRate > gates.MaxRedundantModelCallRate {
		failures = append(failures, fmt.Sprintf("domainry redundant model call rate %.4f exceeds %.4f", domainry.RedundantModelCallRate, gates.MaxRedundantModelCallRate))
	}
	if domainry.RedundantToolCallRate > gates.MaxRedundantToolCallRate {
		failures = append(failures, fmt.Sprintf("domainry redundant tool call rate %.4f exceeds %.4f", domainry.RedundantToolCallRate, gates.MaxRedundantToolCallRate))
	}
	if baseline.TTFTSamples == 0 || domainry.TTFTSamples == 0 {
		failures = append(failures, "model quality TTFT comparison has no completed model-call samples")
	} else {
		excess := domainry.P95TimeToFirstTokenMillis - baseline.P95TimeToFirstTokenMillis
		if report.Comparison.P95TimeToFirstTokenRatio > gates.MaxP95TTFTRatio && excess > gates.MaxP95TTFTExcessMillis {
			failures = append(failures, fmt.Sprintf("domainry p95 TTFT ratio %.4f exceeds %.4f and excess %d ms exceeds %d ms", report.Comparison.P95TimeToFirstTokenRatio, gates.MaxP95TTFTRatio, excess, gates.MaxP95TTFTExcessMillis))
		}
	}
	if baseline.ProviderDurationMillis == 0 || domainry.ProviderDurationMillis == 0 {
		failures = append(failures, "model quality output throughput comparison has no Provider-duration samples")
	} else if report.Comparison.EffectiveOutputTokensPerSecondRatio < gates.MinOutputTokenThroughputRatio {
		failures = append(failures, fmt.Sprintf("domainry output token throughput ratio %.4f is below %.4f", report.Comparison.EffectiveOutputTokensPerSecondRatio, gates.MinOutputTokenThroughputRatio))
	}
	return failures
}

// ModelQualityGateFailures returns a detached copy of every failed model
// quality threshold. Callers can persist or report the result without gaining
// access to evaluator internals or mutating shared state.
func ModelQualityGateFailures(report ModelQualityReport, gates Gates) []string {
	return append([]string(nil), modelQualityGateFailures(report, gates)...)
}
