package agent

import (
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

const agentTaskValueSnapshotVersion int64 = 2

// agentTaskValueSnapshot contains only Task values that are consumed as a
// whole. Lifecycle, claim, CAS, retry, budget, approval, cancellation and
// recovery facts live in physical columns and are reconstructed from those
// columns when the aggregate is read.
type agentTaskValueSnapshot struct {
	Version              int64                                 `json:"version"`
	Identity             agentsdk.ExecutionIdentity            `json:"identity"`
	Input                map[string]any                        `json:"input,omitempty"`
	MemoryPreference     agentsdk.AgentMemoryPreference        `json:"memory_preference,omitzero"`
	MemoryContext        *agentsdk.MemoryContextSnapshot       `json:"memory_context,omitempty"`
	Attachments          []agentsdk.TaskAttachment             `json:"attachments,omitempty"`
	Output               map[string]any                        `json:"output,omitempty"`
	Evidence             agentmodel.AgentTaskExecutionEvidence `json:"evidence"`
	Approval             *agentTaskApprovalValue               `json:"approval,omitempty"`
	ReconciliationReason string                                `json:"reconciliation_reason,omitempty"`
}

type agentTaskApprovalValue struct {
	Decision    string         `json:"decision,omitempty"`
	Actor       string         `json:"actor,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	Execution   map[string]any `json:"execution,omitempty"`
	RequestedAt time.Time      `json:"requested_at"`
	ResolvedAt  *time.Time     `json:"resolved_at,omitempty"`
}

func marshalAgentTaskValueSnapshot(run agentmodel.AgentTaskRun) ([]byte, error) {
	if err := validateMemorySnapshotProjection(run.MemoryContext); err != nil {
		return nil, fmt.Errorf("encode Agent Task Memory projection: %w", err)
	}
	evidence := run.Evidence
	// Provider attempts/usage/authorization/candidates and Task Tool/operator/
	// Memory receipt facts live in their canonical Effect or ledger rows.
	// Memory selection evidence is derived from the immutable MemoryContext.
	// Keeping second copies here would create competing settlement facts.
	evidence.ToolInvocationRefs = nil
	evidence.ToolInvocations = nil
	evidence.Usage = nil
	evidence.Authorization = nil
	evidence.AuditRefs = nil
	evidence.Memory = nil
	snapshot := agentTaskValueSnapshot{
		Version: agentTaskValueSnapshotVersion, Identity: run.Identity, Input: run.Input,
		MemoryPreference: run.MemoryPreference, MemoryContext: run.MemoryContext, Attachments: run.Attachments,
		Output: run.Output, Evidence: evidence, ReconciliationReason: run.Reconciliation.Reason,
	}
	if run.Approval != nil {
		snapshot.Approval = &agentTaskApprovalValue{
			Decision: run.Approval.Decision, Actor: run.Approval.Actor, Reason: run.Approval.Reason,
			Execution: run.Approval.Execution, RequestedAt: run.Approval.RequestedAt, ResolvedAt: run.Approval.ResolvedAt,
		}
	}
	raw, err := marshalDurableJSON(snapshot)
	if err != nil {
		return nil, fmt.Errorf("encode Agent Task value snapshot: %w", err)
	}
	return raw, nil
}

func decodeAgentTaskValueSnapshot(raw []byte, physical agentTaskPhysicalProjection) (agentmodel.AgentTaskRun, error) {
	var snapshot agentTaskValueSnapshot
	if err := unmarshalDurableJSON(raw, &snapshot); err != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("decode Agent Task value snapshot: %w", err)
	}
	if snapshot.Version != agentTaskValueSnapshotVersion || physical.taskPayloadVersion != agentTaskValueSnapshotVersion {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("Agent Task value snapshot version %d/%d is invalid", snapshot.Version, physical.taskPayloadVersion)
	}
	approval, err := physical.restoreTaskApproval(snapshot.Approval)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	run := agentmodel.AgentTaskRun{
		ID: physical.runID, TenantID: physical.scopeKey, ProcessID: nullStringValue(physical.processID),
		NodeInstanceID: nullStringValue(physical.taskNodeInstanceID), InteractiveRunID: nullStringValue(physical.taskInteractiveRunID),
		TaskKey: physical.taskKey, TaskVersion: nullStringValue(physical.taskVersion), Status: agentmodel.AgentTaskRunStatus(physical.status),
		Outcome: nullStringValue(physical.taskOutcome), Identity: snapshot.Identity, Input: snapshot.Input,
		MemoryPreference: snapshot.MemoryPreference, MemoryContext: snapshot.MemoryContext, Attachments: snapshot.Attachments,
		Output: snapshot.Output, RawEvidenceRef: nullStringValue(physical.taskRawEvidenceRef),
		Attempt: int(physical.taskAttempt), MaxAttempts: int(physical.taskMaxAttempts), TimeoutSeconds: int(physical.taskTimeoutSeconds),
		MaxToolCalls: int(physical.taskMaxToolCalls), MaxCostUnits: int(physical.taskMaxCostUnits), ToolCallCount: int(physical.taskToolCallCount),
		NextAttemptAt:     timePointerFromMillis(physical.nextAttemptAt),
		Lease:             agentmodel.AgentTaskLease{Owner: physical.leaseOwner, FencingToken: physical.fence, ExpiresAt: timeValueFromMillis(physical.leaseExpiresAt)},
		CancelRequestedAt: timePointerFromMillis(physical.taskCancelRequestedAt), CancellationReason: nullStringValue(physical.taskCancellationReason),
		IdempotencyKey: physical.idempotencyKey, Evidence: snapshot.Evidence, Approval: approval,
		Reconciliation: agentmodel.AgentTaskReconciliation{
			Required: physical.taskReconciliationRequired, ExternalRunID: nullStringValue(physical.taskReconciliationExternalRunID),
			State: nullStringValue(physical.taskReconciliationState), LastCheckedAt: timePointerFromMillis(physical.taskReconciliationCheckedAt),
			Reason: snapshot.ReconciliationReason,
		},
		LastErrorCode: nullStringValue(physical.taskLastErrorCode), CreatedAt: timeValueFromMillis(physical.createdAt),
		UpdatedAt: timeValueFromMillis(physical.updatedAt), CompletedAt: timePointerFromMillis(physical.taskCompletedAt), Revision: physical.taskRevision,
	}
	run.Evidence.Memory = agentTaskMemoryEvidenceFromContext(run.MemoryContext)
	if err := validateMemorySnapshotProjection(run.MemoryContext); err != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("decode Agent Task Memory projection: %w", err)
	}
	if run.Revision < 0 || run.Attempt < 0 || run.MaxAttempts <= 0 || run.TimeoutSeconds < 0 || run.MaxToolCalls < 0 || run.MaxCostUnits < 0 || run.ToolCallCount < 0 ||
		run.ID == "" || run.TenantID == "" || run.TaskKey == "" || run.IdempotencyKey == "" || run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("Agent Task Run physical projection is invalid for run %q", physical.runID)
	}
	switch run.Status {
	case agentmodel.AgentTaskRunPending, agentmodel.AgentTaskRunRunning, agentmodel.AgentTaskRunWaitingApproval, agentmodel.AgentTaskRunRetryScheduled,
		agentmodel.AgentTaskRunSucceeded, agentmodel.AgentTaskRunManualReview, agentmodel.AgentTaskRunRejected, agentmodel.AgentTaskRunNoResult,
		agentmodel.AgentTaskRunFailed, agentmodel.AgentTaskRunCancelled, agentmodel.AgentTaskRunDeadLetter:
	default:
		return agentmodel.AgentTaskRun{}, fmt.Errorf("Agent Task Run physical status %q is invalid", run.Status)
	}
	return run, nil
}

func agentTaskMemoryEvidenceFromContext(snapshot *agentsdk.MemoryContextSnapshot) *agentsdk.AgentMemoryEvidence {
	if snapshot == nil {
		return nil
	}
	evidence := &agentsdk.AgentMemoryEvidence{
		SnapshotID: snapshot.ID, ContentHash: snapshot.ContentHash, ItemCount: len(snapshot.Items),
		Receipts: append([]agentsdk.MemoryContextReceipt(nil), snapshot.Receipts...),
	}
	if snapshot.Ranking != nil {
		ranking := *snapshot.Ranking
		if snapshot.Ranking.Usage != nil {
			ranking.Usage = make(map[string]any, len(snapshot.Ranking.Usage))
			for key, value := range snapshot.Ranking.Usage {
				ranking.Usage[key] = value
			}
		}
		evidence.Ranking = &ranking
	}
	return evidence
}

func (physical agentTaskPhysicalProjection) restoreTaskApproval(value *agentTaskApprovalValue) (*agentmodel.AgentTaskApproval, error) {
	proposalID, status := nullStringValue(physical.taskApprovalProposalID), nullStringValue(physical.taskApprovalStatus)
	if proposalID == "" && status == "" && physical.taskApprovalExpiresAt == 0 {
		if value != nil {
			return nil, fmt.Errorf("Agent Task approval value exists without physical approval state")
		}
		return nil, nil
	}
	if proposalID == "" || status == "" || physical.taskApprovalExpiresAt <= 0 || value == nil || value.RequestedAt.IsZero() {
		return nil, fmt.Errorf("Agent Task physical approval state is incomplete")
	}
	return &agentmodel.AgentTaskApproval{
		ProposalID: proposalID, Status: status, Decision: value.Decision, Actor: value.Actor, Reason: value.Reason,
		Execution: value.Execution, RequestedAt: value.RequestedAt, ExpiresAt: timeValueFromMillis(physical.taskApprovalExpiresAt), ResolvedAt: value.ResolvedAt,
	}, nil
}

func timePointerFromMillis(value int64) *time.Time {
	if value <= 0 {
		return nil
	}
	timestamp := time.UnixMilli(value).UTC()
	return &timestamp
}

func timeValueFromMillis(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}
