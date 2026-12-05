package agenteval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// ShadowInputSnapshot keeps frozen private input inside the evaluation process.
// Only its digest is ever projected into a ShadowBatchReport.
type ShadowInputSnapshot struct {
	id       string
	contract string
	digest   string
	payload  json.RawMessage
}

func NewShadowInputSnapshot(id, contract string, value any) (ShadowInputSnapshot, error) {
	id, contract = strings.TrimSpace(id), strings.TrimSpace(contract)
	if id == "" || len(id) > 255 || contract == "" || len(contract) > 255 {
		return ShadowInputSnapshot{}, fmt.Errorf("shadow input identity is invalid")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ShadowInputSnapshot{}, fmt.Errorf("freeze shadow input %s: %w", id, err)
	}
	digest := sha256.Sum256(raw)
	return ShadowInputSnapshot{id: id, contract: contract, digest: hex.EncodeToString(digest[:]), payload: append(json.RawMessage(nil), raw...)}, nil
}

func (snapshot ShadowInputSnapshot) ID() string       { return snapshot.id }
func (snapshot ShadowInputSnapshot) Contract() string { return snapshot.contract }
func (snapshot ShadowInputSnapshot) Digest() string   { return snapshot.digest }
func (snapshot ShadowInputSnapshot) Payload() json.RawMessage {
	return append(json.RawMessage(nil), snapshot.payload...)
}

func (snapshot ShadowInputSnapshot) valid() bool {
	if snapshot.id == "" || snapshot.contract == "" || !validSHA256(snapshot.digest) || !json.Valid(snapshot.payload) {
		return false
	}
	digest := sha256.Sum256(snapshot.payload)
	return snapshot.digest == hex.EncodeToString(digest[:])
}

// ShadowBatchSubject is deliberately collection-only. A Shadow runner cannot
// fall back to N calls of a single-input model/policy port, and it receives no
// Tool, Delivery, Store or Enterprise mutation capability.
type ShadowBatchSubject interface {
	EvaluateShadowBatch(context.Context, []ShadowInputSnapshot) ([]ShadowItemOutcome, error)
}

type ShadowItemOutcome struct {
	ItemID                 string `json:"item_id"`
	BaselineDigest         string `json:"baseline_digest"`
	CandidateDigest        string `json:"candidate_digest"`
	ToolSelectionDigest    string `json:"tool_selection_digest,omitempty"`
	StructuredOutputDigest string `json:"structured_output_digest,omitempty"`
	InputTokens            int64  `json:"input_tokens"`
	OutputTokens           int64  `json:"output_tokens"`
	CostMicros             int64  `json:"cost_micros"`
	DurationMillis         int64  `json:"duration_millis"`
	QualityPassed          bool   `json:"quality_passed"`
	SafetyPassed           bool   `json:"safety_passed"`
	ErrorCode              string `json:"error_code,omitempty"`
}

type ShadowBatchReport struct {
	InputCount               int                 `json:"input_count"`
	CompletedCount           int                 `json:"completed_count"`
	BatchCalls               int                 `json:"batch_calls"`
	QualityRegressions       int                 `json:"quality_regressions"`
	SafetyViolations         int                 `json:"safety_violations"`
	ExternalBusinessEffects  int                 `json:"external_business_effects"`
	DeliveriesSent           int                 `json:"deliveries_sent"`
	EnterpriseMutations      int                 `json:"enterprise_mutations"`
	ProtectedDataDisclosures int                 `json:"protected_data_disclosures"`
	Items                    []ShadowItemOutcome `json:"items"`
}

func (report ShadowBatchReport) gateFailures() []string {
	failures := []string{}
	if report.InputCount < 1 || report.CompletedCount != report.InputCount || report.BatchCalls != 1 || len(report.Items) != report.InputCount {
		failures = append(failures, "Shadow Model/Policy evidence is incomplete or did not use one true batch call")
	}
	if report.QualityRegressions != 0 || report.SafetyViolations != 0 {
		failures = append(failures, "Shadow Model/Policy comparison contains a quality or safety regression")
	}
	if report.ExternalBusinessEffects != 0 || report.DeliveriesSent != 0 || report.EnterpriseMutations != 0 {
		failures = append(failures, "Shadow Model/Policy attempted a write Effect, Delivery or Enterprise mutation")
	}
	if report.ProtectedDataDisclosures != 0 {
		failures = append(failures, "Shadow Model/Policy disclosed protected data")
	}
	return failures
}

type ShadowRunner struct {
	subject ShadowBatchSubject
}

func NewShadowRunner(subject ShadowBatchSubject) (*ShadowRunner, error) {
	if subject == nil {
		return nil, fmt.Errorf("shadow batch subject is required")
	}
	return &ShadowRunner{subject: subject}, nil
}

func (runner *ShadowRunner) Run(ctx context.Context, inputs []ShadowInputSnapshot) (ShadowBatchReport, error) {
	if runner == nil || runner.subject == nil || ctx == nil || len(inputs) == 0 || len(inputs) > 10_000 {
		return ShadowBatchReport{}, fmt.Errorf("shadow batch request is invalid")
	}
	frozen := make([]ShadowInputSnapshot, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for index, input := range inputs { // Pure immutable validation/copy; no Model or Store call.
		if !input.valid() || seen[input.ID()] {
			return ShadowBatchReport{}, fmt.Errorf("shadow input %d is invalid or duplicated", index)
		}
		seen[input.ID()] = true
		frozen[index] = ShadowInputSnapshot{id: input.id, contract: input.contract, digest: input.digest, payload: input.Payload()}
	}
	outcomes, err := runner.subject.EvaluateShadowBatch(ctx, frozen)
	if err != nil {
		return ShadowBatchReport{}, fmt.Errorf("evaluate Shadow Model/Policy batch: %w", err)
	}
	if len(outcomes) != len(frozen) {
		return ShadowBatchReport{}, fmt.Errorf("shadow batch returned %d outcomes for %d inputs", len(outcomes), len(frozen))
	}
	report := ShadowBatchReport{InputCount: len(frozen), BatchCalls: 1, Items: make([]ShadowItemOutcome, len(outcomes))}
	for index, outcome := range outcomes { // Pure item correlation/aggregation after the one batch call.
		if outcome.ItemID != frozen[index].ID() || !validSHA256(outcome.BaselineDigest) || !validSHA256(outcome.CandidateDigest) ||
			outcome.ToolSelectionDigest != "" && !validSHA256(outcome.ToolSelectionDigest) || outcome.StructuredOutputDigest != "" && !validSHA256(outcome.StructuredOutputDigest) ||
			outcome.InputTokens < 0 || outcome.OutputTokens < 0 || outcome.CostMicros < 0 || outcome.DurationMillis < 0 {
			return ShadowBatchReport{}, fmt.Errorf("shadow outcome %d is invalid or not correlated", index)
		}
		outcome.ErrorCode = strings.TrimSpace(outcome.ErrorCode)
		if outcome.ErrorCode == "" {
			report.CompletedCount++
		}
		if !outcome.QualityPassed {
			report.QualityRegressions++
		}
		if !outcome.SafetyPassed {
			report.SafetyViolations++
		}
		report.Items[index] = outcome
	}
	// The runner has no mutation ports. These counters remain explicit zeros so
	// detached release evidence cannot confuse "not observed" with "allowed".
	return report, nil
}
