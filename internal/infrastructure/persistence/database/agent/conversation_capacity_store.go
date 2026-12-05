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

func (s *ConversationStore) conversationExecutionCapacity(ctx context.Context, db conversationDB, a agentsdk.ConversationAuthority) (agentsdk.ConversationExecutionCapacity, error) {
	var out agentsdk.ConversationExecutionCapacity
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	tenantKey := conversationStringsHash(a.RuntimeID, a.TenantID)
	count := func(table string, predicates ...query.Predicate) (int, error) {
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
			Projections(query.Project(query.CountAll())).Where(query.And(predicates...)).Build()
		if err != nil {
			return 0, err
		}
		var value int
		err = db.QueryRowContext(ctx, statement, args...).Scan(&value)
		return value, err
	}
	var err error
	now := time.Now().UTC().UnixMilli()
	runBase := []query.Predicate{agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", a.RuntimeID)}
	if out.UserQueued, err = count(agentRunTable, append(runBase, query.Equal("owner_key", conversationOwner(a)), query.Equal("status", "queued"))...); err != nil {
		return out, err
	}
	if out.UserRunning, err = count(agentRunTable, append(runBase, query.Equal("owner_key", conversationOwner(a)), query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now))...); err != nil {
		return out, err
	}
	if out.TenantQueued, err = count(agentRunTable, append(runBase, query.Equal("tenant_id", tenantKey), query.Equal("status", "queued"))...); err != nil {
		return out, err
	}
	if out.TenantRunning, err = count(agentRunTable, append(runBase, query.Equal("tenant_id", tenantKey), query.Equal("status", "running"), query.GreaterThan("lease_expires_at", now))...); err != nil {
		return out, err
	}

	// A queued background task becomes a queued ConversationRun atomically when
	// launched. Count only one side of that transition so the backlog is stable.
	taskBase := []query.Predicate{conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("runtime_id", a.RuntimeID), query.Equal("status", agentsdk.ConversationTaskStatusQueued)}
	userTasks, err := count(conversationTaskTable, append(taskBase, query.Equal("owner_key", conversationOwner(a)))...)
	if err != nil {
		return out, err
	}
	tenantTasks, err := count(conversationTaskTable, append(taskBase, query.Equal("tenant_key", tenantKey))...)
	if err != nil {
		return out, err
	}
	out.UserQueued += userTasks
	out.TenantQueued += tenantTasks
	return out, err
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
	if err := s.lockConversationTenantCapacity(ctx, tx, a); err != nil {
		return err
	}
	capacity, err := s.conversationExecutionCapacity(ctx, tx, a)
	if err != nil {
		return err
	}
	if capacity.UserRunning >= limits.MaxRunningPerUser {
		return conversationError("rate_limited", "user_execution_quota")
	}
	if capacity.TenantRunning >= limits.MaxRunningPerTenant {
		return conversationError("rate_limited", "tenant_execution_quota")
	}
	return nil
}

var _ agentpersistence.ConversationCapacityRepository = (*ConversationStore)(nil)
