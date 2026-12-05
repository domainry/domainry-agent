package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

type AgentStateStore struct {
	store *Store
	db    modulehost.Database
}

func NewAgentStateStore(store *Store) AgentStateStore {
	if store == nil {
		return AgentStateStore{}
	}
	return AgentStateStore{store: store, db: store.Database()}
}

func (r AgentStateStore) Put(ctx context.Context, tenantID string, value agentmodel.AgentStateRecord) error {
	return r.PutBatch(ctx, tenantID, []agentmodel.AgentStateRecord{value})
}

func (r AgentStateStore) PutBatch(ctx context.Context, tenantID string, values []agentmodel.AgentStateRecord) (returnErr error) {
	tenant, err := normalizeTenantID(tenantID)
	if err != nil {
		return err
	}
	tenantID = tenant
	byKey := make(map[string]agentmodel.AgentStateRecord, len(values))
	order := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value.TenantID) != tenantID {
			return fmt.Errorf("agent state tenant %q does not match repository tenant %q", value.TenantID, tenantID)
		}
		key := strings.TrimSpace(value.Kind) + "\x00" + strings.TrimSpace(value.Key)
		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
		byKey[key] = value
	}
	if len(order) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "Agent state batch write", &returnErr)
	columns := []string{"kind", "state_key", "user_id", "role_key", "payload_json", "updated_at"}
	for start := 0; start < len(order); start += 50 {
		end := min(start+50, len(order))
		insert := query.NewTenantInsertBuilder(r.store.Renderer(), "_agent_runtime_states", tenantID).Columns(columns...)
		for _, key := range order[start:end] {
			value := byKey[key]
			insert.Values(strings.TrimSpace(value.Kind), strings.TrimSpace(value.Key), strings.TrimSpace(value.UserID), strings.TrimSpace(value.RoleKey), []byte(value.Payload), value.UpdatedAt)
		}
		insert, buildErr := r.store.Profile().ApplyUpsert(insert, []string{"tenant_id", "kind", "state_key"},
			query.AssignExpression("user_id", query.InsertedValue("user_id")),
			query.AssignExpression("role_key", query.InsertedValue("role_key")),
			query.AssignExpression("payload_json", query.InsertedValue("payload_json")),
			query.AssignExpression("updated_at", query.InsertedValue("updated_at")),
		)
		if buildErr != nil {
			return buildErr
		}
		statement, args, buildErr := insert.Build()
		if buildErr != nil {
			return buildErr
		}
		if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r AgentStateStore) CompareAndSwap(ctx context.Context, tenantID string, value agentmodel.AgentStateRecord, expectedUpdatedAt int64) (bool, error) {
	tenant, err := normalizeTenantID(tenantID)
	if err != nil {
		return false, err
	}
	tenantID = tenant
	if strings.TrimSpace(value.TenantID) != tenantID {
		return false, fmt.Errorf("agent state tenant %q does not match repository tenant %q", value.TenantID, tenantID)
	}
	statement, args, buildErr := query.NewTenantUpdateBuilder(r.store.Renderer(), "_agent_runtime_states", tenantID).
		Set("payload_json", []byte(value.Payload)).Set("updated_at", value.UpdatedAt).Where(query.And(
		query.Equal("kind", strings.TrimSpace(value.Kind)),
		query.Equal("state_key", strings.TrimSpace(value.Key)),
		query.Equal("updated_at", expectedUpdatedAt),
	)).Build()
	if buildErr != nil {
		return false, buildErr
	}
	result, err := r.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

func (r AgentStateStore) Get(ctx context.Context, tenantID, kind, key string) (agentmodel.AgentStateRecord, bool, error) {
	tenant, err := normalizeTenantID(tenantID)
	if err != nil {
		return agentmodel.AgentStateRecord{}, false, err
	}
	tenantID = tenant
	statement, args, buildErr := query.NewTenantSelectBuilder(r.store.Renderer(), "_agent_runtime_states", tenantID).
		Columns("tenant_id", "user_id", "role_key", "payload_json", "updated_at").Where(query.And(
		query.Equal("kind", strings.TrimSpace(kind)), query.Equal("state_key", strings.TrimSpace(key)),
	)).Limit(1).Build()
	if buildErr != nil {
		return agentmodel.AgentStateRecord{}, false, buildErr
	}
	value := agentmodel.AgentStateRecord{Kind: kind, Key: key}
	var payload []byte
	err = r.db.QueryRowContext(ctx, statement, args...).Scan(&value.TenantID, &value.UserID, &value.RoleKey, &payload, &value.UpdatedAt)
	if err == sql.ErrNoRows {
		return agentmodel.AgentStateRecord{}, false, nil
	}
	if err != nil {
		return agentmodel.AgentStateRecord{}, false, err
	}
	value.Payload = append(value.Payload[:0], payload...)
	return value, true, nil
}

func (r AgentStateStore) List(ctx context.Context, tenantID, kind, userID, roleKey string) ([]agentmodel.AgentStateRecord, error) {
	tenant, err := normalizeTenantID(tenantID)
	if err != nil {
		return nil, err
	}
	tenantID = tenant
	predicates := []query.Predicate{query.Equal("kind", strings.TrimSpace(kind))}
	for _, filter := range []struct{ column, value string }{{"user_id", userID}, {"role_key", roleKey}} {
		if strings.TrimSpace(filter.value) == "" {
			continue
		}
		predicates = append(predicates, query.Equal(filter.column, strings.TrimSpace(filter.value)))
	}
	statement, args, buildErr := query.NewTenantSelectBuilder(r.store.Renderer(), "_agent_runtime_states", tenantID).
		Columns("state_key", "tenant_id", "user_id", "role_key", "payload_json", "updated_at").
		Where(query.And(predicates...)).OrderBy(query.Descending("updated_at")).Build()
	if buildErr != nil {
		return nil, buildErr
	}
	rows, err := r.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	values := []agentmodel.AgentStateRecord{}
	for rows.Next() {
		value := agentmodel.AgentStateRecord{Kind: kind}
		var payload []byte
		if err := rows.Scan(&value.Key, &value.TenantID, &value.UserID, &value.RoleKey, &payload, &value.UpdatedAt); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		value.Payload = append(value.Payload[:0], payload...)
		values = append(values, value)
	}
	return values, errorsJoinClose(rows.Err(), rows)
}

func normalizeTenantID(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("Agent tenant is required")
	}
	return value, nil
}
