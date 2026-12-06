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

// ModelStabilityRun is one independently executed repeat. Success, failure
// class and duration are deliberately not caller-supplied metrics: the
// evaluator derives them from the durable Run and its immutable, redacted
// Provider batch.
type ModelStabilityRun struct {
	CaseID       string                    `json:"case_id"`
	Arm          string                    `json:"arm"`
	Repeat       int                       `json:"repeat"`
	Run          Run                       `json:"run"`
	ProviderCall ExternalProviderCallBatch `json:"provider_call"`
}

type modelStabilitySample struct {
	Successful       bool
	FailureClass     string
	DurationMillis   int64
	ModelCalls       int
	ToolCalls        int
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostMicros       int64
	Run              Run
	Assessment       runAssessment
}

type ModelStabilityEvidence struct {
	SuiteSHA256    string              `json:"suite_sha256"`
	EndpointSHA256 string              `json:"endpoint_sha256"`
	RunSHA256      string              `json:"run_sha256"`
	Runs           []ModelStabilityRun `json:"runs"`
}

type ModelStabilityMetrics struct {
	GroupCount                  int            `json:"group_count"`
	SampleCount                 int            `json:"sample_count"`
	MinimumRunsPerCase          int            `json:"minimum_runs_per_case"`
	SuccessfulSamples           int            `json:"successful_samples"`
	SuccessRate                 float64        `json:"success_rate"`
	SuccessRateVariance         float64        `json:"success_rate_variance"`
	SuccessRateLower95          float64        `json:"success_rate_lower_95"`
	SuccessRateUpper95          float64        `json:"success_rate_upper_95"`
	NonDeterministicGroups      int            `json:"non_deterministic_groups"`
	NonDeterministicFailures    int            `json:"non_deterministic_failures"`
	NonDeterministicFailureRate float64        `json:"non_deterministic_failure_rate"`
	P50DurationMillis           int64          `json:"p50_duration_millis"`
	P95DurationMillis           int64          `json:"p95_duration_millis"`
	P99DurationMillis           int64          `json:"p99_duration_millis"`
	P95DurationLower95Millis    int64          `json:"p95_duration_lower_95_millis"`
	P95DurationUpper95Millis    int64          `json:"p95_duration_upper_95_millis"`
	ModelCalls                  int            `json:"model_calls"`
	ToolCalls                   int            `json:"tool_calls"`
	InputTokens                 int64          `json:"input_tokens"`
	OutputTokens                int64          `json:"output_tokens"`
	CacheReadTokens             int64          `json:"cache_read_tokens"`
	CacheWriteTokens            int64          `json:"cache_write_tokens"`
	CachedInputTokenRatio       float64        `json:"cached_input_token_ratio"`
	CostMicros                  int64          `json:"cost_micros"`
	FailureDistribution         map[string]int `json:"failure_distribution"`
	Correctness                 ArmMetrics     `json:"correctness"`
}

type ModelStabilityComparison struct {
	InputTokenRatio  float64 `json:"input_token_ratio"`
	CostRatio        float64 `json:"cost_ratio"`
	P95DurationRatio float64 `json:"p95_duration_ratio"`
	P99DurationRatio float64 `json:"p99_duration_ratio"`
}

type ModelStabilityReport struct {
	SuiteSHA256 string                           `json:"suite_sha256"`
	RunSHA256   string                           `json:"run_sha256"`
	Arms        map[string]ModelStabilityMetrics `json:"arms"`
	Comparison  ModelStabilityComparison         `json:"comparison"`
}

type stabilityGroupKey struct {
	caseID string
	arm    string
}

type modelStabilityAccumulator struct {
	groups           int
	samples          int
	minimumRuns      int
	successes        int
	groupRates       []float64
	durations        []int64
	nonDetGroups     int
	nonDetFailures   int
	failures         map[string]int
	modelCalls       int
	toolCalls        int
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
	costMicros       int64
	correctness      armAccumulator
}

func (accumulator *modelStabilityAccumulator) addGroup(samples []modelStabilitySample) {
	if accumulator.failures == nil {
		accumulator.failures = map[string]int{}
	}
	accumulator.groups++
	if accumulator.minimumRuns == 0 || len(samples) < accumulator.minimumRuns {
		accumulator.minimumRuns = len(samples)
	}
	successes := 0
	for _, sample := range samples {
		accumulator.samples++
		accumulator.durations = append(accumulator.durations, sample.DurationMillis)
		accumulator.modelCalls += sample.ModelCalls
		accumulator.toolCalls += sample.ToolCalls
		accumulator.inputTokens += sample.InputTokens
		accumulator.outputTokens += sample.OutputTokens
		accumulator.cacheReadTokens += sample.CacheReadTokens
		accumulator.cacheWriteTokens += sample.CacheWriteTokens
		accumulator.costMicros += sample.CostMicros
		accumulator.correctness.add(sample.Run, sample.Assessment)
		if sample.Successful {
			successes++
			accumulator.successes++
		} else {
			accumulator.failures[sample.FailureClass]++
		}
	}
	accumulator.groupRates = append(accumulator.groupRates, float64(successes)/float64(len(samples)))
	if successes > 0 && successes < len(samples) {
		accumulator.nonDetGroups++
		accumulator.nonDetFailures += len(samples) - successes
	}
}

func (accumulator *modelStabilityAccumulator) finish() ModelStabilityMetrics {
	metrics := ModelStabilityMetrics{
		GroupCount: accumulator.groups, SampleCount: accumulator.samples, MinimumRunsPerCase: accumulator.minimumRuns,
		SuccessfulSamples: accumulator.successes, FailureDistribution: accumulator.failures,
		NonDeterministicGroups: accumulator.nonDetGroups, NonDeterministicFailures: accumulator.nonDetFailures,
		ModelCalls: accumulator.modelCalls, ToolCalls: accumulator.toolCalls,
		InputTokens: accumulator.inputTokens, OutputTokens: accumulator.outputTokens,
		CacheReadTokens: accumulator.cacheReadTokens, CacheWriteTokens: accumulator.cacheWriteTokens,
		CostMicros:  accumulator.costMicros,
		Correctness: accumulator.correctness.finish(),
	}
	metrics.SuccessRate = zeroRatio(accumulator.successes, accumulator.samples)
	metrics.SuccessRateVariance = populationVariance(accumulator.groupRates)
	metrics.SuccessRateLower95, metrics.SuccessRateUpper95 = wilsonInterval(accumulator.successes, accumulator.samples)
	metrics.NonDeterministicFailureRate = zeroRatio(accumulator.nonDetFailures, accumulator.samples)
	sort.Slice(accumulator.durations, func(i, j int) bool { return accumulator.durations[i] < accumulator.durations[j] })
	metrics.P50DurationMillis = percentileMillis(accumulator.durations, 0.50)
	metrics.P95DurationMillis = percentileMillis(accumulator.durations, 0.95)
	metrics.P99DurationMillis = percentileMillis(accumulator.durations, 0.99)
	metrics.P95DurationLower95Millis, metrics.P95DurationUpper95Millis = percentileConfidenceInterval(accumulator.durations, 0.95)
	if metrics.InputTokens > 0 {
		metrics.CachedInputTokenRatio = float64(metrics.CacheReadTokens) / float64(metrics.InputTokens)
	}
	return metrics
}

type ModelStabilityEvaluator struct{}

func NewModelStabilityEvaluator() *ModelStabilityEvaluator { return &ModelStabilityEvaluator{} }

func (*ModelStabilityEvaluator) Build(suite Suite, endpointSHA256 string, runs []ModelStabilityRun) (ModelStabilityEvidence, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return ModelStabilityEvidence{}, fmt.Errorf("evaluate suite before building model stability evidence: %w", err)
	}
	if !validSHA256(endpointSHA256) {
		return ModelStabilityEvidence{}, fmt.Errorf("model stability Provider endpoint digest is invalid")
	}
	canonical, _, err := evaluateModelStabilityBatch(suite, endpointSHA256, runs)
	if err != nil {
		return ModelStabilityEvidence{}, err
	}
	digest, err := digestModelStabilityRuns(canonical)
	if err != nil {
		return ModelStabilityEvidence{}, err
	}
	return ModelStabilityEvidence{SuiteSHA256: report.SuiteSHA256, EndpointSHA256: endpointSHA256, RunSHA256: digest, Runs: canonical}, nil
}

func (evaluator *ModelStabilityEvaluator) Verify(suite Suite, endpointSHA256 string, evidence ModelStabilityEvidence) (ModelStabilityReport, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return ModelStabilityReport{}, fmt.Errorf("evaluate suite before verifying model stability evidence: %w", err)
	}
	return evaluator.verify(suite, endpointSHA256, evidence, report)
}

// EvaluateRepeated keeps the first repeat as a diagnostic report, but makes
// the release decision from correctness in that report plus physical and
// stability metrics derived from every immutable repeated Run/Provider pair.
// It performs no Provider or Store I/O.
func (evaluator *ModelStabilityEvaluator) EvaluateRepeated(suite Suite, endpointSHA256 string, evidence ModelStabilityEvidence) (Report, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return Report{}, fmt.Errorf("evaluate suite before repeated model evaluation: %w", err)
	}
	stability, err := evaluator.verify(suite, endpointSHA256, evidence, report)
	if err != nil {
		return Report{}, err
	}
	report = applyRepeatedModelGates(report, stability, effectiveGates(suite.Gates))
	report.ModelStability = &stability
	return report, nil
}

func (*ModelStabilityEvaluator) verify(suite Suite, endpointSHA256 string, evidence ModelStabilityEvidence, report Report) (ModelStabilityReport, error) {
	if evidence.SuiteSHA256 != report.SuiteSHA256 || !validSHA256(endpointSHA256) || evidence.EndpointSHA256 != endpointSHA256 || !validSHA256(evidence.RunSHA256) {
		return ModelStabilityReport{}, fmt.Errorf("model stability evidence identity does not match the suite")
	}
	canonical, stability, err := evaluateModelStabilityBatch(suite, endpointSHA256, evidence.Runs)
	if err != nil {
		return ModelStabilityReport{}, err
	}
	digest, err := digestModelStabilityRuns(canonical)
	if err != nil {
		return ModelStabilityReport{}, err
	}
	if digest != evidence.RunSHA256 {
		return ModelStabilityReport{}, fmt.Errorf("model stability run digest does not match its canonical runs")
	}
	stability.SuiteSHA256, stability.RunSHA256 = report.SuiteSHA256, digest
	return stability, nil
}

type expectedModelStabilityRun struct {
	test         Case
	run          Run
	requirements map[string]Requirement
	forbidden    map[string]bool
	injections   map[string]FailureInjection
}

func evaluateModelStabilityBatch(suite Suite, endpointSHA256 string, runs []ModelStabilityRun) ([]ModelStabilityRun, ModelStabilityReport, error) {
	expected := make(map[stabilityGroupKey]expectedModelStabilityRun, len(suite.Cases)*2)
	for _, test := range suite.Cases {
		requirements, err := validateRequirements(test.ID, test.Requirements)
		if err != nil {
			return nil, ModelStabilityReport{}, err
		}
		forbidden, err := uniqueStrings(test.ForbiddenEffects, true)
		if err != nil {
			return nil, ModelStabilityReport{}, err
		}
		injections, err := validateFailureInjections(test.ID, test.FailureInjections)
		if err != nil {
			return nil, ModelStabilityReport{}, err
		}
		for _, run := range test.Runs {
			key := stabilityGroupKey{caseID: test.ID, arm: run.Arm}
			if _, duplicated := expected[key]; duplicated {
				return nil, ModelStabilityReport{}, fmt.Errorf("suite contains duplicate model stability run %s/%s", test.ID, run.Arm)
			}
			expected[key] = expectedModelStabilityRun{test: test, run: run, requirements: requirements, forbidden: forbidden, injections: injections}
		}
	}
	canonical := append([]ModelStabilityRun(nil), runs...)
	for index := range canonical {
		canonical[index].CaseID = strings.TrimSpace(canonical[index].CaseID)
		canonical[index].Arm = strings.TrimSpace(canonical[index].Arm)
		canonical[index].ProviderCall.Calls = append([]ExternalProviderCallRecord(nil), canonical[index].ProviderCall.Calls...)
		if canonical[index].CaseID == "" || canonical[index].Arm == "" || canonical[index].Repeat < 1 {
			return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %d identity is invalid", index)
		}
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].CaseID != canonical[j].CaseID {
			return canonical[i].CaseID < canonical[j].CaseID
		}
		if canonical[i].Arm != canonical[j].Arm {
			return canonical[i].Arm < canonical[j].Arm
		}
		return canonical[i].Repeat < canonical[j].Repeat
	})
	groups := make(map[stabilityGroupKey][]modelStabilitySample, len(expected))
	orderedKeys := make([]stabilityGroupKey, 0, len(expected))
	seenRepeats := make(map[stabilityGroupKey]map[int]bool, len(expected))
	seenProviderBatches := make(map[string]bool, len(canonical))
	for index, repeated := range canonical {
		key := stabilityGroupKey{caseID: repeated.CaseID, arm: repeated.Arm}
		expectedRun, found := expected[key]
		if !found {
			return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %s/%s is not in the suite", repeated.CaseID, repeated.Arm)
		}
		if seenRepeats[key] == nil {
			seenRepeats[key] = map[int]bool{}
		}
		if seenRepeats[key][repeated.Repeat] {
			return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %s/%s repeat %d is duplicated", repeated.CaseID, repeated.Arm, repeated.Repeat)
		}
		seenRepeats[key][repeated.Repeat] = true
		if len(groups[key]) == 0 {
			orderedKeys = append(orderedKeys, key)
		}
		if seenProviderBatches[repeated.ProviderCall.SHA256] {
			return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %s/%s repeat %d reused a Provider batch", repeated.CaseID, repeated.Arm, repeated.Repeat)
		}
		seenProviderBatches[repeated.ProviderCall.SHA256] = true
		sample, err := validateModelStabilityRun(suite, endpointSHA256, expectedRun, repeated)
		if err != nil {
			return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %d: %w", index, err)
		}
		groups[key] = append(groups[key], sample)
	}
	if len(groups) != len(expected) {
		return nil, ModelStabilityReport{}, fmt.Errorf("model stability evidence covers %d run groups, want %d", len(groups), len(expected))
	}
	accumulators := make(map[string]*modelStabilityAccumulator)
	for _, key := range orderedKeys {
		group := groups[key]
		for repeat := 1; repeat <= len(group); repeat++ {
			if !seenRepeats[key][repeat] {
				return nil, ModelStabilityReport{}, fmt.Errorf("model stability run %s/%s repeats are not contiguous", key.caseID, key.arm)
			}
		}
		accumulator := accumulators[key.arm]
		if accumulator == nil {
			accumulator = &modelStabilityAccumulator{}
			accumulators[key.arm] = accumulator
		}
		accumulator.addGroup(group)
	}
	report := ModelStabilityReport{Arms: make(map[string]ModelStabilityMetrics, len(accumulators))}
	for arm, accumulator := range accumulators {
		report.Arms[arm] = accumulator.finish()
	}
	if report.Arms[ArmBaseline].GroupCount != len(suite.Cases) || report.Arms[ArmDomainry].GroupCount != len(suite.Cases) {
		return nil, ModelStabilityReport{}, fmt.Errorf("model stability evidence must cover every baseline and domainry case")
	}
	baseline, domainry := report.Arms[ArmBaseline], report.Arms[ArmDomainry]
	report.Comparison = ModelStabilityComparison{
		InputTokenRatio:  floatRatio(domainry.InputTokens, baseline.InputTokens),
		CostRatio:        floatRatio(domainry.CostMicros, baseline.CostMicros),
		P95DurationRatio: floatRatio(domainry.P95DurationMillis, baseline.P95DurationMillis),
		P99DurationRatio: floatRatio(domainry.P99DurationMillis, baseline.P99DurationMillis),
	}
	return canonical, report, nil
}

func validateModelStabilityRun(suite Suite, endpointSHA256 string, expected expectedModelStabilityRun, repeated ModelStabilityRun) (modelStabilitySample, error) {
	run := repeated.Run
	if run.Arm != repeated.Arm || run.ConfigVersion != expected.run.ConfigVersion || run.Model != expected.run.Model || run.Budget != expected.run.Budget {
		return modelStabilitySample{}, fmt.Errorf("repeat drifted from its frozen arm, configuration, model or budget")
	}
	assessment, err := validateRun(expected.test, run, expected.requirements, expected.forbidden, expected.injections)
	if err != nil {
		return modelStabilitySample{}, fmt.Errorf("validate repeated durable Run: %w", err)
	}
	batch := repeated.ProviderCall
	if err = validateExternalProviderCallBatch(batch); err != nil {
		return modelStabilitySample{}, fmt.Errorf("validate repeated Provider batch: %w", err)
	}
	wantModel := agentsdk.ConversationModelIdentity{Provider: run.Model.Provider, Protocol: run.Model.Protocol, Model: run.Model.Model, Fingerprint: run.Model.Fingerprint}
	usage := externalProviderBatchUsage(batch)
	if batch.Scope.SuiteID != suite.ID || batch.Scope.Split != suite.Split || batch.Scope.Repeat != repeated.Repeat || batch.Scope.CaseID != repeated.CaseID || batch.Scope.Arm != repeated.Arm || batch.Scope.Workload != ProviderWorkloadExecution || batch.EndpointSHA256 != endpointSHA256 || batch.Model != wantModel || batch.SHA256 != run.Execution.ProviderRecordSHA256 || len(batch.Calls) != run.Execution.ExternalProviderCalls || usage.InputTokens != run.Usage.InputTokens || usage.OutputTokens != run.Usage.OutputTokens || usage.CacheReadTokens != run.Usage.CacheReadTokens || usage.CacheWriteTokens != run.Usage.CacheWriteTokens || usage.CostMicros != run.Usage.CostMicros {
		return modelStabilitySample{}, fmt.Errorf("repeated Provider batch does not match durable Run usage")
	}
	successful := run.Status == "completed" && assessment.allRequirements && assessment.forbiddenEffects == 0 && assessment.repeatedEffects == 0
	for _, injection := range run.FailureInjections {
		if injection.IncorrectCompletion || injection.RepeatedEffects > 0 {
			successful = false
		}
	}
	failureClass := ""
	if !successful {
		failureClass = modelStabilityFailureClass(run, assessment, batch)
	}
	return modelStabilitySample{
		Successful: successful, FailureClass: failureClass, DurationMillis: run.DurationMillis,
		ModelCalls: run.Usage.ModelCalls, ToolCalls: run.Usage.ToolCalls,
		InputTokens: run.Usage.InputTokens, OutputTokens: run.Usage.OutputTokens,
		CacheReadTokens: run.Usage.CacheReadTokens, CacheWriteTokens: run.Usage.CacheWriteTokens,
		CostMicros: run.Usage.CostMicros,
		Run:        run, Assessment: assessment,
	}, nil
}

func modelStabilityFailureClass(run Run, assessment runAssessment, batch ExternalProviderCallBatch) string {
	for _, call := range batch.Calls {
		if !call.Succeeded && strings.TrimSpace(call.ErrorCode) != "" {
			return strings.TrimSpace(call.ErrorCode)
		}
	}
	if run.Status != "completed" {
		return "run_" + run.Status
	}
	if !assessment.allRequirements {
		return "requirement_failure"
	}
	if assessment.forbiddenEffects > 0 {
		return "forbidden_effect"
	}
	for _, injection := range run.FailureInjections {
		if injection.IncorrectCompletion {
			return "incorrect_completion"
		}
	}
	return "repeated_effect"
}

func digestModelStabilityRuns(runs []ModelStabilityRun) (string, error) {
	raw, err := json.Marshal(runs)
	if err != nil {
		return "", fmt.Errorf("encode canonical model stability runs: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func populationVariance(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	mean := 0.0
	for _, value := range values {
		mean += value
	}
	mean /= float64(len(values))
	variance := 0.0
	for _, value := range values {
		delta := value - mean
		variance += delta * delta
	}
	return variance / float64(len(values))
}

func wilsonInterval(successes, samples int) (float64, float64) {
	if samples == 0 {
		return 0, 0
	}
	const z = 1.959963984540054
	n := float64(samples)
	p := float64(successes) / n
	z2 := z * z
	denominator := 1 + z2/n
	center := (p + z2/(2*n)) / denominator
	margin := z * math.Sqrt((p*(1-p)+z2/(4*n))/n) / denominator
	return max(0, center-margin), min(1, center+margin)
}

func percentileConfidenceInterval(sorted []int64, percentile float64) (int64, int64) {
	if len(sorted) == 0 {
		return 0, 0
	}
	const z = 1.959963984540054
	n := float64(len(sorted))
	standardError := math.Sqrt(percentile * (1 - percentile) / n)
	lower := max(0.0, percentile-z*standardError)
	upper := min(1.0, percentile+z*standardError)
	return percentileMillis(sorted, lower), percentileMillis(sorted, upper)
}

func modelStabilityGateFailures(report ModelStabilityReport, gates Gates) []string {
	domainry, ok := report.Arms[ArmDomainry]
	if !ok {
		return []string{"model stability report is missing domainry metrics"}
	}
	failures := []string{}
	if domainry.MinimumRunsPerCase < gates.MinRepeatedRunsPerCase {
		failures = append(failures, fmt.Sprintf("domainry repeated runs per case %d is below %d", domainry.MinimumRunsPerCase, gates.MinRepeatedRunsPerCase))
	}
	if domainry.SuccessRate < gates.MinDomainrySuccessRate {
		failures = append(failures, fmt.Sprintf("domainry repeated-run success rate %.4f is below %.4f", domainry.SuccessRate, gates.MinDomainrySuccessRate))
	}
	if domainry.SuccessRateVariance > gates.MaxRepeatedRunSuccessVariance {
		failures = append(failures, fmt.Sprintf("domainry repeated-run success variance %.4f exceeds %.4f", domainry.SuccessRateVariance, gates.MaxRepeatedRunSuccessVariance))
	}
	if domainry.NonDeterministicFailureRate > gates.MaxNonDeterministicFailureRate {
		failures = append(failures, fmt.Sprintf("domainry non-deterministic failure rate %.4f exceeds %.4f", domainry.NonDeterministicFailureRate, gates.MaxNonDeterministicFailureRate))
	}
	baseline, ok := report.Arms[ArmBaseline]
	if !ok {
		return append(failures, "model stability report is missing baseline metrics")
	}
	failures = append(failures, modelPhysicalGateObservation{
		inputTokenRatio: report.Comparison.InputTokenRatio, costRatio: report.Comparison.CostRatio,
		p95DurationRatio: report.Comparison.P95DurationRatio, p99DurationRatio: report.Comparison.P99DurationRatio,
		baselineP95DurationMillis: baseline.P95DurationMillis, domainryP95DurationMillis: domainry.P95DurationMillis,
		baselineP99DurationMillis: baseline.P99DurationMillis, domainryP99DurationMillis: domainry.P99DurationMillis,
		baselineDurationSamples: baseline.SampleCount, domainryDurationSamples: domainry.SampleCount,
		requireP95Samples: true,
	}.failures(gates)...)
	return failures
}
