package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

type LifecycleStore struct{ store *Store }

func NewLifecycleStore(store *Store) LifecycleStore { return LifecycleStore{store: store} }

func (s LifecycleStore) ListLifecycleCandidates(ctx context.Context, tenantID string, queryValue agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error) {
	tenantID, err := normalizeTenantID(tenantID)
	if err != nil {
		return nil, err
	}
	type kindRetention struct {
		kind      string
		retention time.Duration
	}
	kinds := []kindRetention{}
	switch strings.TrimSpace(queryValue.PolicyKey) {
	case "agent.dialog.v1":
		kinds = []kindRetention{{"session", queryValue.Retention}, {"proposal", queryValue.Retention}}
	}
	result := []agentpersistence.LifecycleCandidate{}
	if strings.TrimSpace(queryValue.PolicyKey) == "agent.dialog.v1" {
		conversations, conversationErr := s.listConversationLifecycleCandidates(ctx, tenantID, queryValue)
		if conversationErr != nil {
			return nil, conversationErr
		}
		result = append(result, conversations...)
		if queryValue.Limit > 0 && len(result) >= queryValue.Limit {
			return result[:queryValue.Limit], nil
		}
	}
	for _, item := range kinds {
		builder := query.NewTenantSelectBuilder(s.store.Renderer(), "_agent_runtime_states", tenantID).
			Columns("state_key", "user_id", "role_key", "payload_json", "updated_at").
			Where(query.And(query.Equal("kind", item.kind), query.LessThanOrEqual("updated_at", queryValue.Now.Add(-item.retention).UTC().UnixNano()))).
			OrderBy(query.Ascending("updated_at"), query.Ascending("state_key"))
		statement, args, buildErr := builder.Build()
		if buildErr != nil {
			return nil, buildErr
		}
		rows, queryErr := s.store.Database().QueryContext(ctx, statement, args...)
		if queryErr != nil {
			return nil, queryErr
		}
		for rows.Next() {
			value := agentstate.AgentStateRecord{TenantID: tenantID, Kind: item.kind}
			var payload []byte
			if scanErr := rows.Scan(&value.Key, &value.UserID, &value.RoleKey, &payload, &value.UpdatedAt); scanErr != nil {
				return nil, errorsJoinClose(scanErr, rows)
			}
			value.Payload = payload
			if !agentLifecycleEligible(value.Kind, payload) {
				continue
			}
			result = append(result, agentpersistence.LifecycleCandidate{State: value, ResourceType: "agent.state", ResourceID: value.Kind + ":" + value.Key, UpdatedAt: time.Unix(0, value.UpdatedAt).UTC(), Payload: append(json.RawMessage(nil), payload...)})
			if queryValue.Limit > 0 && len(result) >= queryValue.Limit {
				if closeErr := rows.Close(); closeErr != nil {
					return nil, closeErr
				}
				return result, nil
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return nil, errorsJoinClose(rowsErr, rows)
		}
		if closeErr := rows.Close(); closeErr != nil {
			return nil, closeErr
		}
	}
	return result, nil
}

func agentLifecycleEligible(kind string, payload []byte) bool {
	var value map[string]any
	if unmarshalDurableJSON(payload, &value) != nil {
		return false
	}
	switch kind {
	case "session":
		archived, _ := value["archived"].(bool)
		return archived
	case "proposal":
		status := strings.ToLower(strings.TrimSpace(fmt.Sprint(value["status"])))
		return status != "" && status != "draft" && status != "pending" && status != "open"
	default:
		return false
	}
}
