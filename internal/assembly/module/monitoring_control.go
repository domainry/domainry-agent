package moduleassembly

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodulehost "github.com/domainry/domainry-agent-sdk/modulehost"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
)

func (b *binding) MonitoringControlExecutor() monitoringmodulehost.ControlExecutor {
	if b == nil {
		return nil
	}
	return b
}

func (b *binding) ExecuteControl(ctx context.Context, request monitoringcontract.ControlRequest, principal monitoringcontract.ControlPrincipal, idempotencyKey string) (monitoringcontract.ControlReceipt, error) {
	if err := request.Validate(); err != nil || request.Owner != "agent" || request.Control != "agent.retry" || request.ResourceType != "agent_task" || request.ResourceID == "" || request.ExpectedRevision != nil {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorDenied, err)
	}
	if err := monitoringcontract.ValidateControlIdempotencyKey(idempotencyKey); err != nil {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorInvalid, err)
	}
	identity, ok := identitysdk.RequestIdentityFromContext(ctx)
	if !ok || !identity.Principal.Known || strings.TrimSpace(identity.Principal.WorkspaceID) != principal.WorkspaceID || strings.TrimSpace(identity.Principal.UserID) != principal.SubjectID ||
		(principal.AuthorizationRevision != "" && strings.TrimSpace(identity.Principal.AuthorizationRevision) != principal.AuthorizationRevision) {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorDenied, nil)
	}
	b.assemblyMu.Lock()
	operations := b.monitoringControls
	b.assemblyMu.Unlock()
	if operations == nil {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, nil)
	}
	run, replayed, err := operations.Operate(ctx, principal.WorkspaceID, request.ResourceID, "retry", idempotencyKey, request.Reason, agentmodulehost.Principal{
		Known: true, WorkspaceID: principal.WorkspaceID, UserID: principal.SubjectID, RoleKey: principal.RoleKey,
		AuthorizationRevision: principal.AuthorizationRevision, AuthorizedActionKey: agentsdk.ActionAgentTasksRetry, RequestID: principal.RequestID,
	})
	if err != nil {
		return monitoringcontract.ControlReceipt{}, agentControlError(err)
	}
	executedAt := run.UpdatedAt.UTC()
	if executedAt.IsZero() {
		executedAt = time.Now().UTC()
	}
	digest := sha256.Sum256([]byte(principal.WorkspaceID + "\x00" + request.ResourceID + "\x00" + idempotencyKey))
	revision := run.Revision
	receipt := monitoringcontract.ControlReceipt{
		ContractVersion: monitoringcontract.ControlContractVersion, Owner: request.Owner, Control: request.Control,
		ResourceType: request.ResourceType, ResourceID: request.ResourceID, OperationID: "agent-task-" + hex.EncodeToString(digest[:]),
		Outcome: "succeeded", ResourceState: string(run.Status), Revision: &revision, Replayed: replayed, ExecutedAt: executedAt,
	}
	if err := receipt.ValidateExecutionFor(request); err != nil {
		return monitoringcontract.ControlReceipt{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
	return receipt, nil
}

func agentControlError(err error) error {
	var failure *agentsdk.Error
	if !errors.As(err, &failure) {
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
	switch failure.Class {
	case agentsdk.ErrorClassBadRequest:
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorInvalid, err)
	case agentsdk.ErrorClassForbidden:
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorDenied, err)
	case agentsdk.ErrorClassNotFound:
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorNotFound, err)
	case agentsdk.ErrorClassConflict:
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorConflict, err)
	default:
		return monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
}
