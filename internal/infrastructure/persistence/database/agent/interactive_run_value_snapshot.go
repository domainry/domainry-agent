package agent

import (
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

const interactiveRunValueSnapshotVersion int64 = 2

// interactiveRunValueSnapshot keeps only values consumed as a whole. Every
// identity, lifecycle, routing, CAS, recovery and timestamp fact is stored in
// a typed physical column and reconstructed from that projection.
type interactiveRunValueSnapshot struct {
	Version          int64                                        `json:"version"`
	Context          agentsdk.GlobalContext                       `json:"context"`
	Authorization    agentmodel.AgentAuthorizationEvidence        `json:"authorization"`
	StructuredResult map[string]any                               `json:"structured_result,omitempty"`
	Usage            map[string]any                               `json:"usage,omitempty"`
	ToolInvocations  []agentmodel.AgentTaskToolInvocationEvidence `json:"tool_invocations,omitempty"`
}

func marshalInteractiveRunValueSnapshot(run agentmodel.AgentInteractiveRun) ([]byte, error) {
	payload, err := marshalDurableJSON(interactiveRunValueSnapshot{
		Version: interactiveRunValueSnapshotVersion,
		Context: run.Context, Authorization: run.Authorization, StructuredResult: run.StructuredResult,
		Usage: run.Usage, ToolInvocations: run.ToolInvocations,
	})
	if err != nil {
		return nil, fmt.Errorf("encode Interactive Run value snapshot: %w", err)
	}
	return payload, nil
}

func decodeInteractiveRunValueSnapshot(raw []byte, physical interactiveRunPhysicalProjection) (agentmodel.AgentInteractiveRun, error) {
	var snapshot interactiveRunValueSnapshot
	if err := unmarshalDurableJSON(raw, &snapshot); err != nil {
		return agentmodel.AgentInteractiveRun{}, fmt.Errorf("decode Interactive Run value snapshot: %w", err)
	}
	if snapshot.Version != interactiveRunValueSnapshotVersion || physical.payloadVersion != interactiveRunValueSnapshotVersion {
		return agentmodel.AgentInteractiveRun{}, fmt.Errorf("Interactive Run value snapshot version %d/%d is invalid", snapshot.Version, physical.payloadVersion)
	}
	run := agentmodel.AgentInteractiveRun{
		ID: physical.runID, ExternalRunID: nullStringValue(physical.externalRunID), SessionID: physical.sessionID,
		TenantID: physical.scopeKey, UserID: physical.userID, RoleKey: physical.roleKey,
		RouteKey: nullStringValue(physical.routeKey), AgentKey: nullStringValue(physical.agentKey),
		EntrypointKey: nullStringValue(physical.entrypointKey), ContextRevision: nullStringValue(physical.contextRevision),
		Context: snapshot.Context, Authorization: snapshot.Authorization, Status: agentmodel.AgentInteractiveRunStatus(physical.status),
		RouteType: nullStringValue(physical.routeType), RoutedTargetKey: nullStringValue(physical.routedTargetKey),
		RoutedTargetVersion: nullStringValue(physical.routedTargetVersion), ProcessID: nullStringValue(physical.processID),
		TaskRunID: nullStringValue(physical.taskRunID), ProposalID: nullStringValue(physical.proposalID),
		StructuredResult: snapshot.StructuredResult, Model: nullStringValue(physical.model), Usage: snapshot.Usage,
		ToolCallCount: int(physical.toolCallCount), ToolInvocations: snapshot.ToolInvocations,
		ErrorCode: nullStringValue(physical.errorCode), IdempotencyKey: physical.idempotencyKey,
		CreatedAt: timeValueFromMillis(physical.createdAt), UpdatedAt: timeValueFromMillis(physical.updatedAt),
		CompletedAt: timePointerFromMillis(physical.completedAt), Revision: physical.revision,
	}
	if run.ID == "" || run.SessionID == "" || run.TenantID == "" || run.UserID == "" || run.RoleKey == "" || run.IdempotencyKey == "" ||
		run.Revision < 0 || run.ToolCallCount < 0 || run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() {
		return agentmodel.AgentInteractiveRun{}, fmt.Errorf("Interactive Run physical projection is invalid for run %q", physical.runID)
	}
	switch run.Status {
	case agentmodel.AgentInteractiveRunRunning:
		if run.CompletedAt != nil {
			return agentmodel.AgentInteractiveRun{}, fmt.Errorf("Interactive Run physical projection is invalid: running run %q has a completion time", physical.runID)
		}
	case agentmodel.AgentInteractiveRunCompleted, agentmodel.AgentInteractiveRunHandedOff, agentmodel.AgentInteractiveRunFailed, agentmodel.AgentInteractiveRunCancelled:
		if run.CompletedAt == nil {
			return agentmodel.AgentInteractiveRun{}, fmt.Errorf("Interactive Run physical projection is invalid: terminal run %q has no completion time", physical.runID)
		}
	default:
		return agentmodel.AgentInteractiveRun{}, fmt.Errorf("Interactive Run physical status %q is invalid", run.Status)
	}
	return run, nil
}
