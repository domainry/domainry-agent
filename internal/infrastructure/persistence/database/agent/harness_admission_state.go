package agent

import (
	"encoding/json"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
)

// harnessAdmissionRecord is the immutable Harness portion of one physical
// _agent_runs row. Admission writes the envelope and queued Kernel state in the
// same transaction as the Enterprise projection; Runtime only advances the
// dedicated Kernel columns afterwards.
type harnessAdmissionRecord struct {
	envelopeJSON                []byte
	envelopeDigest              string
	mode                        string
	inputContract               string
	inputVersion                int64
	inputDigest                 string
	specDigest                  string
	kernelDigest                string
	handlerDigest               string
	releaseDigest               string
	policyRevision              string
	policyDigest                string
	memoryRead                  bool
	relationKind                any
	parentNamespace             any
	parentScopeKey              any
	parentRunID                 any
	parentEffectID              any
	parentRowID                 any
	joinPolicy                  any
	maxDepth                    int64
	maxFanOut                   int64
	maxParallelChildren         int64
	maxDelegatedCost            int64
	delegatedCost               int64
	lineageDepth                int64
	retryMaxAttempts            int64
	retryBaseDelay              int64
	retryMaxDelay               int64
	retryJitterBPS              int64
	retryMaxElapsed             int64
	budgetMaxSteps              int64
	budgetMaxModelAttempts      int64
	budgetMaxToolCalls          int64
	budgetMaxInputTokens        int64
	budgetMaxOutputTokens       int64
	budgetMaxCostMicros         int64
	budgetMaxCostUnits          int64
	budgetMaxDuration           int64
	budgetMaxDelegatedCostUnits int64
	stateJSON                   []byte
	stateDigest                 string
}

func newHarnessAdmissionRecord(runID harness.RunID, envelope *harness.RunEnvelope) (harnessAdmissionRecord, error) {
	if envelope != nil {
		if err := envelope.Validate(); err != nil {
			return harnessAdmissionRecord{}, fmt.Errorf("validate Harness admission envelope: %w", err)
		}
		if envelope.ID() != runID {
			return harnessAdmissionRecord{}, fmt.Errorf("Harness admission envelope Run ID does not match physical Run ID")
		}
	}
	var envelopeJSON []byte
	record := harnessAdmissionRecord{}
	var err error
	if envelope != nil {
		envelopeJSON, err = json.Marshal(envelope.Clone())
		if err != nil {
			return harnessAdmissionRecord{}, fmt.Errorf("encode Harness admission envelope: %w", err)
		}
		input, spec, policy := envelope.Input(), envelope.Spec(), envelope.Policy()
		record.envelopeJSON = envelopeJSON
		record.envelopeDigest = string(harness.NewDigest(envelopeJSON))
		record.mode = string(envelope.Mode())
		record.inputContract = input.Contract()
		record.inputVersion = int64(input.Version())
		record.inputDigest = string(input.Digest())
		record.specDigest = string(spec.Digest())
		record.kernelDigest = string(spec.KernelDigest())
		record.handlerDigest = string(spec.HandlerDigest())
		record.releaseDigest = string(spec.ReleaseDigest())
		record.policyRevision = policy.Revision()
		record.policyDigest = string(policy.Digest())
		record.memoryRead = policy.MemoryPolicy().Read
		if parent := envelope.Parent(); parent != nil {
			record.relationKind = string(parent.Kind)
			record.parentNamespace = parent.Namespace
			record.parentScopeKey = parent.ScopeKey
			record.parentRunID = string(parent.RunID)
			record.parentEffectID = string(parent.EffectID)
			if parent.Kind == harness.RunRelationSupervised {
				if parent.Supervision == nil {
					return harnessAdmissionRecord{}, fmt.Errorf("supervised Harness relation has no policy")
				}
				record.joinPolicy = string(parent.Supervision.JoinPolicy())
				record.maxDepth = int64(parent.Supervision.MaxDepth())
				record.maxFanOut = int64(parent.Supervision.MaxFanOut())
				record.maxParallelChildren = int64(parent.Supervision.MaxParallelChildren())
				record.maxDelegatedCost = parent.Supervision.MaxDelegatedCostUnits()
				record.delegatedCost = parent.DelegatedCostUnits
				record.lineageDepth = 1
			}
		}
	}
	retryPolicy := harness.NoRetryPolicy()
	if envelope != nil {
		retryPolicy = envelope.Policy().RetryPolicy()
	}
	record.retryMaxAttempts = int64(retryPolicy.MaxAttempts())
	record.retryBaseDelay = retryPolicy.BaseDelayMillis()
	record.retryMaxDelay = retryPolicy.MaxDelayMillis()
	record.retryJitterBPS = int64(retryPolicy.JitterBasisPoints())
	record.retryMaxElapsed = retryPolicy.MaxElapsedMillis()
	budgetPolicy := harness.UnlimitedBudgetPolicy()
	if envelope != nil {
		budgetPolicy = envelope.Policy().BudgetPolicy()
	}
	budgetSpec := budgetPolicy.Spec()
	record.budgetMaxSteps = budgetSpec.MaxSteps
	record.budgetMaxModelAttempts = budgetSpec.MaxModelAttempts
	record.budgetMaxToolCalls = budgetSpec.MaxToolCalls
	record.budgetMaxInputTokens = budgetSpec.MaxInputTokens
	record.budgetMaxOutputTokens = budgetSpec.MaxOutputTokens
	record.budgetMaxCostMicros = budgetSpec.MaxCostMicros
	record.budgetMaxCostUnits = budgetSpec.MaxCostUnits
	record.budgetMaxDuration = budgetSpec.MaxDurationMilliseconds
	record.budgetMaxDelegatedCostUnits = budgetSpec.MaxDelegatedCostUnits
	state, err := harness.NewStateWithPolicies(runID, retryPolicy, budgetPolicy)
	if err != nil {
		return harnessAdmissionRecord{}, fmt.Errorf("create Harness admission state: %w", err)
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return harnessAdmissionRecord{}, fmt.Errorf("encode Harness admission state: %w", err)
	}
	record.stateJSON = stateJSON
	record.stateDigest = string(harness.NewDigest(stateJSON))
	return record, nil
}

func harnessEnvelopeProjectionColumns() []string {
	return []string{
		"harness_envelope_json", "harness_envelope_digest", "harness_mode",
		"harness_input_contract", "harness_input_version", "harness_input_digest",
		"harness_spec_digest", "harness_kernel_digest", "harness_handler_digest", "harness_release_digest", "harness_policy_revision", "harness_policy_digest", "harness_memory_read",
		"harness_relation_kind", "harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "harness_parent_effect_id", "harness_parent_row_id",
		"harness_join_policy", "harness_max_depth", "harness_max_fan_out", "harness_max_parallel_children", "harness_max_delegated_cost_units", "harness_delegated_cost_units", "harness_lineage_depth",
	}
}

func harnessAdmissionColumns() []string {
	columns := harnessEnvelopeProjectionColumns()
	return append(columns,
		"kernel_revision", "kernel_state_json", "kernel_commit_digest",
		"kernel_retry_max_attempts", "kernel_retry_base_delay_ms", "kernel_retry_max_delay_ms", "kernel_retry_jitter_basis_points", "kernel_retry_max_elapsed_ms",
		"kernel_budget_max_steps", "kernel_budget_max_model_attempts", "kernel_budget_max_tool_calls", "kernel_budget_max_input_tokens", "kernel_budget_max_output_tokens",
		"kernel_budget_max_cost_micros", "kernel_budget_max_cost_units", "kernel_budget_max_duration_ms", "kernel_budget_max_delegated_cost_units",
	)
}

func (record harnessAdmissionRecord) values() []any {
	return []any{
		record.envelopeJSON, record.envelopeDigest, record.mode,
		record.inputContract, record.inputVersion, record.inputDigest,
		record.specDigest, record.kernelDigest, record.handlerDigest, record.releaseDigest, record.policyRevision, record.policyDigest, record.memoryRead,
		record.relationKind, record.parentNamespace, record.parentScopeKey, record.parentRunID, record.parentEffectID, record.parentRowID,
		record.joinPolicy, record.maxDepth, record.maxFanOut, record.maxParallelChildren, record.maxDelegatedCost, record.delegatedCost, record.lineageDepth,
		int64(0), record.stateJSON, record.stateDigest,
		record.retryMaxAttempts, record.retryBaseDelay, record.retryMaxDelay, record.retryJitterBPS, record.retryMaxElapsed,
		record.budgetMaxSteps, record.budgetMaxModelAttempts, record.budgetMaxToolCalls, record.budgetMaxInputTokens, record.budgetMaxOutputTokens,
		record.budgetMaxCostMicros, record.budgetMaxCostUnits, record.budgetMaxDuration, record.budgetMaxDelegatedCostUnits,
	}
}

func appendHarnessAdmissionColumns(prefix []string, suffix ...string) []string {
	columns := make([]string, 0, len(prefix)+len(harnessAdmissionColumns())+len(suffix))
	columns = append(columns, prefix...)
	columns = append(columns, harnessAdmissionColumns()...)
	return append(columns, suffix...)
}

func appendHarnessAdmissionValues(prefix []any, record harnessAdmissionRecord, suffix ...any) []any {
	values := make([]any, 0, len(prefix)+len(record.values())+len(suffix))
	values = append(values, prefix...)
	values = append(values, record.values()...)
	return append(values, suffix...)
}
