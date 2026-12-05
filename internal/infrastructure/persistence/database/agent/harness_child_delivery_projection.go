package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type harnessChildDeliveryProjectionHandler struct{ store *Store }

func (harnessChildDeliveryProjectionHandler) HandlerKey() string {
	return harness.ChildDeliveryProjectionHandlerKey
}

// ApplyHarnessProjections acknowledges every supplied delivery with one CASE
// update. Each row is fenced by parent/child identity, exact child revision and
// terminal commit digest, so a stale or fabricated in-memory notification
// cannot consume a durable result.
func (handler harnessChildDeliveryProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || len(mutations) == 0 {
		return harness.ErrCommitInvalid
	}
	matches := make([]query.Predicate, 0, len(mutations))
	parentRevisions := make([]int64, 0, len(mutations))
	deliveredAt := make([]int64, 0, len(mutations))
	seen := make(map[string]bool)
	for _, mutation := range mutations {
		if mutation.HandlerKey != harness.ChildDeliveryProjectionHandlerKey || mutation.Payload.Contract() != harness.ChildDeliveryProjectionContract || mutation.Payload.Version() != 1 {
			return harness.ErrCommitInvalid
		}
		var settlement harness.ChildDeliverySettlement
		if err := json.Unmarshal(mutation.Payload.Payload(), &settlement); err != nil {
			return fmt.Errorf("decode child delivery settlement: %w", err)
		}
		if !settlement.Valid() {
			return harness.ErrCommitInvalid
		}
		for _, delivery := range settlement.Deliveries {
			key := settlement.ParentNamespace + "\x00" + settlement.ParentScopeKey + "\x00" + string(settlement.ParentRunID) + "\x00" +
				delivery.Namespace + "\x00" + delivery.ScopeKey + "\x00" + string(delivery.RunID)
			if seen[key] {
				return harness.ErrCommitInvalid
			}
			seen[key] = true
			matches = append(matches, query.And(
				query.Equal("parent_namespace", settlement.ParentNamespace), query.Equal("parent_scope_key", settlement.ParentScopeKey), query.Equal("parent_run_id", string(settlement.ParentRunID)),
				query.Equal("child_namespace", delivery.Namespace), query.Equal("child_scope_key", delivery.ScopeKey), query.Equal("child_run_id", string(delivery.RunID)),
				query.Equal("child_revision", int64(delivery.Revision)), query.Equal("child_commit_digest", string(delivery.CommitDigest)), query.Equal("delivery_status", "pending"),
			))
			parentRevisions = append(parentRevisions, int64(settlement.ParentRevision))
			deliveredAt = append(deliveredAt, settlement.DeliveredAt)
		}
	}
	if len(matches) == 0 || len(matches) != len(parentRevisions) || len(matches) != len(deliveredAt) {
		return harness.ErrCommitInvalid
	}
	revisionCase := query.CaseWhen(matches[0], parentRevisions[0])
	deliveredCase := query.CaseWhen(matches[0], deliveredAt[0])
	for index := 1; index < len(matches); index++ {
		revisionCase.When(matches[index], parentRevisions[index])
		deliveredCase.When(matches[index], deliveredAt[index])
	}
	statement, args, err := query.NewUpdateBuilder(handler.store.Renderer(), harnessChildResultTable).
		Set("delivery_status", "delivered").Set("delivery_attempts", int64(1)).
		SetExpression("delivered_parent_revision", revisionCase.Else(query.Column("delivered_parent_revision"))).
		SetExpression("delivered_at", deliveredCase.Else(query.Column("delivered_at"))).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build child delivery settlement update: %w", err)
	}
	result, err := executor.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("settle child deliveries: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read child delivery settlement count: %w", err)
	}
	if rows != int64(len(matches)) {
		return harness.ErrRevisionConflict
	}
	return nil
}
