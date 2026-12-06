package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/definition"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrRunCompileInvalid = errors.New("task Run compilation invalid")

// RunCompileRequest contains the Enterprise-owned Task command plus the Model
// selected by Assembly. The compiler owns all Task-specific projection into
// the small, generic Harness envelope.
type RunCompileRequest struct {
	Task          agentsdk.TaskRequest
	Model         harness.SnapshotRef
	HandlerDigest harness.Digest
	ReleaseDigest harness.Digest
	Parent        *harness.RunReference
}

// RunCompiler is a stateless Enterprise adapter. It performs no I/O and does
// not retain the caller's mutable maps or slices.
type RunCompiler struct{}

func NewRunCompiler() *RunCompiler { return &RunCompiler{} }

type runInputV1 struct {
	TaskRunID       string         `json:"task_run_id"`
	TenantID        string         `json:"tenant_id"`
	ProcessID       string         `json:"process_id,omitempty"`
	NodeInstanceID  string         `json:"node_instance_id,omitempty"`
	IdempotencyKey  string         `json:"idempotency_key"`
	TaskInputDigest harness.Digest `json:"task_input_digest"`
}

type taskInputContentV1 struct {
	Input       map[string]any          `json:"input,omitempty"`
	Attachments []taskAttachmentInputV1 `json:"attachments,omitempty"`
}

type taskAttachmentInputV1 struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Bytes       int64  `json:"bytes"`
	SHA256      string `json:"sha256"`
	Detail      string `json:"detail,omitempty"`
}

type taskToolCatalogV1 struct {
	AllowedTools []string `json:"allowed_tools"`
}

type runPolicyV1 struct {
	Identity        agentsdk.ExecutionIdentity     `json:"identity"`
	AllowedObjects  []string                       `json:"allowed_objects,omitempty"`
	AllowedActions  []string                       `json:"allowed_actions,omitempty"`
	AllowedOutcomes []string                       `json:"allowed_outcomes,omitempty"`
	AllowedTools    []string                       `json:"allowed_tools,omitempty"`
	Memory          agentsdk.AgentMemoryPreference `json:"memory,omitzero"`
	MaxAttempts     int                            `json:"max_attempts"`
	DeadlineMillis  int64                          `json:"deadline_ms,omitempty"`
}

func (compiler *RunCompiler) Compile(request RunCompileRequest) (harness.RunEnvelope, error) {
	if compiler == nil || !request.Model.Valid() || !request.ReleaseDigest.Valid() {
		return harness.RunEnvelope{}, ErrRunCompileInvalid
	}
	command := request.Task
	if err := definition.ValidateTaskRequest(command); err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: validate Task command: %w", ErrRunCompileInvalid, err)
	}

	contentRaw, err := json.Marshal(taskInputContentV1{Input: command.Input, Attachments: taskAttachmentInputs(command.Attachments)})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: encode Task input identity: %w", ErrRunCompileInvalid, err)
	}
	input, err := harness.FreezeInputSnapshot("enterprise.task.run-input", 1, runInputV1{
		TaskRunID: strings.TrimSpace(command.TaskRunID), TenantID: strings.TrimSpace(command.TenantID),
		ProcessID: strings.TrimSpace(command.ProcessID), NodeInstanceID: strings.TrimSpace(command.NodeInstanceID),
		IdempotencyKey: strings.TrimSpace(command.IdempotencyKey), TaskInputDigest: harness.NewDigest(contentRaw),
	})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Task input: %w", ErrRunCompileInvalid, err)
	}

	agent, err := FreezeSnapshotReference(command.Task.AgentKey, command.Task.Version, command.Task)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Task Agent: %w", ErrRunCompileInvalid, err)
	}
	allowedTools := canonicalStrings(command.AllowedTools)
	tools, err := FreezeSnapshotReference("task-tools", "1", taskToolCatalogV1{AllowedTools: allowedTools})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Task Tool catalog: %w", ErrRunCompileInvalid, err)
	}
	specMemoryPolicy, runMemoryPolicy, err := compileTaskMemoryPolicies(command.Task.Memory, command.MemoryPreference)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: compile Task Memory policy: %w", ErrRunCompileInvalid, err)
	}
	spec, err := harness.NewHarnessSpecSnapshotForRelease(agent, request.Model, tools, specMemoryPolicy, request.HandlerDigest, request.ReleaseDigest)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Harness spec: %w", ErrRunCompileInvalid, err)
	}

	policyValue := runPolicyV1{
		Identity: command.Identity, AllowedObjects: canonicalStrings(command.AllowedObjects), AllowedActions: canonicalStrings(command.AllowedActions),
		AllowedOutcomes: canonicalStrings(command.AllowedOutcomes), AllowedTools: allowedTools, Memory: command.MemoryPreference, MaxAttempts: max(1, command.MaxAttempts),
	}
	if !command.Deadline.IsZero() {
		policyValue.DeadlineMillis = command.Deadline.UTC().UnixMilli()
	}
	retryPolicy := harness.NoRetryPolicy()
	if policyValue.MaxAttempts > 1 {
		maxElapsed := int64(24 * 60 * 60 * 1000)
		retryPolicy, err = harness.NewRetryPolicy(harness.RetryPolicySpec{
			MaxAttempts: uint32(policyValue.MaxAttempts), BaseDelayMillis: 2_000, MaxDelayMillis: 1_024_000,
			JitterBasisPoints: 2_000, MaxElapsedMillis: min(maxElapsed, int64(30*24*60*60*1000)),
		})
		if err != nil {
			return harness.RunEnvelope{}, fmt.Errorf("%w: compile Task retry policy: %w", ErrRunCompileInvalid, err)
		}
	}
	policyRaw, err := json.Marshal(policyValue)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: encode Task policy identity: %w", ErrRunCompileInvalid, err)
	}
	limits := command.Task.ExecutionLimits
	budgetSpec := harness.UnlimitedBudgetPolicy().Spec()
	budgetSpec.MaxSteps = int64(limits.MaxSteps)
	budgetSpec.MaxModelAttempts = int64(policyValue.MaxAttempts)
	budgetSpec.MaxToolCalls = int64(limits.MaxToolCalls)
	budgetSpec.MaxCostUnits = int64(execution.TaskCostBudgetUnits(limits.CostBudget))
	budgetSpec.MaxDurationMilliseconds = int64(limits.TimeoutSeconds) * 1000
	budgetPolicy, err := harness.NewBudgetPolicy(budgetSpec)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: compile Task budget policy: %w", ErrRunCompileInvalid, err)
	}
	policy, err := harness.NewRunPolicySnapshotWithPolicies(string(harness.NewDigest(policyRaw)), policyValue, retryPolicy, budgetPolicy, runMemoryPolicy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Task policy: %w", ErrRunCompileInvalid, err)
	}

	envelope, err := harness.NewRunEnvelope(harness.RunID(strings.TrimSpace(command.TaskRunID)), harness.RunModeTask, input, spec, policy, request.Parent)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: assemble Task Run envelope: %w", ErrRunCompileInvalid, err)
	}
	return envelope, nil
}

func compileTaskMemoryPolicies(policy agentsdk.AgentMemoryPolicy, preference agentsdk.AgentMemoryPreference) (harness.MemoryPolicy, harness.MemoryPolicy, error) {
	providerKeys := append([]string(nil), policy.ProviderKeys...)
	if policy.ReferenceSaved {
		providerKeys = append(providerKeys, agentsdk.AgentMemoryProviderPersonal)
	}
	if policy.ReferenceHistory {
		providerKeys = append(providerKeys, agentsdk.AgentMemoryProviderHistory)
	}
	read := policy.Enabled && len(providerKeys) != 0
	write := policy.Enabled && policy.CandidateMode != "" && policy.CandidateMode != agentsdk.AgentMemoryCandidateDisabled
	retrieval := ""
	if read {
		retrieval = agentsdk.EffectiveAgentMemoryRetrievalMode(policy, agentsdk.AgentMemoryPreference{})
	}
	upper, err := harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: policy.Enabled && (read || write), Read: read, Write: write, ProviderKeys: providerKeys,
		RetrievalMode: retrieval, MaxItems: policy.MaxItems, MaxBytes: policy.MaxBytes,
	})
	if err != nil {
		return harness.MemoryPolicy{}, harness.MemoryPolicy{}, err
	}
	if !upper.Enabled || preference.Mode == agentsdk.AgentMemoryPreferenceDisabled {
		return upper, harness.DisabledMemoryPolicy(), nil
	}
	runRead, runWrite := upper.Read, upper.Write
	switch preference.Mode {
	case "", agentsdk.AgentMemoryPreferenceInherit:
	case agentsdk.AgentMemoryPreferenceReferenceOnly:
		runWrite = false
	case agentsdk.AgentMemoryPreferenceReferenceAndCreate:
	default:
		return harness.MemoryPolicy{}, harness.MemoryPolicy{}, harness.ErrMemoryPolicyInvalid
	}
	runRetrieval := ""
	if runRead {
		runRetrieval = agentsdk.EffectiveAgentMemoryRetrievalMode(policy, preference)
	}
	run, err := harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: runRead || runWrite, Read: runRead, Write: runWrite, ProviderKeys: providerKeys,
		RetrievalMode: runRetrieval, RequiredPartition: valueWhen(preference.ProjectOnly, agentsdk.ConversationMemoryScopeProject), MaxItems: policy.MaxItems, MaxBytes: policy.MaxBytes,
	})
	if err != nil || !run.Narrows(upper) {
		return harness.MemoryPolicy{}, harness.MemoryPolicy{}, harness.ErrMemoryPolicyInvalid
	}
	return upper, run, nil
}

func valueWhen(condition bool, value string) string {
	if condition {
		return value
	}
	return ""
}

// FreezeSnapshotReference creates one immutable, content-addressed reference
// for an Enterprise Task dependency. Provider adapters use it to describe the
// non-secret Model or route configuration selected for a Run.
func FreezeSnapshotReference(key, version string, value any) (harness.SnapshotRef, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return harness.SnapshotRef{}, err
	}
	reference := harness.SnapshotRef{Key: strings.TrimSpace(key), Version: strings.TrimSpace(version), Digest: harness.NewDigest(raw)}
	if !reference.Valid() {
		return harness.SnapshotRef{}, harness.ErrSnapshotInvalid
	}
	return reference, nil
}

func taskAttachmentInputs(values []agentsdk.TaskAttachment) []taskAttachmentInputV1 {
	out := make([]taskAttachmentInputV1, len(values))
	for index, value := range values {
		out[index] = taskAttachmentInputV1{ID: value.ID, Filename: value.Filename, ContentType: value.ContentType, Bytes: value.Bytes, SHA256: value.SHA256, Detail: value.Detail}
	}
	return out
}

func canonicalStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
