package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

const (
	agentTaskOperatorActionChunkSize = 200
	agentTaskActionClassOperation    = "operation"
	agentTaskActionClassOverride     = "output_override"
)

var agentTaskOperatorActionColumns = []string{
	"scope_key", "run_id", "action_revision", "action_class", "operation_kind", "idempotency_key",
	"actor_key", "reason_text", "audit_ref", "before_output_json", "after_output_json", "created_at",
}

// hydrateAgentTaskOperatorActions reconstructs the SDK compatibility view from
// the canonical operator-action ledger. It is one set query per bounded Run
// chunk, never one query per Run or per action.
func (s *AgentTaskRunStore) hydrateAgentTaskOperatorActions(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun) error {
	if s == nil || s.store == nil || database == nil || len(runs) == 0 {
		return nil
	}
	indexes := make(map[string]int, len(runs))
	for index := range runs {
		runs[index].Operations = nil
		runs[index].ManualOverrides = nil
		runs[index].Evidence.AuditRefs = nil
		key := taskProjectionKey(runs[index].TenantID, runs[index].ID)
		if _, exists := indexes[key]; exists {
			return fmt.Errorf("duplicate Agent Task operator-action projection identity %q", runs[index].ID)
		}
		indexes[key] = index
	}
	seen := make(map[string]bool)
	for offset := 0; offset < len(runs); offset += agentTaskOperatorActionChunkSize {
		end := min(offset+agentTaskOperatorActionChunkSize, len(runs))
		if err := s.hydrateAgentTaskOperatorActionChunk(ctx, database, runs, indexes, seen, offset, end); err != nil {
			return err
		}
	}
	return nil
}

func (s *AgentTaskRunStore) hydrateAgentTaskOperatorActionChunk(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun, indexes map[string]int, seen map[string]bool, offset, end int) (returnErr error) {
	predicates := make([]query.Predicate, end-offset)
	for index := offset; index < end; index++ {
		predicates[index-offset] = query.And(query.Equal("scope_key", runs[index].TenantID), query.Equal("run_id", runs[index].ID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentTaskOperatorActionTable).
		Columns(agentTaskOperatorActionColumns...).Where(query.Or(predicates...)).
		OrderBy(query.Ascending("scope_key"), query.Ascending("run_id"), query.Ascending("action_revision")).Build()
	if err != nil {
		return err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Agent Task operator-action projections: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Agent Task operator-action projection rows: %w", closeErr))
		}
	}()
	for rows.Next() {
		projection, scanErr := scanAgentTaskOperatorAction(rows)
		if scanErr != nil {
			return scanErr
		}
		position, exists := indexes[taskProjectionKey(projection.scopeKey, projection.runID)]
		identity := taskProjectionKey(projection.scopeKey, projection.runID) + "\x00" + fmt.Sprint(projection.revision)
		if !exists || seen[identity] {
			return fmt.Errorf("Agent Task operator-action projection is invalid for run %q revision %d", projection.runID, projection.revision)
		}
		seen[identity] = true
		run := &runs[position]
		run.Evidence.AuditRefs = append(run.Evidence.AuditRefs, projection.auditRef)
		switch projection.class {
		case agentTaskActionClassOperation:
			run.Operations = append(run.Operations, agentmodel.AgentTaskOperationEvidence{
				Kind: projection.operationKind, IdempotencyKey: projection.idempotencyKey, Actor: projection.actor,
				Reason: projection.reason, AuditRef: projection.auditRef, CreatedAt: timeValueFromMillis(projection.createdAt),
			})
		case agentTaskActionClassOverride:
			run.ManualOverrides = append(run.ManualOverrides, agentmodel.AgentTaskManualOverride{
				OriginalOutput: projection.beforeOutput, NewOutput: projection.afterOutput, Actor: projection.actor,
				Reason: projection.reason, AuditRef: projection.auditRef, CreatedAt: timeValueFromMillis(projection.createdAt),
			})
		default:
			return fmt.Errorf("Agent Task operator-action class %q is invalid", projection.class)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Agent Task operator-action projections: %w", err)
	}
	return nil
}

type agentTaskOperatorActionProjection struct {
	scopeKey, runID, class, operationKind, idempotencyKey string
	actor, reason, auditRef                               string
	revision, createdAt                                   int64
	beforeOutput, afterOutput                             map[string]any
}

func scanAgentTaskOperatorAction(row agentTaskToolRowScanner) (agentTaskOperatorActionProjection, error) {
	var projection agentTaskOperatorActionProjection
	var operationKind, idempotencyKey sql.NullString
	var beforeJSON, afterJSON []byte
	if err := row.Scan(
		&projection.scopeKey, &projection.runID, &projection.revision, &projection.class, &operationKind, &idempotencyKey,
		&projection.actor, &projection.reason, &projection.auditRef, &beforeJSON, &afterJSON, &projection.createdAt,
	); err != nil {
		return agentTaskOperatorActionProjection{}, err
	}
	projection.operationKind, projection.idempotencyKey = nullStringValue(operationKind), nullStringValue(idempotencyKey)
	if projection.scopeKey == "" || projection.runID == "" || projection.revision <= 0 || strings.TrimSpace(projection.actor) == "" ||
		strings.TrimSpace(projection.reason) == "" || strings.TrimSpace(projection.auditRef) == "" || projection.createdAt <= 0 {
		return agentTaskOperatorActionProjection{}, fmt.Errorf("Agent Task operator-action physical projection is incomplete")
	}
	switch projection.class {
	case agentTaskActionClassOperation:
		if projection.operationKind == "" || projection.idempotencyKey == "" || len(beforeJSON) != 0 || len(afterJSON) != 0 {
			return agentTaskOperatorActionProjection{}, fmt.Errorf("Agent Task operation physical projection is invalid")
		}
	case agentTaskActionClassOverride:
		if projection.operationKind != "" || projection.idempotencyKey != "" || len(beforeJSON) == 0 || len(afterJSON) == 0 {
			return agentTaskOperatorActionProjection{}, fmt.Errorf("Agent Task output-override physical projection is invalid")
		}
		if err := unmarshalDurableJSON(beforeJSON, &projection.beforeOutput); err != nil {
			return agentTaskOperatorActionProjection{}, fmt.Errorf("decode Agent Task output override before value: %w", err)
		}
		if err := unmarshalDurableJSON(afterJSON, &projection.afterOutput); err != nil {
			return agentTaskOperatorActionProjection{}, fmt.Errorf("decode Agent Task output override after value: %w", err)
		}
	default:
		return agentTaskOperatorActionProjection{}, fmt.Errorf("Agent Task operator-action class %q is invalid", projection.class)
	}
	return projection, nil
}

func (s *AgentTaskRunStore) persistPendingAgentTaskOperatorAction(ctx context.Context, tx *sql.Tx, run agentmodel.AgentTaskRun) error {
	operationCount := query.Count(query.CaseWhen(query.Equal("action_class", agentTaskActionClassOperation), query.Column("action_revision")))
	overrideCount := query.Count(query.CaseWhen(query.Equal("action_class", agentTaskActionClassOverride), query.Column("action_revision")))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentTaskOperatorActionTable).Projections(
		query.Project(operationCount), query.Project(overrideCount),
	).Where(query.And(query.Equal("scope_key", run.TenantID), query.Equal("run_id", run.ID))).Build()
	if err != nil {
		return err
	}
	var storedOperations, storedOverrides int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&storedOperations, &storedOverrides); err != nil {
		return fmt.Errorf("count Agent Task operator actions: %w", err)
	}
	providedOperations, providedOverrides := int64(len(run.Operations)), int64(len(run.ManualOverrides))
	if providedOperations == storedOperations && providedOverrides == storedOverrides {
		return nil
	}
	if providedOperations == storedOperations+1 && providedOverrides == storedOverrides {
		return s.insertAgentTaskOperation(ctx, tx, run, run.Operations[len(run.Operations)-1])
	}
	if providedOverrides == storedOverrides+1 && providedOperations == storedOperations {
		return s.insertAgentTaskOutputOverride(ctx, tx, run, run.ManualOverrides[len(run.ManualOverrides)-1])
	}
	return fmt.Errorf("Agent Task operator-action ledger diverged for run %q", run.ID)
}

func (s *AgentTaskRunStore) insertAgentTaskOperation(ctx context.Context, tx *sql.Tx, run agentmodel.AgentTaskRun, operation agentmodel.AgentTaskOperationEvidence) error {
	if strings.TrimSpace(operation.Kind) == "" || strings.TrimSpace(operation.IdempotencyKey) == "" || strings.TrimSpace(operation.Actor) == "" ||
		strings.TrimSpace(operation.Reason) == "" || strings.TrimSpace(operation.AuditRef) == "" || operation.CreatedAt.IsZero() || run.Revision <= 0 {
		return fmt.Errorf("Agent Task operation evidence is invalid")
	}
	return s.insertAgentTaskOperatorAction(ctx, tx, []any{
		run.TenantID, run.ID, run.Revision, agentTaskActionClassOperation, operation.Kind, operation.IdempotencyKey,
		operation.Actor, operation.Reason, operation.AuditRef, nil, nil, operation.CreatedAt.UnixMilli(),
	})
}

func (s *AgentTaskRunStore) insertAgentTaskOutputOverride(ctx context.Context, tx *sql.Tx, run agentmodel.AgentTaskRun, override agentmodel.AgentTaskManualOverride) error {
	if strings.TrimSpace(override.Actor) == "" || strings.TrimSpace(override.Reason) == "" || strings.TrimSpace(override.AuditRef) == "" || override.CreatedAt.IsZero() || run.Revision <= 0 {
		return fmt.Errorf("Agent Task output-override evidence is invalid")
	}
	beforeJSON, err := marshalDurableJSON(override.OriginalOutput)
	if err != nil {
		return fmt.Errorf("encode Agent Task output override before value: %w", err)
	}
	afterJSON, err := marshalDurableJSON(override.NewOutput)
	if err != nil {
		return fmt.Errorf("encode Agent Task output override after value: %w", err)
	}
	return s.insertAgentTaskOperatorAction(ctx, tx, []any{
		run.TenantID, run.ID, run.Revision, agentTaskActionClassOverride, nil, nil,
		override.Actor, override.Reason, override.AuditRef, beforeJSON, afterJSON, override.CreatedAt.UnixMilli(),
	})
}

func (s *AgentTaskRunStore) insertAgentTaskOperatorAction(ctx context.Context, tx *sql.Tx, values []any) error {
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentTaskOperatorActionTable).
		Columns(agentTaskOperatorActionColumns...).Values(values...).Build()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert Agent Task operator action: %w", err)
	}
	return nil
}
