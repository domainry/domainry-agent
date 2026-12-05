package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

func (s *AgentTaskRunStore) CreateInteractiveRun(ctx context.Context, run agentmodel.AgentInteractiveRun) (agentmodel.AgentInteractiveRun, bool, error) {
	return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("legacy Interactive Run admission without a frozen Harness envelope is not supported")
}

func (s *AgentTaskRunStore) CreateInteractiveHarnessRun(ctx context.Context, run agentmodel.AgentInteractiveRun, envelope harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error) {
	if envelope.Validate() != nil || envelope.ID() != harness.RunID(run.ID) || envelope.Mode() != harness.RunModeInteractive {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("Interactive Harness envelope is invalid")
	}
	return s.createInteractiveRun(ctx, run, &envelope)
}

func (s *AgentTaskRunStore) createInteractiveRun(ctx context.Context, run agentmodel.AgentInteractiveRun, envelope *harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error) {
	payload, err := marshalInteractiveRunValueSnapshot(run)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("encode Interactive Run: %w", err)
	}
	harnessAdmission, err := newHarnessAdmissionRecord(harness.RunID(run.ID), envelope)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	if harnessAdmission.parentRunID != nil {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("Interactive child Run admission requires an atomic parent transition")
	}
	columns := []string{"run_kind", "scope_key", "run_id", "session_id", "user_id", "role_key", "status", "idempotency_key", "process_id", "task_run_id", "lease_owner", "fencing_token", "lease_expires_at", "kernel_lease_owner", "kernel_fencing_token"}
	columns = append(columns, interactiveRunRuntimeProjectionColumns()...)
	columns = append(columns, harnessAdmissionColumns()...)
	columns = append(columns, "payload_json", "created_at", "updated_at")
	values := []any{
		agentRunKindInteractive, run.TenantID, run.ID, run.SessionID, run.UserID, run.RoleKey, string(run.Status), run.IdempotencyKey, run.ProcessID, run.TaskRunID,
		"", int64(0), int64(0), "", int64(0),
	}
	values = append(values, interactiveRunRuntimeProjectionValues(run)...)
	values = append(values, harnessAdmission.values()...)
	values = append(values, payload, run.CreatedAt.UnixMilli(), run.UpdatedAt.UnixMilli())
	statement, args, buildErr := query.NewTenantInsertBuilder(s.store.Renderer(), agentRunTable, run.TenantID).Columns(columns...).Values(values...).Build()
	if buildErr != nil {
		return agentmodel.AgentInteractiveRun{}, false, buildErr
	}
	_, err = s.db.ExecContext(ctx, statement, args...)
	if err == nil {
		return run, false, nil
	}
	existing, found, getErr := s.getInteractiveByIdempotency(ctx, run.TenantID, run.IdempotencyKey)
	if getErr == nil && found {
		if envelope != nil {
			stored, envelopeFound, envelopeErr := s.getHarnessRunEnvelope(ctx, run.TenantID, agentRunKindInteractive, existing.ID)
			if envelopeErr != nil {
				return agentmodel.AgentInteractiveRun{}, false, envelopeErr
			}
			if !envelopeFound || !envelope.Equal(stored) {
				return agentmodel.AgentInteractiveRun{}, false, agentError("conflict", "agent.interactive.idempotency_conflict")
			}
		}
		return existing, true, nil
	}
	if getErr != nil {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("read replayed Interactive Run: %w", getErr)
	}
	return agentmodel.AgentInteractiveRun{}, false, err
}

func (s *AgentTaskRunStore) GetInteractiveRun(ctx context.Context, tenantID, runID string) (agentmodel.AgentInteractiveRun, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", strings.TrimSpace(runID)))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	return scanInteractiveRun(s.db.QueryRowContext(ctx, statement, args...))
}

func (s *AgentTaskRunStore) getInteractiveByIdempotency(ctx context.Context, tenantID, key string) (agentmodel.AgentInteractiveRun, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindInteractive), query.Equal("idempotency_key", strings.TrimSpace(key)))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	return scanInteractiveRun(s.db.QueryRowContext(ctx, statement, args...))
}

func scanInteractiveRun(row rowScanner) (agentmodel.AgentInteractiveRun, bool, error) {
	run, _, err := scanInteractiveRunProjection(row)
	if err == sql.ErrNoRows {
		return agentmodel.AgentInteractiveRun{}, false, nil
	} else if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	return run, true, nil
}

func (s *AgentTaskRunStore) ListInteractiveRuns(ctx context.Context, tenantID, userID, roleKey string, filter agentpersistence.AgentInteractiveRunFilter) ([]agentmodel.AgentInteractiveRun, error) {
	predicates := []query.Predicate{agentRunKindPredicate(agentRunKindInteractive), query.Equal("user_id", strings.TrimSpace(userID)), query.Equal("role_key", strings.TrimSpace(roleKey))}
	if len(filter.Statuses) > 0 {
		values := make([]any, len(filter.Statuses))
		for index, status := range filter.Statuses {
			values[index] = string(status)
		}
		predicates = append(predicates, query.In("status", values...))
	}
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	statement, args, buildErr := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(predicates...)).OrderBy(query.Descending("created_at")).Limit(limit).Build()
	if buildErr != nil {
		return nil, buildErr
	}
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	runs := []agentmodel.AgentInteractiveRun{}
	for rows.Next() {
		run, found, err := scanInteractiveRun(rows)
		if err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if !found {
			return nil, errorsJoinClose(fmt.Errorf("Interactive Run disappeared while listing"), rows)
		}
		runs = append(runs, run)
	}
	return runs, errorsJoinClose(rows.Err(), rows)
}

func interactiveRunProjectionColumns() []string {
	columns := []string{
		"payload_json", "scope_key", "run_id", "session_id", "user_id", "role_key", "status", "idempotency_key", "process_id", "task_run_id",
		"lease_owner", "fencing_token", "lease_expires_at", "kernel_lease_owner", "kernel_fencing_token", "created_at", "updated_at",
	}
	return append(columns, interactiveRunRuntimeProjectionColumns()...)
}

type interactiveRunPhysicalProjection struct {
	scopeKey, runID, sessionID, userID, roleKey, status, idempotencyKey string
	processID, taskRunID                                                sql.NullString
	leaseOwner, kernelLeaseOwner                                        string
	fence, leaseExpiresAt, kernelFence, createdAt, updatedAt            int64
	payloadVersion, revision, toolCallCount, completedAt                int64
	routeKey, agentKey, entrypointKey, contextRevision                  sql.NullString
	authorizationRevision, externalRunID, routeType                     sql.NullString
	routedTargetKey, routedTargetVersion, proposalID                    sql.NullString
	model, errorCode                                                    sql.NullString
}

func scanInteractiveRunProjection(row rowScanner) (agentmodel.AgentInteractiveRun, interactiveRunPhysicalProjection, error) {
	var payload []byte
	var physical interactiveRunPhysicalProjection
	if err := row.Scan(
		&payload, &physical.scopeKey, &physical.runID, &physical.sessionID, &physical.userID, &physical.roleKey, &physical.status, &physical.idempotencyKey,
		&physical.processID, &physical.taskRunID, &physical.leaseOwner, &physical.fence, &physical.leaseExpiresAt, &physical.kernelLeaseOwner, &physical.kernelFence,
		&physical.createdAt, &physical.updatedAt,
		&physical.payloadVersion, &physical.revision, &physical.routeKey, &physical.agentKey, &physical.entrypointKey, &physical.contextRevision,
		&physical.authorizationRevision, &physical.externalRunID, &physical.routeType, &physical.routedTargetKey, &physical.routedTargetVersion,
		&physical.proposalID, &physical.model, &physical.toolCallCount, &physical.errorCode, &physical.completedAt,
	); err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveRunPhysicalProjection{}, err
	}
	run, err := decodeInteractiveRunValueSnapshot(payload, physical)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveRunPhysicalProjection{}, err
	}
	if err := physical.validate(run); err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveRunPhysicalProjection{}, err
	}
	return run, physical, nil
}

func (physical interactiveRunPhysicalProjection) validate(run agentmodel.AgentInteractiveRun) error {
	if physical.scopeKey != run.TenantID || physical.runID != run.ID || physical.sessionID != run.SessionID || physical.userID != run.UserID ||
		physical.roleKey != run.RoleKey || physical.status != string(run.Status) || physical.idempotencyKey != run.IdempotencyKey ||
		nullStringValue(physical.processID) != run.ProcessID || nullStringValue(physical.taskRunID) != run.TaskRunID ||
		!physical.validLeaseProjection() ||
		physical.createdAt != timeMillisValue(run.CreatedAt) || physical.updatedAt != timeMillisValue(run.UpdatedAt) || !physical.matchesRuntime(run) {
		return fmt.Errorf("Interactive Run physical projection drift for run %q", physical.runID)
	}
	return nil
}

func (physical interactiveRunPhysicalProjection) validLeaseProjection() bool {
	if physical.fence == 0 {
		return physical.leaseOwner == "" && physical.leaseExpiresAt == 0 && physical.kernelLeaseOwner == "" && physical.kernelFence == 0
	}
	return physical.fence > 0 && physical.leaseOwner != "" && physical.leaseExpiresAt > 0 &&
		physical.kernelLeaseOwner == physical.leaseOwner && physical.kernelFence == physical.fence
}

func (s *AgentTaskRunStore) SaveInteractiveRun(context.Context, agentmodel.AgentInteractiveRun, int64) (bool, error) {
	return false, fmt.Errorf("unfenced Interactive Run save is not supported")
}

func (s *AgentTaskRunStore) SaveClaimedInteractiveRun(ctx context.Context, run agentmodel.AgentInteractiveRun, expectedRevision int64, owner string, fence int64) (bool, error) {
	payload, err := marshalInteractiveRunValueSnapshot(run)
	if err != nil {
		return false, fmt.Errorf("encode claimed Interactive Run: %w", err)
	}
	builder := interactiveRunUpdateBuilder(s.store, run, payload, expectedRevision).Where(query.And(
		agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", run.ID), query.Equal("interactive_revision", expectedRevision),
		query.Equal("status", string(agentmodel.AgentInteractiveRunRunning)), query.Equal("lease_owner", strings.TrimSpace(owner)), query.Equal("fencing_token", fence),
		query.Equal("kernel_lease_owner", strings.TrimSpace(owner)), query.Equal("kernel_fencing_token", fence),
	))
	statement, args, buildErr := builder.Build()
	if buildErr != nil {
		return false, buildErr
	}
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

func (s *AgentTaskRunStore) CommitInteractiveTaskHandoff(ctx context.Context, run agentmodel.AgentInteractiveRun, expectedRevision int64, task agentmodel.AgentTaskRun) (agentmodel.AgentInteractiveRun, bool, error) {
	return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("legacy Interactive Task handoff without a frozen Harness envelope is not supported")
}

func interactiveRunUpdateBuilder(store *Store, run agentmodel.AgentInteractiveRun, payload []byte, expectedRevision int64) *query.UpdateBuilder {
	builder := query.NewTenantUpdateBuilder(store.Renderer(), agentRunTable, run.TenantID).
		Set("status", string(run.Status)).Set("process_id", run.ProcessID).Set("task_run_id", run.TaskRunID).
		Set("payload_json", payload).Set("updated_at", run.UpdatedAt.UnixMilli()).Where(query.And(
		agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", run.ID), query.Equal("interactive_revision", expectedRevision),
	))
	return setInteractiveRunRuntimeProjection(builder, run)
}

func interactiveRunRuntimeProjectionColumns() []string {
	return []string{
		"interactive_payload_version", "interactive_revision", "interactive_route_key", "interactive_agent_key", "interactive_entrypoint_key", "interactive_context_revision",
		"interactive_authorization_revision", "interactive_external_run_id", "interactive_route_type", "interactive_routed_target_key", "interactive_routed_target_version",
		"interactive_proposal_id", "interactive_model", "interactive_tool_call_count", "interactive_error_code", "interactive_completed_at",
	}
}

func interactiveRunRuntimeProjectionValues(run agentmodel.AgentInteractiveRun) []any {
	projection := newInteractiveRunRuntimeProjection(run)
	return []any{
		interactiveRunValueSnapshotVersion, projection.revision, projection.routeKey, projection.agentKey, projection.entrypointKey, projection.contextRevision,
		projection.authorizationRevision, projection.externalRunID, projection.routeType, projection.routedTargetKey, projection.routedTargetVersion,
		projection.proposalID, projection.model, projection.toolCallCount, projection.errorCode, projection.completedAt,
	}
}

type interactiveRunRuntimeProjection struct {
	revision, toolCallCount, completedAt                    int64
	routeKey, agentKey, entrypointKey, contextRevision      string
	authorizationRevision, externalRunID, routeType         string
	routedTargetKey, routedTargetVersion, proposalID, model string
	errorCode                                               string
}

func newInteractiveRunRuntimeProjection(run agentmodel.AgentInteractiveRun) interactiveRunRuntimeProjection {
	return interactiveRunRuntimeProjection{
		revision: run.Revision, toolCallCount: int64(run.ToolCallCount), completedAt: timeMillis(run.CompletedAt),
		routeKey: run.RouteKey, agentKey: run.AgentKey, entrypointKey: run.EntrypointKey, contextRevision: run.ContextRevision,
		authorizationRevision: run.Authorization.AuthorizationRevision, externalRunID: run.ExternalRunID, routeType: run.RouteType,
		routedTargetKey: run.RoutedTargetKey, routedTargetVersion: run.RoutedTargetVersion, proposalID: run.ProposalID, model: run.Model,
		errorCode: run.ErrorCode,
	}
}

func setInteractiveRunRuntimeProjection(builder *query.UpdateBuilder, run agentmodel.AgentInteractiveRun) *query.UpdateBuilder {
	values := interactiveRunRuntimeProjectionValues(run)
	for index, column := range interactiveRunRuntimeProjectionColumns() {
		builder = builder.Set(column, values[index])
	}
	return builder
}

func (physical interactiveRunPhysicalProjection) matchesRuntime(run agentmodel.AgentInteractiveRun) bool {
	want := newInteractiveRunRuntimeProjection(run)
	return physical.payloadVersion == interactiveRunValueSnapshotVersion && physical.revision == want.revision &&
		nullStringValue(physical.routeKey) == want.routeKey && nullStringValue(physical.agentKey) == want.agentKey &&
		nullStringValue(physical.entrypointKey) == want.entrypointKey && nullStringValue(physical.contextRevision) == want.contextRevision &&
		nullStringValue(physical.authorizationRevision) == want.authorizationRevision && nullStringValue(physical.externalRunID) == want.externalRunID &&
		nullStringValue(physical.routeType) == want.routeType && nullStringValue(physical.routedTargetKey) == want.routedTargetKey &&
		nullStringValue(physical.routedTargetVersion) == want.routedTargetVersion && nullStringValue(physical.proposalID) == want.proposalID &&
		nullStringValue(physical.model) == want.model && physical.toolCallCount == want.toolCallCount &&
		nullStringValue(physical.errorCode) == want.errorCode && physical.completedAt == want.completedAt
}

var _ agentpersistence.AgentInteractiveRunRepository = (*AgentTaskRunStore)(nil)
var _ enterpriseinteractive.AdmissionRepository = (*AgentTaskRunStore)(nil)
