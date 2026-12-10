package agent

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	"github.com/domainry/domainry-orm/query"
)

func validConversationExecutionLimits(v agentsdk.ConversationExecutionLimits) bool {
	return v.MaxQueuedPerUser >= 1 && v.MaxQueuedPerUser <= 1000 &&
		v.MaxQueuedPerTenant >= v.MaxQueuedPerUser && v.MaxQueuedPerTenant <= 100000 &&
		v.MaxRunningPerUser >= 1 && v.MaxRunningPerUser <= 64 &&
		v.MaxRunningPerTenant >= v.MaxRunningPerUser && v.MaxRunningPerTenant <= 1024
}

func (s *ConversationStore) ConfigureConversationExecutionLimits(v agentsdk.ConversationExecutionLimits) error {
	if !validConversationExecutionLimits(v) {
		return fmt.Errorf("invalid conversation execution capacity limits")
	}
	s.capacityMu.Lock()
	defer s.capacityMu.Unlock()
	if s.capacityConfigured && s.capacityLimits != v {
		return fmt.Errorf("conversation execution capacity limits already configured")
	}
	s.capacityLimits, s.capacityConfigured = v, true
	return nil
}

func (s *ConversationStore) conversationExecutionLimits() (agentsdk.ConversationExecutionLimits, bool) {
	s.capacityMu.RLock()
	defer s.capacityMu.RUnlock()
	return s.capacityLimits, s.capacityConfigured
}

func (s *ConversationStore) lockConversationTenantCapacity(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) error {
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	scopeKey := a.RuntimeID + ":" + tenantKey
	return s.store.workerScopes.LockCapacity(ctx, tx, sharedworkerscope.NewIdentity(conversationCapacityOwner, scopeKey), time.Time{})
}

func (s *ConversationStore) tryLockConversationTenantCapacity(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) (bool, error) {
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	scopeKey := a.RuntimeID + ":" + tenantKey
	engine := s.store.DatabaseEngine()
	if engine == nil {
		return false, fmt.Errorf("Conversation database engine is unavailable")
	}
	return engine.TryLockWorkerScope(ctx, tx, s.store.Renderer(), sharedworkerscope.TableName, conversationCapacityOwner, scopeKey, time.Now().UTC().UnixMilli())
}

func (s *ConversationStore) conversationTenantCapacityGuardExists(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) (bool, error) {
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	scopeKey := a.RuntimeID + ":" + tenantKey
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), sharedworkerscope.TableName).
		Columns("checkpoint").Where(query.And(
		query.Equal("owner", conversationCapacityOwner), query.Equal("scope_key", scopeKey),
	)).Limit(1).Build()
	if err != nil {
		return false, fmt.Errorf("build Conversation capacity guard lookup: %w", err)
	}
	var checkpoint int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&checkpoint); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("load Conversation capacity guard: %w", err)
	}
	return true, nil
}

// acquireConversationClaimCapacityGuard serializes every capacity decision for
// one tenant. A configured service uses the nonblocking database primitive so
// claimers never occupy pool connections waiting for the guard. A repository
// without execution limits still needs the guard for a custom Agent's
// MaxConcurrent contract; that legacy-free path also creates the guard row on
// first use.
func (s *ConversationStore) acquireConversationClaimCapacityGuard(ctx context.Context, tx *sql.Tx, run conversationRunRow) (bool, error) {
	_, configured := s.conversationExecutionLimits()
	customAgent := run.Run.Agent != nil && run.Run.Agent.ID != "default"
	if !configured && !customAgent {
		return true, nil
	}
	if configured {
		locked, err := s.tryLockConversationTenantCapacity(ctx, tx, run.Authority)
		if err != nil || locked {
			return locked, err
		}
		exists, err := s.conversationTenantCapacityGuardExists(ctx, tx, run.Authority)
		if err != nil || exists {
			return false, err
		}
		if err = s.lockConversationTenantCapacity(ctx, tx, run.Authority); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := s.lockConversationTenantCapacity(ctx, tx, run.Authority); err != nil {
		return false, err
	}
	return true, nil
}

func (s *ConversationStore) conversationExecutionCapacity(ctx context.Context, db conversationDB, a agentsdk.ConversationAuthority) (agentsdk.ConversationExecutionCapacity, error) {
	var out agentsdk.ConversationExecutionCapacity
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	now := time.Now().UTC().UnixMilli()
	ownerKey := conversationOwner(a)
	userQueuedRuns := query.Count(query.CaseWhen(query.And(query.Equal("owner_key", ownerKey), query.Equal("status", "queued")), query.Column("run_id")))
	userRunningRuns := query.Count(query.CaseWhen(query.And(
		query.Equal("owner_key", ownerKey), query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now),
	), query.Column("run_id")))
	tenantQueuedRuns := query.Count(query.CaseWhen(query.And(query.Equal("tenant_id", tenantKey), query.Equal("status", "queued")), query.Column("run_id")))
	tenantRunningRuns := query.Count(query.CaseWhen(query.And(
		query.Equal("tenant_id", tenantKey), query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now),
	), query.Column("run_id")))

	// A queued background task becomes a queued Conversation Run atomically when
	// launched. The two scalar counts stay in the same database snapshot as the
	// Run counts, so capacity admission needs one statement rather than six.
	taskBase := query.And(
		conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("runtime_id", a.RuntimeID),
		query.Equal("status", agentsdk.ConversationTaskStatusQueued),
	)
	userTasks := query.ScalarSubquery(conversationTaskTable, query.CountAll(), query.And(taskBase, query.Equal("owner_key", ownerKey)))
	tenantTasks := query.ScalarSubquery(conversationTaskTable, query.CountAll(), query.And(taskBase, query.Equal("tenant_key", tenantKey)))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Projections(
		query.Project(userQueuedRuns), query.Project(userRunningRuns), query.Project(tenantQueuedRuns), query.Project(tenantRunningRuns),
		query.Project(userTasks), query.Project(tenantTasks),
	).Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", a.RuntimeID))).Build()
	if err != nil {
		return out, fmt.Errorf("build Conversation execution capacity snapshot: %w", err)
	}
	var userTasksQueued, tenantTasksQueued int
	if err = db.QueryRowContext(ctx, statement, args...).Scan(
		&out.UserQueued, &out.UserRunning, &out.TenantQueued, &out.TenantRunning, &userTasksQueued, &tenantTasksQueued,
	); err != nil {
		return out, fmt.Errorf("load Conversation execution capacity snapshot: %w", err)
	}
	out.UserQueued += userTasksQueued
	out.TenantQueued += tenantTasksQueued
	return out, nil
}

func (s *ConversationStore) ConversationExecutionCapacity(ctx context.Context, a agentsdk.ConversationAuthority) (agentsdk.ConversationExecutionCapacity, error) {
	return s.conversationExecutionCapacity(ctx, s.store.Database(), a)
}

func (s *ConversationStore) checkConversationQueueCapacity(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) error {
	limits, configured := s.conversationExecutionLimits()
	if !configured {
		return nil
	}
	if err := s.lockConversationTenantCapacity(ctx, tx, a); err != nil {
		return err
	}
	capacity, err := s.conversationExecutionCapacity(ctx, tx, a)
	if err != nil {
		return err
	}
	if capacity.UserQueued >= limits.MaxQueuedPerUser {
		return conversationError("rate_limited", "user_queue_full")
	}
	if capacity.TenantQueued >= limits.MaxQueuedPerTenant {
		return conversationError("rate_limited", "tenant_queue_full")
	}
	return nil
}

func (s *ConversationStore) checkConversationRunningCapacity(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) error {
	limits, configured := s.conversationExecutionLimits()
	if !configured {
		return nil
	}
	userRunning, tenantRunning, err := s.conversationRunningCapacity(ctx, tx, a)
	if err != nil {
		return err
	}
	if userRunning >= limits.MaxRunningPerUser {
		return conversationError("rate_limited", "user_execution_quota")
	}
	if tenantRunning >= limits.MaxRunningPerTenant {
		return conversationError("rate_limited", "tenant_execution_quota")
	}
	return nil
}

func (s *ConversationStore) conversationRunningCapacity(ctx context.Context, tx *sql.Tx, a agentsdk.ConversationAuthority) (int, int, error) {
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	userRun := query.CaseWhen(query.Equal("owner_key", conversationOwner(a)), query.Column("run_id"))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Projections(query.Project(query.Count(userRun)), query.Project(query.CountAll())).
		Where(query.And(
			agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", a.RuntimeID),
			query.Equal("tenant_id", tenantKey), query.Equal("status", "running"),
			query.GreaterThan("lease_expires_at", time.Now().UTC().UnixMilli()),
		)).Build()
	if err != nil {
		return 0, 0, fmt.Errorf("build Conversation running capacity: %w", err)
	}
	var userRunning, tenantRunning int
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&userRunning, &tenantRunning); err != nil {
		return 0, 0, fmt.Errorf("load Conversation running capacity: %w", err)
	}
	return userRunning, tenantRunning, nil
}

var _ agentpersistence.ConversationCapacityRepository = (*ConversationStore)(nil)
