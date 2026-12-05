package agent

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/domainry/domainry-orm/query"
)

// ConversationRunInterruptions returns probes whose durable lease is no longer
// the exact running lease observed by the caller. Missing rows are interrupted:
// a locally executing provider must never outlive deletion or ownership loss.
func (s *ConversationStore) ConversationRunInterruptions(ctx context.Context, runtimeID string, owners map[string]string, fences map[string]int64) ([]string, error) {
	runtimeID = strings.TrimSpace(runtimeID)
	if runtimeID == "" || len(fences) > 256 || len(owners) != len(fences) {
		return nil, conversationError("bad_request", "claim_invalid")
	}
	if len(fences) == 0 {
		return []string{}, nil
	}
	values := make([]any, 0, len(fences))
	interrupted := make(map[string]bool, len(fences))
	for id, fence := range fences {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(owners[id]) == "" || fence < 1 {
			return nil, conversationError("bad_request", "claim_invalid")
		}
		values = append(values, id)
		interrupted[id] = true
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("run_id", "status", "lease_owner", "fencing_token", "lease_expires_at").
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", runtimeID), query.In("run_id", values...))).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	for rows.Next() {
		var id, status, owner string
		var fence, expires int64
		if err = rows.Scan(&id, &status, &owner, &fence, &expires); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if expected, ok := fences[id]; ok && status == "running" && owner == owners[id] && fence == expected && expires > now {
			delete(interrupted, id)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(interrupted))
	for id := range interrupted {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}
