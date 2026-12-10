package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	"github.com/domainry/domainry-orm/query"
)

const conversationReadyQueueAlias = runReadyQueueCandidateAlias

// conversationClaimCandidate is the hot scheduling projection. In particular,
// it intentionally excludes the cold value snapshot and Harness envelope.
type conversationClaimCandidate struct {
	scopeKey, runID, conversationID                string
	ownerKey, runtimeID, tenantID, userID, roleKey string
	status, kernelStatus, agentID                  string
	fence                                          int64
	row                                            conversationRunRow
}

type conversationReadyCandidate struct {
	scopeKey, runID, conversationID string
	runtimeID, tenantID, ownerKey   string
}

var conversationClaimCandidateColumns = []string{"scope_key", "run_id", "conversation_id", "runtime_id", "tenant_id", "owner_key"}

func scanConversationClaimCandidate(row rowScanner) (conversationClaimCandidate, error) {
	claimed, err := scanConversationRun(row)
	if err != nil {
		var coded *agentsdk.Error
		if errors.As(err, &coded) && coded.Code == "agent.conversation.run_not_found" {
			return conversationClaimCandidate{}, sql.ErrNoRows
		}
		return conversationClaimCandidate{}, err
	}
	candidate := conversationClaimCandidate{
		scopeKey: conversationRunScopeKey(claimed.Authority, claimed.Run.ConversationID), runID: claimed.Run.ID,
		conversationID: claimed.Run.ConversationID, ownerKey: conversationOwner(claimed.Authority), runtimeID: claimed.Authority.RuntimeID,
		tenantID: claimed.Authority.TenantID, userID: claimed.Authority.UserID, roleKey: claimed.Authority.RoleKey,
		status: claimed.Run.Status, kernelStatus: string(claimed.KernelStatus), agentID: conversationRunAgentID(claimed.Run),
		fence: claimed.Fence, row: claimed,
	}
	if candidate.scopeKey == "" || candidate.runID == "" || candidate.conversationID == "" || candidate.ownerKey == "" || candidate.runtimeID == "" || candidate.fence < 0 {
		return conversationClaimCandidate{}, fmt.Errorf("Conversation Ready Queue candidate is invalid")
	}
	return candidate, nil
}

func (candidate conversationClaimCandidate) authority() (agentsdk.ConversationAuthority, error) {
	return (conversationRunAuthorityProjection{
		ownerKey: candidate.ownerKey, runtimeID: candidate.runtimeID, tenantID: candidate.tenantID,
		userID: candidate.userID, roleKey: candidate.roleKey,
	}).authority()
}

func (s *ConversationStore) persistConversationReadyQueue(ctx context.Context, executor modulehost.Executor, candidate conversationReadyCandidate, readyAt, createdAt, updatedAt int64) error {
	if s == nil || s.store == nil || executor == nil || candidate.scopeKey == "" || candidate.runID == "" || candidate.conversationID == "" || candidate.runtimeID == "" || candidate.tenantID == "" || candidate.ownerKey == "" {
		return fmt.Errorf("Conversation ready queue projection is invalid")
	}
	if _, configured := s.conversationExecutionLimits(); configured {
		guardScope := candidate.runtimeID + ":" + candidate.tenantID
		guardStatement, guardArgs, guardErr := query.NewInsertBuilder(s.store.Renderer(), sharedworkerscope.TableName).
			Columns("owner", "scope_key", "last_error", "updated_at").
			Values(conversationCapacityOwner, guardScope, "", updatedAt).
			OnConflictDoNothing("owner", "scope_key").Build()
		if guardErr != nil {
			return fmt.Errorf("build Conversation capacity guard admission: %w", guardErr)
		}
		if _, guardErr = executor.ExecContext(ctx, guardStatement, guardArgs...); guardErr != nil {
			return fmt.Errorf("admit Conversation capacity guard: %w", guardErr)
		}
	}
	if err := s.readyQueue.ensureClock(ctx, executor, agentRunKindConversation, candidate.runtimeID, time.UnixMilli(updatedAt)); err != nil {
		return err
	}
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), agentConversationReadyQueueTable).
		Columns("runtime_id", "tenant_id", "owner_key", "scope_key", "conversation_id", "run_id", "ready_at", "created_at", "updated_at").
		Values(candidate.runtimeID, candidate.tenantID, candidate.ownerKey, candidate.scopeKey, candidate.conversationID, candidate.runID, readyAt, createdAt, updatedAt).
		OnConflictDoUpdate(
			[]string{"scope_key", "run_id"},
			query.Assign("runtime_id", candidate.runtimeID), query.Assign("tenant_id", candidate.tenantID), query.Assign("owner_key", candidate.ownerKey),
			query.Assign("conversation_id", candidate.conversationID), query.Assign("ready_at", readyAt), query.Assign("created_at", createdAt), query.Assign("updated_at", updatedAt),
		).Build()
	if err != nil {
		return fmt.Errorf("build Conversation ready queue projection: %w", err)
	}
	if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("persist Conversation ready queue projection: %w", err)
	}
	return nil
}

func (s *ConversationStore) removeConversationReadyQueue(ctx context.Context, executor modulehost.Executor, scopeKey, runID string) error {
	statement, args, err := query.NewDeleteBuilder(s.store.Renderer(), agentConversationReadyQueueTable).Where(query.And(
		query.Equal("scope_key", scopeKey), query.Equal("run_id", runID),
	)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation ready queue removal: %w", err)
	}
	if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("remove Conversation ready queue projection: %w", err)
	}
	return nil
}

func conversationReadyCandidateFromRow(row conversationRunRow) conversationReadyCandidate {
	return conversationReadyCandidate{
		scopeKey: conversationRunScopeKey(row.Authority, row.Run.ConversationID), runID: row.Run.ID, conversationID: row.Run.ConversationID,
		runtimeID: row.Authority.RuntimeID, tenantID: conversationRunTenantKey(row.Authority), ownerKey: conversationOwner(row.Authority),
	}
}

func (s *ConversationStore) selectConversationReadyCandidate(ctx context.Context, tx *sql.Tx, runtimeID string, now time.Time) (conversationReadyCandidate, bool, error) {
	predicate := query.And(query.Equal("runtime_id", runtimeID), query.LessThanOrEqual("ready_at", now.UnixMilli()))
	if limits, configured := s.conversationExecutionLimits(); configured {
		predicate = query.And(predicate, conversationClaimCapacityPredicate(limits, now.UnixMilli()))
	}
	builder := query.NewSelectBuilder(s.store.Renderer(), agentConversationReadyQueueTable).Alias(conversationReadyQueueAlias).
		Columns(conversationClaimCandidateColumns...).Where(predicate).Limit(1)
	builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindConversation, runtimeID), "owner_key")
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return conversationReadyCandidate{}, false, err
	}
	var candidate conversationReadyCandidate
	err = tx.QueryRowContext(ctx, statement, args...).Scan(&candidate.scopeKey, &candidate.runID, &candidate.conversationID, &candidate.runtimeID, &candidate.tenantID, &candidate.ownerKey)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationReadyCandidate{}, false, nil
	}
	if err != nil {
		return conversationReadyCandidate{}, false, err
	}
	return candidate, true, nil
}

func (s *ConversationStore) selectConversationClaimCandidate(ctx context.Context, tx *sql.Tx, runtimeID string, now time.Time) (conversationClaimCandidate, bool, error) {
	ready, found, err := s.selectConversationReadyCandidate(ctx, tx, runtimeID, now)
	if err != nil || !found {
		return conversationClaimCandidate{}, false, err
	}
	eligible := query.And(
		agentRunKindPredicate(agentRunKindConversation),
		query.Equal("scope_key", ready.scopeKey), query.Equal("run_id", ready.runID), query.Equal("runtime_id", runtimeID),
		query.LessThanOrEqual("ready_at", now.UnixMilli()),
		query.Or(
			query.Equal("status", "queued"),
			query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UnixMilli())),
		),
	)
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(conversationReadyQueueAlias).
		Projections(runReadyQueueProjections(conversationRunColumns)...).Where(eligible).Limit(1)
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return conversationClaimCandidate{}, false, err
	}
	candidate, err := scanConversationClaimCandidate(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return conversationClaimCandidate{}, false, nil
	}
	return candidate, err == nil, err
}

func (s *ConversationStore) selectConversationTakeoverCandidate(ctx context.Context, tx *sql.Tx, runtimeID string, now time.Time) (conversationClaimCandidate, bool, error) {
	predicate := query.And(
		agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", runtimeID),
		query.Equal("status", "running"), query.LessThanOrEqual("ready_at", now.UnixMilli()), query.LessThanOrEqual("lease_expires_at", now.UnixMilli()),
	)
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(conversationReadyQueueAlias).
		Projections(runReadyQueueProjections(conversationRunColumns)...).Where(predicate).Limit(1)
	builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindConversation, runtimeID), "owner_key")
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return conversationClaimCandidate{}, false, err
	}
	candidate, err := scanConversationClaimCandidate(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return conversationClaimCandidate{}, false, nil
	}
	return candidate, err == nil, err
}

func conversationClaimCapacityPredicate(limits agentsdk.ConversationExecutionLimits, now int64) query.Predicate {
	runningUserCount := query.ScalarSubquery(agentRunTable, query.CountAll(), query.And(
		agentRunKindPredicate(agentRunKindConversation),
		query.EqualExpressions(query.TableColumn(agentRunTable, "runtime_id"), query.QualifiedColumn(conversationReadyQueueAlias, "runtime_id")),
		query.EqualExpressions(query.TableColumn(agentRunTable, "owner_key"), query.QualifiedColumn(conversationReadyQueueAlias, "owner_key")),
		query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now),
	))
	runningTenantCount := query.ScalarSubquery(agentRunTable, query.CountAll(), query.And(
		agentRunKindPredicate(agentRunKindConversation),
		query.EqualExpressions(query.TableColumn(agentRunTable, "runtime_id"), query.QualifiedColumn(conversationReadyQueueAlias, "runtime_id")),
		query.EqualExpressions(query.TableColumn(agentRunTable, "tenant_id"), query.QualifiedColumn(conversationReadyQueueAlias, "tenant_id")),
		query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now),
	))
	return query.And(
		query.LessThanValue(runningUserCount, limits.MaxRunningPerUser),
		query.LessThanValue(runningTenantCount, limits.MaxRunningPerTenant),
	)
}

func (s *ConversationStore) deferConversationClaimCandidate(ctx context.Context, tx *sql.Tx, old conversationRunRow, readyAt int64, now time.Time) error {
	minimum := now.Add(100 * time.Millisecond).UnixMilli()
	if readyAt < minimum {
		readyAt = minimum
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).Set("ready_at", readyAt).Where(query.And(
		conversationRunScope(old.Authority, old.Run.ConversationID), query.Equal("run_id", old.Run.ID), query.Equal("status", old.Run.Status),
		query.Equal("fencing_token", old.Fence), query.LessThanOrEqual("ready_at", now.UnixMilli()),
	)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation capacity deferral: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("defer Conversation capacity claim: %w", err)
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return fmt.Errorf("inspect Conversation capacity deferral: %w", err)
	}
	if !updated {
		return conversationError("conflict", "run_claim_conflict")
	}
	queueStatement, queueArgs, queueErr := query.NewUpdateBuilder(s.store.Renderer(), agentConversationReadyQueueTable).
		Set("ready_at", readyAt).Set("updated_at", now.UnixMilli()).Where(query.And(
		query.Equal("scope_key", conversationRunScopeKey(old.Authority, old.Run.ConversationID)), query.Equal("run_id", old.Run.ID),
	)).Build()
	if queueErr != nil {
		return fmt.Errorf("build Conversation ready queue deferral: %w", queueErr)
	}
	if _, queueErr = tx.ExecContext(ctx, queueStatement, queueArgs...); queueErr != nil {
		return fmt.Errorf("defer Conversation ready queue projection: %w", queueErr)
	}
	return nil
}
