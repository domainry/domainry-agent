package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type conversationModelMemoryProjectionHandler struct{ store *ConversationStore }

func (conversationModelMemoryProjectionHandler) HandlerKey() string {
	return enterpriseconversation.ModelMemoryProjectionHandlerKey
}

type scopedModelMemoryStartItem struct {
	scope enterpriseconversation.ModelMemoryProjectionScope
	item  enterpriseconversation.ModelMemoryStartItem
}

type scopedModelMemorySettleItem struct {
	scope enterpriseconversation.ModelMemoryProjectionScope
	item  enterpriseconversation.ModelMemorySettleItem
}

func (handler conversationModelMemoryProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || handler.store.store == nil || len(mutations) == 0 || len(mutations) > 500 {
		return fmt.Errorf("Conversation model-Memory projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("Conversation model-Memory projection requires the Harness SQL transaction")
	}
	starts := make([]scopedModelMemoryStartItem, 0, len(mutations))
	settlements := make([]scopedModelMemorySettleItem, 0, len(mutations))
	for _, mutation := range mutations {
		if mutation.HandlerKey != enterpriseconversation.ModelMemoryProjectionHandlerKey || mutation.Payload.Version() != 1 {
			return fmt.Errorf("Conversation model-Memory projection contract is invalid")
		}
		switch mutation.Payload.Contract() {
		case enterpriseconversation.ModelMemoryStartProjectionContract:
			var projection enterpriseconversation.ModelMemoryStartProjection
			if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
				return fmt.Errorf("decode Conversation model-Memory start projection: %w", err)
			}
			if !projection.Valid() {
				return fmt.Errorf("Conversation model-Memory start projection is invalid")
			}
			for _, item := range projection.Items {
				starts = append(starts, scopedModelMemoryStartItem{scope: projection.Scope, item: item})
			}
		case enterpriseconversation.ModelMemorySettleProjectionContract:
			var projection enterpriseconversation.ModelMemorySettleProjection
			if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
				return fmt.Errorf("decode Conversation model-Memory settle projection: %w", err)
			}
			if !projection.Valid() {
				return fmt.Errorf("Conversation model-Memory settle projection is invalid")
			}
			for _, item := range projection.Items {
				settlements = append(settlements, scopedModelMemorySettleItem{scope: projection.Scope, item: item})
			}
		default:
			return fmt.Errorf("Conversation model-Memory projection contract is invalid")
		}
	}
	if len(starts) > 0 {
		if err := handler.store.startConversationModelMemoryBatch(ctx, tx, starts); err != nil {
			return fmt.Errorf("project Conversation model-Memory start batch: %w", err)
		}
	}
	if len(settlements) > 0 {
		if err := handler.store.settleConversationModelMemoryBatch(ctx, tx, settlements); err != nil {
			return fmt.Errorf("project Conversation model-Memory settlement batch: %w", err)
		}
	}
	return nil
}

func modelMemoryEffectMatch(scope enterpriseconversation.ModelMemoryProjectionScope, item enterpriseconversation.ModelMemoryStartItem) query.Predicate {
	return query.And(
		query.Equal("run_namespace", enterpriseconversation.RunNamespace),
		query.Equal("scope_key", enterpriseconversation.RunScopeKey(scope.Authority, scope.ConversationID)),
		query.Equal("run_id", scope.RunID), query.Equal("effect_id", string(item.EffectID)),
		query.Equal("operation_present", true), query.Equal("operation_scope", "conversation.model"),
		query.Equal("operation_run_attempt", int64(item.RunAttempt)), query.Equal("operation_step", int64(item.Step)),
		query.Equal("operation_attempt", int64(item.ModelAttempt)),
	)
}

func modelMemoryStartCase(column string, items []scopedModelMemoryStartItem, value func(scopedModelMemoryStartItem) any) query.Expression {
	first := modelMemoryEffectMatch(items[0].scope, items[0].item)
	result := query.CaseWhen(first, value(items[0]))
	for _, item := range items[1:] {
		result.When(modelMemoryEffectMatch(item.scope, item.item), value(item))
	}
	return result.Else(query.Column(column))
}

func modelMemorySettleCase(column string, items []scopedModelMemorySettleItem, value func(scopedModelMemorySettleItem) any) query.Expression {
	first := modelMemoryEffectMatch(items[0].scope, items[0].item.ModelMemoryStartItem)
	result := query.CaseWhen(first, value(items[0]))
	for _, item := range items[1:] {
		result.When(modelMemoryEffectMatch(item.scope, item.item.ModelMemoryStartItem), value(item))
	}
	return result.Else(query.Column(column))
}

func (s *ConversationStore) startConversationModelMemoryBatch(ctx context.Context, tx *sql.Tx, items []scopedModelMemoryStartItem) error {
	if s == nil || s.store == nil || tx == nil || len(items) == 0 || len(items) > 500 {
		return fmt.Errorf("Conversation model-Memory start batch is invalid")
	}
	matches := make([]query.Predicate, len(items))
	for index, item := range items {
		matches[index] = modelMemoryEffectMatch(item.scope, item.item)
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), harnessRunEffectTable).
		SetExpression("memory_context_present", modelMemoryStartCase("memory_context_present", items, func(scopedModelMemoryStartItem) any { return true })).
		SetExpression("memory_selected_count", modelMemoryStartCase("memory_selected_count", items, func(item scopedModelMemoryStartItem) any { return int64(item.item.SelectedCount) })).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation model-Memory start update: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("execute Conversation model-Memory start update: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect Conversation model-Memory start update: %w", err)
	}
	if affected != int64(len(items)) {
		return fmt.Errorf("Conversation model-Memory start updated %d of %d Effects", affected, len(items))
	}
	return nil
}

func (s *ConversationStore) settleConversationModelMemoryBatch(ctx context.Context, tx *sql.Tx, items []scopedModelMemorySettleItem) error {
	if s == nil || s.store == nil || tx == nil || len(items) == 0 || len(items) > 500 {
		return fmt.Errorf("Conversation model-Memory settlement batch is invalid")
	}
	matches := make([]query.Predicate, len(items))
	for index, item := range items {
		matches[index] = modelMemoryEffectMatch(item.scope, item.item.ModelMemoryStartItem)
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), harnessRunEffectTable).
		SetExpression("memory_selected_tokens_known", modelMemorySettleCase("memory_selected_tokens_known", items, func(item scopedModelMemorySettleItem) any { return item.item.Tokens != nil })).
		SetExpression("memory_selected_tokens", modelMemorySettleCase("memory_selected_tokens", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return int64(0)
			}
			return item.item.Tokens.SelectedTokens
		})).
		SetExpression("memory_model_provider", modelMemorySettleCase("memory_model_provider", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.ModelIdentity.Provider
		})).
		SetExpression("memory_model_protocol", modelMemorySettleCase("memory_model_protocol", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.ModelIdentity.Protocol
		})).
		SetExpression("memory_model_name", modelMemorySettleCase("memory_model_name", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.ModelIdentity.Model
		})).
		SetExpression("memory_model_fingerprint", modelMemorySettleCase("memory_model_fingerprint", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.ModelIdentity.Fingerprint
		})).
		SetExpression("memory_tokenizer_identity", modelMemorySettleCase("memory_tokenizer_identity", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.TokenizerIdentity
		})).
		SetExpression("memory_tokenizer_version", modelMemorySettleCase("memory_tokenizer_version", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return item.item.Tokens.TokenizerVersion
		})).
		SetExpression("memory_full_provider_digest", modelMemorySettleCase("memory_full_provider_digest", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return string(item.item.Tokens.FullProviderDigest)
		})).
		SetExpression("memory_baseline_provider_digest", modelMemorySettleCase("memory_baseline_provider_digest", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return nil
			}
			return string(item.item.Tokens.BaselineProviderDigest)
		})).
		SetExpression("memory_full_tokens", modelMemorySettleCase("memory_full_tokens", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return int64(0)
			}
			return item.item.Tokens.FullTokens
		})).
		SetExpression("memory_baseline_tokens", modelMemorySettleCase("memory_baseline_tokens", items, func(item scopedModelMemorySettleItem) any {
			if item.item.Tokens == nil {
				return int64(0)
			}
			return item.item.Tokens.BaselineTokens
		})).
		SetExpression("memory_adoption_known", modelMemorySettleCase("memory_adoption_known", items, func(item scopedModelMemorySettleItem) any { return item.item.AdoptionKnown })).
		SetExpression("memory_adopted_count", modelMemorySettleCase("memory_adopted_count", items, func(item scopedModelMemorySettleItem) any { return int64(len(item.item.Adoptions)) })).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation model-Memory settlement update: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("execute Conversation model-Memory settlement update: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect Conversation model-Memory settlement update: %w", err)
	}
	if affected != int64(len(items)) {
		return fmt.Errorf("Conversation model-Memory settlement updated %d of %d Effects", affected, len(items))
	}
	return s.insertConversationModelMemoryAdoptions(ctx, tx, items)
}

func (s *ConversationStore) insertConversationModelMemoryAdoptions(ctx context.Context, tx *sql.Tx, items []scopedModelMemorySettleItem) error {
	count := 0
	for _, item := range items {
		count += len(item.item.Adoptions)
	}
	if count == 0 {
		return nil
	}
	builder := query.NewInsertBuilder(s.store.Renderer(), agentConversationMemoryAdoptionTable).Columns(
		"run_namespace", "scope_key", "owner_key", "conversation_id", "run_id", "effect_id", "run_attempt", "step_no", "model_attempt",
		"provider_key", "memory_id", "memory_revision", "content_hash", "result_digest",
	)
	for _, scoped := range items {
		for _, receipt := range scoped.item.Adoptions {
			builder.Values(
				enterpriseconversation.RunNamespace, enterpriseconversation.RunScopeKey(scoped.scope.Authority, scoped.scope.ConversationID), conversationOwner(scoped.scope.Authority),
				scoped.scope.ConversationID, scoped.scope.RunID, string(scoped.item.EffectID), int64(scoped.item.RunAttempt), int64(scoped.item.Step), int64(scoped.item.ModelAttempt),
				receipt.ProviderKey, receipt.MemoryID, receipt.Revision, receipt.ContentHash, string(receipt.ResultDigest),
			)
		}
	}
	statement, args, err := builder.Build()
	if err != nil {
		return fmt.Errorf("build Conversation model-Memory adoption insert: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("insert Conversation model-Memory adoption receipts: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect Conversation model-Memory adoption insert: %w", err)
	}
	if affected != int64(count) {
		return fmt.Errorf("Conversation model-Memory adoption inserted %d of %d receipts", affected, count)
	}
	return nil
}
