package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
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
}

var conversationClaimCandidateColumns = []string{
	"scope_key", "run_id", "fencing_token", "conversation_id", "owner_key", "runtime_id", "authority_tenant_id", "user_id", "role_key",
	"status", "kernel_status", "conversation_agent_id",
}

func scanConversationClaimCandidate(row rowScanner) (conversationClaimCandidate, error) {
	var candidate conversationClaimCandidate
	if err := row.Scan(
		&candidate.scopeKey, &candidate.runID, &candidate.fence, &candidate.conversationID, &candidate.ownerKey, &candidate.runtimeID,
		&candidate.tenantID, &candidate.userID, &candidate.roleKey, &candidate.status, &candidate.kernelStatus, &candidate.agentID,
	); err != nil {
		return conversationClaimCandidate{}, err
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

func (s *ConversationStore) selectConversationClaimCandidate(ctx context.Context, tx *sql.Tx, runtimeID string, now time.Time) (conversationClaimCandidate, bool, error) {
	eligible := query.And(
		agentRunKindPredicate(agentRunKindConversation),
		query.Equal("runtime_id", runtimeID),
		query.LessThanOrEqual("ready_at", now.UnixMilli()),
		query.Or(
			query.Equal("status", "queued"),
			query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UnixMilli())),
		),
	)
	if err := s.readyQueue.age(ctx, tx, eligible, now); err != nil {
		return conversationClaimCandidate{}, false, err
	}
	predicate := eligible
	if limits, configured := s.conversationExecutionLimits(); configured {
		predicate = query.And(predicate, conversationClaimCapacityPredicate(limits, now.UnixMilli()))
	}
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(conversationReadyQueueAlias).
		Projections(runReadyQueueProjections(conversationClaimCandidateColumns)...).Where(predicate).Limit(1)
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
	return nil
}
