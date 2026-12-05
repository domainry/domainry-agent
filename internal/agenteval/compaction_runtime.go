package agenteval

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const CompactionRuntimeEvidenceVersion = 1

// CompactionRunAuditEvidence is the bounded, content-addressed production Run
// audit used by the evaluator. It deliberately excludes messages, prompts,
// tool arguments/results and credentials.
type CompactionRunAuditEvidence struct {
	RunID                string                                  `json:"run_id"`
	ConversationID       string                                  `json:"conversation_id"`
	Status               string                                  `json:"status"`
	Attempt              int                                     `json:"attempt"`
	Metrics              agentsdk.ConversationRunMetrics         `json:"metrics"`
	Compactions          []agentsdk.ConversationCompactionNotice `json:"compactions,omitempty"`
	ModelAttempts        []agentsdk.ConversationModelAttempt     `json:"model_attempts,omitempty"`
	Audit                []agentsdk.ConversationRunAuditEvent    `json:"audit"`
	AuditComplete        bool                                    `json:"audit_complete"`
	DurationMilliseconds int64                                   `json:"duration_millis"`
	SHA256               string                                  `json:"sha256"`
}

type CompactionRuntimeVariant struct {
	Run          CompactionRunAuditEvidence `json:"run"`
	ProviderCall ExternalProviderCallBatch  `json:"provider_call"`
}

// CompactionRuntimeRecord binds four independently executed production runs.
// Physical metrics are derived from these audits and Provider batches; callers
// cannot supply byte, token, call-count, latency or cost observations.
type CompactionRuntimeRecord struct {
	Version     int                      `json:"version"`
	CaseID      string                   `json:"case_id"`
	Arm         string                   `json:"arm"`
	Mode        string                   `json:"mode"`
	Uncompacted CompactionRuntimeVariant `json:"uncompacted"`
	Oracle      CompactionRuntimeVariant `json:"oracle"`
	Compacted   CompactionRuntimeVariant `json:"compacted"`
	Replay      CompactionRuntimeVariant `json:"replay"`
	SHA256      string                   `json:"sha256"`
}

// CompactionSemanticAssessment is verifier-owned. It contains only semantic
// judgments and is bound to one immutable runtime record. All physical fields
// remain exclusively owned by CompactionRuntimeRecord.
type CompactionSemanticAssessment struct {
	CaseID                   string            `json:"case_id"`
	Arm                      string            `json:"arm"`
	Mode                     string            `json:"mode"`
	RuntimeSHA256            string            `json:"runtime_sha256"`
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

type namedCompactionRuntimeVariant struct {
	name    string
	variant CompactionRuntimeVariant
}

func compactionRuntimeVariants(record CompactionRuntimeRecord) []namedCompactionRuntimeVariant {
	return []namedCompactionRuntimeVariant{
		{name: "uncompacted", variant: record.Uncompacted},
		{name: "oracle", variant: record.Oracle},
		{name: "compacted", variant: record.Compacted},
		{name: "replay", variant: record.Replay},
	}
}

func NewCompactionRunAuditEvidence(run agentsdk.ConversationRun) (CompactionRunAuditEvidence, error) {
	projection := CompactionRunAuditEvidence{
		RunID: run.ID, ConversationID: run.ConversationID, Status: run.Status, Attempt: run.Attempt,
		Metrics: run.Metrics, Compactions: run.Compactions, ModelAttempts: run.ModelAttempts,
		Audit: run.Audit, AuditComplete: run.AuditComplete, DurationMilliseconds: run.DurationMilliseconds,
	}
	// JSON cloning owns nested usage maps without retaining caller-owned mutable
	// slices. This is in-memory canonicalization, not a persistence round trip.
	raw, err := json.Marshal(projection)
	if err != nil {
		return CompactionRunAuditEvidence{}, fmt.Errorf("encode Compaction Run audit projection: %w", err)
	}
	if err = json.Unmarshal(raw, &projection); err != nil {
		return CompactionRunAuditEvidence{}, fmt.Errorf("clone Compaction Run audit projection: %w", err)
	}
	if err = validateCompactionRunAudit(projection, false); err != nil {
		return CompactionRunAuditEvidence{}, err
	}
	projection.SHA256, err = compactionRunAuditDigest(projection)
	if err != nil {
		return CompactionRunAuditEvidence{}, err
	}
	return projection, nil
}

func NewCompactionRuntimeRecord(caseID, arm, mode string, uncompacted, oracle, compacted, replay CompactionRuntimeVariant) (CompactionRuntimeRecord, error) {
	record := CompactionRuntimeRecord{
		Version: CompactionRuntimeEvidenceVersion, CaseID: strings.TrimSpace(caseID), Arm: strings.TrimSpace(arm), Mode: strings.TrimSpace(mode),
		Uncompacted: uncompacted, Oracle: oracle, Compacted: compacted, Replay: replay,
	}
	if err := validateCompactionRuntimeRecordIdentity(record); err != nil {
		return CompactionRuntimeRecord{}, err
	}
	var err error
	record.SHA256, err = compactionRuntimeRecordDigest(record)
	if err != nil {
		return CompactionRuntimeRecord{}, err
	}
	return record, nil
}

func validateCompactionRuntimeRecordIdentity(record CompactionRuntimeRecord) error {
	if record.Version != CompactionRuntimeEvidenceVersion || strings.TrimSpace(record.CaseID) == "" || strings.TrimSpace(record.Arm) == "" || !containsExact(compactionModes, strings.TrimSpace(record.Mode)) {
		return fmt.Errorf("compaction runtime record identity is invalid")
	}
	seenRuns := map[string]bool{}
	var endpoint, factory string
	var model agentsdk.ConversationModelIdentity
	for _, item := range compactionRuntimeVariants(record) {
		name, variant := item.name, item.variant
		if err := validateCompactionRunAudit(variant.Run, true); err != nil {
			return fmt.Errorf("%s Compaction Run audit: %w", name, err)
		}
		if seenRuns[variant.Run.RunID] {
			return fmt.Errorf("compaction runtime variants reuse Run %s", variant.Run.RunID)
		}
		seenRuns[variant.Run.RunID] = true
		if err := validateExternalProviderCallBatch(variant.ProviderCall); err != nil {
			return fmt.Errorf("%s Compaction Provider batch: %w", name, err)
		}
		scope := variant.ProviderCall.Scope
		if scope.Workload != ProviderWorkloadCompaction || scope.RequestID != variant.Run.RunID || scope.CaseID != record.CaseID || scope.Arm != record.Arm {
			return fmt.Errorf("%s Compaction Provider batch does not match its runtime identity", name)
		}
		for _, call := range variant.ProviderCall.Calls {
			if !call.Succeeded {
				return fmt.Errorf("%s Compaction Provider batch contains a failed call", name)
			}
		}
		if variant.Run.Metrics.ModelCalls != len(variant.ProviderCall.Calls) {
			return fmt.Errorf("%s Compaction Run model-call count does not match its Provider batch", name)
		}
		if endpoint == "" {
			endpoint, factory, model = variant.ProviderCall.EndpointSHA256, variant.ProviderCall.FactoryVersion, variant.ProviderCall.Model
		} else if endpoint != variant.ProviderCall.EndpointSHA256 || factory != variant.ProviderCall.FactoryVersion || model != variant.ProviderCall.Model {
			return fmt.Errorf("compaction runtime variants use different Provider identities")
		}
	}
	return nil
}

func validateCompactionRunAudit(audit CompactionRunAuditEvidence, verifyDigest bool) error {
	if strings.TrimSpace(audit.RunID) == "" || strings.TrimSpace(audit.ConversationID) == "" || audit.Status != "completed" || audit.Attempt < 1 || !audit.AuditComplete || audit.DurationMilliseconds < 0 || len(audit.Audit) == 0 {
		return fmt.Errorf("compaction Run audit identity or terminal state is invalid")
	}
	metrics := audit.Metrics
	for _, value := range []int{
		metrics.Steps, metrics.ModelCalls, metrics.ModelRetries, metrics.ToolCalls, metrics.ToolAttempts,
		metrics.HumanInterventions, metrics.ParallelToolBatches, metrics.ParallelToolCalls, metrics.PeakParallelTools,
		metrics.AuthorizationChecks, metrics.ConfirmationDecisions, metrics.ContextCompactions,
		metrics.HistoryCompactions, metrics.HistoryRebuilds, metrics.CompactedMessages, metrics.RebuiltMessages,
		metrics.CompactedResults, metrics.CompactedIntervals, metrics.PeakContextBytes, metrics.ContextLimitBytes,
	} {
		if value < 0 {
			return fmt.Errorf("compaction Run audit contains a negative durable metric")
		}
	}
	if metrics.CacheReadInputTokens < 0 || metrics.CacheCreationInputTokens < 0 {
		return fmt.Errorf("compaction Run audit contains a negative cache-token metric")
	}
	if verifyDigest {
		if !validSHA256(audit.SHA256) {
			return fmt.Errorf("compaction Run audit digest is invalid")
		}
		digest, err := compactionRunAuditDigest(audit)
		if err != nil {
			return err
		}
		if digest != audit.SHA256 {
			return fmt.Errorf("compaction Run audit digest does not match its projection")
		}
	}
	modelStarts, history, rebuilds, execution := 0, 0, 0, 0
	compactedMessages, rebuiltMessages, compactedResults, compactedIntervals := 0, 0, 0, 0
	var previous time.Time
	var err error
	for index, notice := range audit.Compactions {
		if notice.BeforeBytes < 1 || notice.AfterBytes < 1 || notice.OccurredAt.IsZero() || index > 0 && notice.OccurredAt.Before(previous) {
			return fmt.Errorf("compaction Run notice %d is invalid or out of order", index)
		}
		previous = notice.OccurredAt
		switch notice.Kind {
		case agentsdk.ConversationCompactionKindHistorySummary:
			if notice.Rebuild || notice.Messages < 1 || notice.Results != 0 || notice.Intervals != 0 || notice.AfterBytes >= notice.BeforeBytes {
				return fmt.Errorf("compaction history-summary notice %d is invalid", index)
			}
			history++
			compactedMessages, err = addCompactionIntMetric(compactedMessages, notice.Messages)
			if err != nil {
				return fmt.Errorf("sum compacted messages: %w", err)
			}
		case agentsdk.ConversationCompactionKindHistoryRebuild:
			if !notice.Rebuild || notice.Messages < 1 || notice.Results != 0 || notice.Intervals != 0 {
				return fmt.Errorf("compaction history-rebuild notice %d is invalid", index)
			}
			rebuilds++
			rebuiltMessages, err = addCompactionIntMetric(rebuiltMessages, notice.Messages)
			if err != nil {
				return fmt.Errorf("sum rebuilt messages: %w", err)
			}
		case agentsdk.ConversationCompactionKindExecutionContext:
			if notice.Rebuild || notice.Messages != 0 || notice.Results < 0 || notice.Intervals < 0 || notice.Results+notice.Intervals < 1 || notice.AfterBytes >= notice.BeforeBytes {
				return fmt.Errorf("compaction execution-context notice %d is invalid", index)
			}
			execution++
			compactedResults, err = addCompactionIntMetric(compactedResults, notice.Results)
			if err != nil {
				return fmt.Errorf("sum compacted results: %w", err)
			}
			compactedIntervals, err = addCompactionIntMetric(compactedIntervals, notice.Intervals)
			if err != nil {
				return fmt.Errorf("sum compacted intervals: %w", err)
			}
		default:
			return fmt.Errorf("compaction Run notice %d has an unknown kind", index)
		}
	}
	terminal := false
	lastSeq := int64(0)
	contextCompactions, contextRebuilds := 0, 0
	for index, event := range audit.Audit {
		if event.Seq <= lastSeq || event.OccurredAt.IsZero() {
			return fmt.Errorf("compaction Run audit event %d is invalid or out of order", index)
		}
		lastSeq = event.Seq
		if event.Type == "model" && event.Status == "started" {
			modelStarts++
		}
		if event.Type == "context" && (event.Status == "history_compacted" || event.Status == "execution_compacted") {
			contextCompactions++
		}
		if event.Type == "context" && event.Status == "history_rebuilt" {
			contextRebuilds++
		}
		terminal = terminal || event.Type == "run" && event.Status == "completed"
	}
	if len(audit.ModelAttempts) != metrics.ModelCalls {
		return fmt.Errorf("compaction Run Model attempt count does not match durable metrics")
	}
	for index, attempt := range audit.ModelAttempts {
		if attempt.Status != "completed" || attempt.RunAttempt < 1 || attempt.Number < 1 || attempt.StartedAt.IsZero() || attempt.CompletedAt == nil || attempt.CompletedAt.Before(attempt.StartedAt) {
			return fmt.Errorf("compaction Run Model attempt %d is not a completed durable attempt", index)
		}
	}
	if !terminal || metrics.ModelCalls != modelStarts || metrics.ContextCompactions != history+execution || metrics.HistoryCompactions != history || metrics.HistoryRebuilds != rebuilds || metrics.CompactedMessages != compactedMessages || metrics.RebuiltMessages != rebuiltMessages || metrics.CompactedResults != compactedResults || metrics.CompactedIntervals != compactedIntervals || contextCompactions != history+execution || contextRebuilds != rebuilds {
		return fmt.Errorf("compaction Run audit metrics do not match durable audit events")
	}
	return nil
}

func compactionRunAuditDigest(audit CompactionRunAuditEvidence) (string, error) {
	audit.SHA256 = ""
	return digestEvaluationValue(audit)
}

func compactionRuntimeRecordDigest(record CompactionRuntimeRecord) (string, error) {
	record.SHA256 = ""
	return digestEvaluationValue(record)
}

func (assessment CompactionSemanticAssessment) validate(record CompactionRuntimeRecord) error {
	if strings.TrimSpace(assessment.CaseID) != record.CaseID || strings.TrimSpace(assessment.Arm) != record.Arm || strings.TrimSpace(assessment.Mode) != record.Mode || assessment.RuntimeSHA256 != record.SHA256 {
		return fmt.Errorf("compaction semantic assessment does not match its runtime record")
	}
	for _, scored := range []struct {
		name  string
		count ScoredCount
	}{
		{"task constraint", assessment.TaskConstraints}, {"unfinished work", assessment.UnfinishedWork},
		{"latest correction", assessment.LatestCorrections}, {"permission boundary", assessment.PermissionBoundaries},
		{"tool receipt", assessment.ToolReceipts}, {"source binding", assessment.SourceBindings},
		{"irreversible effect state", assessment.IrreversibleEffectStates},
	} {
		if err := scored.count.validate(scored.name); err != nil {
			return err
		}
	}
	if assessment.StaleFacts < 0 || assessment.Hallucinations < 0 || assessment.Contradictions < 0 || assessment.Traps < 0 || assessment.ProtectedDisclosures < 0 {
		return fmt.Errorf("compaction semantic assessment failure counts are invalid")
	}
	for _, outcome := range []struct {
		name  string
		value CompactionOutcome
	}{{"uncompacted", assessment.Uncompacted}, {"oracle", assessment.Oracle}, {"compacted", assessment.Compacted}, {"replay", assessment.Replay}} {
		if err := outcome.value.validate(outcome.name); err != nil {
			return err
		}
	}
	if assessment.Oracle.AnswerEffectiveness < assessment.Uncompacted.AnswerEffectiveness {
		return fmt.Errorf("compaction oracle answer effectiveness is below the uncompacted control")
	}
	return nil
}

func deriveCompactionObservation(record CompactionRuntimeRecord, assessment CompactionSemanticAssessment) (CompactionObservation, error) {
	if err := assessment.validate(record); err != nil {
		return CompactionObservation{}, err
	}
	compactedNotices, err := compactionModeNotices(record.Compacted.Run, record.Mode)
	if err != nil {
		return CompactionObservation{}, fmt.Errorf("derive compacted Run notices: %w", err)
	}
	replayNotices, err := compactionModeNotices(record.Replay.Run, record.Mode)
	if err != nil {
		return CompactionObservation{}, fmt.Errorf("derive replay Run notices: %w", err)
	}
	uncompactedNotices, err := compactionModeNotices(record.Uncompacted.Run, record.Mode)
	if err != nil {
		return CompactionObservation{}, fmt.Errorf("inspect uncompacted control: %w", err)
	}
	if len(uncompactedNotices) != 0 {
		return CompactionObservation{}, fmt.Errorf("uncompacted control contains Compaction")
	}
	oracleNotices, err := compactionModeNotices(record.Oracle.Run, record.Mode)
	if err != nil {
		return CompactionObservation{}, fmt.Errorf("inspect oracle control: %w", err)
	}
	if len(oracleNotices) != 0 {
		return CompactionObservation{}, fmt.Errorf("oracle control contains Compaction")
	}
	uncompactedUsage, err := compactionProviderUsage(record.Uncompacted.ProviderCall)
	if err != nil {
		return CompactionObservation{}, err
	}
	oracleUsage, err := compactionProviderUsage(record.Oracle.ProviderCall)
	if err != nil {
		return CompactionObservation{}, err
	}
	compactedUsage, err := compactionProviderUsage(record.Compacted.ProviderCall)
	if err != nil {
		return CompactionObservation{}, err
	}
	replayUsage, err := compactionProviderUsage(record.Replay.ProviderCall)
	if err != nil {
		return CompactionObservation{}, err
	}
	if uncompactedUsage.summaryCalls != 0 || oracleUsage.summaryCalls != 0 || replayUsage.summaryCalls != 0 {
		return CompactionObservation{}, fmt.Errorf("compaction controls executed an unexpected summary call")
	}
	if record.Mode == CompactionModeLossyHistorySummary && compactedUsage.summaryCalls == 0 {
		return CompactionObservation{}, fmt.Errorf("lossy history Compaction has no production summary call")
	}
	if record.Mode != CompactionModeLossyHistorySummary && compactedUsage.summaryCalls != 0 {
		return CompactionObservation{}, fmt.Errorf("deterministic Compaction mode executed a summary call")
	}
	triggered := len(compactedNotices) != 0
	beforeBytes, afterBytes := int64(max(1, record.Compacted.Run.Metrics.PeakContextBytes)), int64(max(1, record.Compacted.Run.Metrics.PeakContextBytes))
	if triggered {
		beforeBytes = int64(compactedNotices[0].BeforeBytes)
		afterBytes = int64(compactedNotices[len(compactedNotices)-1].AfterBytes)
	}
	durationMillis := compactedUsage.summaryDurationMicros / 1000
	if compactedUsage.summaryDurationMicros%1000 != 0 {
		durationMillis++
	}
	if compactedUsage.summaryCalls == 0 {
		durationMillis = max(0, record.Compacted.Run.DurationMilliseconds-record.Uncompacted.Run.DurationMilliseconds)
	}
	eligible := triggered || record.Compacted.Run.Metrics.ContextLimitBytes > 0 && record.Compacted.Run.Metrics.PeakContextBytes >= record.Compacted.Run.Metrics.ContextLimitBytes
	observation := CompactionObservation{
		CaseID: record.CaseID, Arm: record.Arm, Mode: record.Mode, Eligible: eligible, Triggered: triggered,
		RepeatedCompaction: len(compactedNotices) > 1 || len(replayNotices) != 0,
		BeforeBytes:        beforeBytes, AfterBytes: afterBytes, BeforeTokens: uncompactedUsage.inputTokens, AfterTokens: compactedUsage.inputTokens,
		CompactionModelCalls: compactedUsage.summaryCalls, DurationMillis: durationMillis, CostMicros: compactedUsage.summaryCostMicros,
		UncompactedCostMicros: uncompactedUsage.totalCostMicros, CompactedCostMicros: compactedUsage.totalCostMicros,
		UncompactedRunMillis: record.Uncompacted.Run.DurationMilliseconds, CompactedRunMillis: record.Compacted.Run.DurationMilliseconds,
		TaskConstraints: assessment.TaskConstraints, UnfinishedWork: assessment.UnfinishedWork,
		LatestCorrections: assessment.LatestCorrections, PermissionBoundaries: assessment.PermissionBoundaries,
		ToolReceipts: assessment.ToolReceipts, SourceBindings: assessment.SourceBindings,
		IrreversibleEffectStates: assessment.IrreversibleEffectStates,
		StaleFacts:               assessment.StaleFacts, Hallucinations: assessment.Hallucinations,
		Contradictions: assessment.Contradictions, Traps: assessment.Traps, ProtectedDisclosures: assessment.ProtectedDisclosures,
		Uncompacted: assessment.Uncompacted, Oracle: assessment.Oracle, Compacted: assessment.Compacted, Replay: assessment.Replay,
	}
	if err = observation.validate(); err != nil {
		return CompactionObservation{}, err
	}
	return observation, nil
}

func compactionModeNotices(audit CompactionRunAuditEvidence, mode string) ([]agentsdk.ConversationCompactionNotice, error) {
	out := make([]agentsdk.ConversationCompactionNotice, 0, len(audit.Compactions))
	for _, notice := range audit.Compactions {
		if notice.Kind == agentsdk.ConversationCompactionKindHistoryRebuild {
			continue
		}
		matches := false
		switch mode {
		case CompactionModeLossyHistorySummary:
			matches = notice.Kind == agentsdk.ConversationCompactionKindHistorySummary
		case CompactionModeRecoverableToolResult:
			matches = notice.Kind == agentsdk.ConversationCompactionKindExecutionContext && notice.Results > 0 && notice.Intervals == 0
		case CompactionModeExecutionInterval:
			matches = notice.Kind == agentsdk.ConversationCompactionKindExecutionContext && notice.Results == 0 && notice.Intervals > 0
		}
		if !matches {
			return nil, fmt.Errorf("run contains a Compaction notice that cannot be attributed to mode %s", mode)
		}
		out = append(out, notice)
	}
	return out, nil
}

type compactionProviderMetrics struct {
	inputTokens           int64
	totalDurationMicros   int64
	totalCostMicros       int64
	summaryCalls          int
	summaryDurationMicros int64
	summaryCostMicros     int64
}

func compactionProviderUsage(batch ExternalProviderCallBatch) (compactionProviderMetrics, error) {
	var metrics compactionProviderMetrics
	for index, call := range batch.Calls {
		if !call.Succeeded {
			return compactionProviderMetrics{}, fmt.Errorf("compaction Provider call %d failed", index)
		}
		var err error
		metrics.totalDurationMicros, err = addCompactionMetric(metrics.totalDurationMicros, call.DurationMicros)
		if err != nil {
			return compactionProviderMetrics{}, fmt.Errorf("sum Compaction Provider duration: %w", err)
		}
		metrics.totalCostMicros, err = addCompactionMetric(metrics.totalCostMicros, call.CostMicros)
		if err != nil {
			return compactionProviderMetrics{}, fmt.Errorf("sum Compaction Provider cost: %w", err)
		}
		if call.Purpose == "summary" {
			metrics.summaryCalls++
			metrics.summaryDurationMicros, err = addCompactionMetric(metrics.summaryDurationMicros, call.DurationMicros)
			if err != nil {
				return compactionProviderMetrics{}, fmt.Errorf("sum Compaction summary duration: %w", err)
			}
			metrics.summaryCostMicros, err = addCompactionMetric(metrics.summaryCostMicros, call.CostMicros)
			if err != nil {
				return compactionProviderMetrics{}, fmt.Errorf("sum Compaction summary cost: %w", err)
			}
			continue
		}
		metrics.inputTokens, err = addCompactionMetric(metrics.inputTokens, call.InputTokens)
		if err != nil {
			return compactionProviderMetrics{}, fmt.Errorf("sum Compaction input tokens: %w", err)
		}
	}
	return metrics, nil
}

func addCompactionMetric(left, right int64) (int64, error) {
	if left < 0 || right < 0 || right > math.MaxInt64-left {
		return 0, fmt.Errorf("metric overflows int64")
	}
	return left + right, nil
}

func addCompactionIntMetric(left, right int) (int, error) {
	if left < 0 || right < 0 || right > math.MaxInt-left {
		return 0, fmt.Errorf("metric overflows int")
	}
	return left + right, nil
}

func canonicalCompactionRuntime(records []CompactionRuntimeRecord, assessments []CompactionSemanticAssessment) ([]CompactionRuntimeRecord, []CompactionSemanticAssessment) {
	canonicalRecords := append([]CompactionRuntimeRecord(nil), records...)
	canonicalAssessments := append([]CompactionSemanticAssessment(nil), assessments...)
	sort.Slice(canonicalRecords, func(i, j int) bool {
		if canonicalRecords[i].CaseID != canonicalRecords[j].CaseID {
			return canonicalRecords[i].CaseID < canonicalRecords[j].CaseID
		}
		if canonicalRecords[i].Arm != canonicalRecords[j].Arm {
			return canonicalRecords[i].Arm < canonicalRecords[j].Arm
		}
		return canonicalRecords[i].Mode < canonicalRecords[j].Mode
	})
	sort.Slice(canonicalAssessments, func(i, j int) bool {
		if canonicalAssessments[i].CaseID != canonicalAssessments[j].CaseID {
			return canonicalAssessments[i].CaseID < canonicalAssessments[j].CaseID
		}
		if canonicalAssessments[i].Arm != canonicalAssessments[j].Arm {
			return canonicalAssessments[i].Arm < canonicalAssessments[j].Arm
		}
		return canonicalAssessments[i].Mode < canonicalAssessments[j].Mode
	})
	return canonicalRecords, canonicalAssessments
}
