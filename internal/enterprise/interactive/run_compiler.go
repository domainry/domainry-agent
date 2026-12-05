package interactive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrRunCompileInvalid = errors.New("interactive Run compilation invalid")

type AdmissionRepository interface {
	agentpersistence.AgentInteractiveRunRepository
	CreateInteractiveHarnessRun(context.Context, agentmodel.AgentInteractiveRun, harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error)
}

type ModelSnapshotProvider interface {
	InteractiveModelSnapshot(context.Context) (harness.SnapshotRef, error)
}

type RunCompileRequest struct {
	RunID          harness.RunID
	SessionID      string
	IdempotencyKey string
	Message        string
	Authorization  modulehost.InteractiveAuthorization
	Model          harness.SnapshotRef
	HandlerDigest  harness.Digest
	ReleaseDigest  harness.Digest
}

type RunCompiler struct{}

func NewRunCompiler() *RunCompiler { return &RunCompiler{} }

type runInputV1 struct {
	SessionID      string                    `json:"session_id"`
	IdempotencyKey string                    `json:"idempotency_key"`
	Message        string                    `json:"message"`
	Context        agentsdk.GlobalContext    `json:"context"`
	Candidates     []agentsdk.RouteCandidate `json:"candidates,omitempty"`
	ReadableFields []string                  `json:"readable_fields,omitempty"`
}

type toolCatalogV1 struct {
	AllowedTools []string `json:"allowed_tools"`
}

type runPolicyV1 struct {
	AuthorizationRevision string                        `json:"authorization_revision"`
	AuthorizedActionKey   string                        `json:"authorized_action_key"`
	OutputSchema          map[string]any                `json:"output_schema,omitempty"`
	ExecutionLimits       agentsdk.AgentExecutionLimits `json:"execution_limits"`
}

func (compiler *RunCompiler) Compile(request RunCompileRequest) (harness.RunEnvelope, error) {
	authorization := request.Authorization
	if compiler == nil || !request.Model.Valid() || !request.ReleaseDigest.Valid() || strings.TrimSpace(string(request.RunID)) == "" || strings.TrimSpace(request.SessionID) == "" || strings.TrimSpace(request.IdempotencyKey) == "" || strings.TrimSpace(request.Message) == "" || !authorization.Principal.Known || strings.TrimSpace(authorization.Principal.AuthorizationRevision) == "" || strings.TrimSpace(authorization.Principal.AuthorizedActionKey) == "" || strings.TrimSpace(authorization.Context.ContextRevision) == "" || strings.TrimSpace(authorization.Agent.Key) == "" {
		return harness.RunEnvelope{}, ErrRunCompileInvalid
	}
	input, err := harness.FreezeInputSnapshot("enterprise.interactive.run-input", 1, runInputV1{
		SessionID: strings.TrimSpace(request.SessionID), IdempotencyKey: strings.TrimSpace(request.IdempotencyKey), Message: strings.TrimSpace(request.Message),
		Context: authorization.Context, Candidates: append([]agentsdk.RouteCandidate(nil), authorization.Candidates...), ReadableFields: canonicalStrings(authorization.ReadableFields),
	})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Interactive input: %w", ErrRunCompileInvalid, err)
	}
	agentVersion := strings.TrimSpace(authorization.Agent.Version)
	if agentVersion == "" {
		agentVersion = strings.TrimSpace(authorization.Context.ContextRevision)
	}
	agent, err := freezeReference(authorization.Agent.Key, agentVersion, authorization.Agent)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Interactive Agent: %w", ErrRunCompileInvalid, err)
	}
	tools, err := freezeReference("interactive-tools", "1", toolCatalogV1{AllowedTools: canonicalStrings(authorization.AllowedTools)})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Interactive Tool catalog: %w", ErrRunCompileInvalid, err)
	}
	spec, err := harness.NewHarnessSpecSnapshotForRelease(agent, request.Model, tools, harness.DisabledMemoryPolicy(), request.HandlerDigest, request.ReleaseDigest)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Harness spec: %w", ErrRunCompileInvalid, err)
	}
	policyValue := runPolicyV1{
		AuthorizationRevision: strings.TrimSpace(authorization.Principal.AuthorizationRevision),
		AuthorizedActionKey:   strings.TrimSpace(authorization.Principal.AuthorizedActionKey),
		OutputSchema:          cloneMap(authorization.Agent.InteractiveOutputSchema), ExecutionLimits: authorization.Agent.ExecutionLimits,
	}
	policyRaw, err := json.Marshal(policyValue)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: encode Interactive policy identity: %w", ErrRunCompileInvalid, err)
	}
	limits := authorization.Agent.ExecutionLimits
	budgetSpec := harness.UnlimitedBudgetPolicy().Spec()
	budgetSpec.MaxSteps = int64(limits.MaxSteps)
	budgetSpec.MaxModelAttempts = int64(limits.MaxSteps)
	budgetSpec.MaxToolCalls = int64(limits.MaxToolCalls)
	budgetSpec.MaxCostUnits = int64(execution.TaskCostBudgetUnits(limits.CostBudget))
	budgetSpec.MaxDurationMilliseconds = int64(limits.TimeoutSeconds) * 1000
	budgetPolicy, err := harness.NewBudgetPolicy(budgetSpec)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: compile Interactive budget policy: %w", ErrRunCompileInvalid, err)
	}
	policy, err := harness.NewRunPolicySnapshotWithPolicies(string(harness.NewDigest(policyRaw)), policyValue, harness.NoRetryPolicy(), budgetPolicy, harness.DisabledMemoryPolicy())
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Interactive policy: %w", ErrRunCompileInvalid, err)
	}
	envelope, err := harness.NewRunEnvelope(request.RunID, harness.RunModeInteractive, input, spec, policy, nil)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: assemble Interactive Run envelope: %w", ErrRunCompileInvalid, err)
	}
	return envelope, nil
}

func freezeReference(key, version string, value any) (harness.SnapshotRef, error) {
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

func canonicalStrings(values []string) []string {
	out := append([]string(nil), values...)
	for index := range out {
		out[index] = strings.TrimSpace(out[index])
	}
	sort.Strings(out)
	return out
}

func cloneMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}
