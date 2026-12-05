package interactive

import (
	"encoding/json"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

// RunExecutionSpec is the typed, immutable execution input reconstructed by a
// worker after process restart. It is decoded from the admitted Harness
// envelope, never rebuilt from an HTTP request kept in memory.
type RunExecutionSpec struct {
	SessionID             string
	IdempotencyKey        string
	Message               string
	Context               agentsdk.GlobalContext
	Candidates            []agentsdk.RouteCandidate
	ReadableFields        []string
	AuthorizationRevision string
	AuthorizedActionKey   string
	OutputSchema          map[string]any
	ExecutionLimits       agentsdk.AgentExecutionLimits
	Model                 harness.SnapshotRef
}

func DecodeRunEnvelope(envelope harness.RunEnvelope) (RunExecutionSpec, error) {
	if envelope.Validate() != nil || envelope.Mode() != harness.RunModeInteractive || envelope.Input().Contract() != "enterprise.interactive.run-input" || envelope.Input().Version() != 1 {
		return RunExecutionSpec{}, fmt.Errorf("%w: Interactive Run envelope contract is invalid", ErrRunCompileInvalid)
	}
	var input runInputV1
	if err := json.Unmarshal(envelope.Input().Payload(), &input); err != nil {
		return RunExecutionSpec{}, fmt.Errorf("%w: decode Interactive Run input: %w", ErrRunCompileInvalid, err)
	}
	policySnapshot := envelope.Policy().Snapshot()
	if policySnapshot.Contract() != "harness.run-policy" || policySnapshot.Version() != 1 {
		return RunExecutionSpec{}, fmt.Errorf("%w: Interactive Run policy contract is invalid", ErrRunCompileInvalid)
	}
	var policy runPolicyV1
	if err := json.Unmarshal(policySnapshot.Payload(), &policy); err != nil {
		return RunExecutionSpec{}, fmt.Errorf("%w: decode Interactive Run policy: %w", ErrRunCompileInvalid, err)
	}
	spec := RunExecutionSpec{
		SessionID: strings.TrimSpace(input.SessionID), IdempotencyKey: strings.TrimSpace(input.IdempotencyKey), Message: strings.TrimSpace(input.Message),
		Context: input.Context, Candidates: append([]agentsdk.RouteCandidate(nil), input.Candidates...), ReadableFields: append([]string(nil), input.ReadableFields...),
		AuthorizationRevision: strings.TrimSpace(policy.AuthorizationRevision), AuthorizedActionKey: strings.TrimSpace(policy.AuthorizedActionKey),
		OutputSchema: cloneMap(policy.OutputSchema), ExecutionLimits: policy.ExecutionLimits, Model: envelope.Spec().Model(),
	}
	if spec.SessionID == "" || spec.IdempotencyKey == "" || spec.Message == "" || strings.TrimSpace(spec.Context.ContextRevision) == "" ||
		spec.AuthorizationRevision == "" || spec.AuthorizedActionKey == "" || !spec.Model.Valid() {
		return RunExecutionSpec{}, fmt.Errorf("%w: Interactive Run execution snapshot is incomplete", ErrRunCompileInvalid)
	}
	return spec, nil
}
