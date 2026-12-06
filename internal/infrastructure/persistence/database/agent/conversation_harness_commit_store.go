package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type conversationTerminalProjectionHandler struct {
	store *ConversationStore
}

type conversationToolProjectionHandler struct {
	store *ConversationStore
}

type conversationInteractionProjectionHandler struct {
	store *ConversationStore
}

type conversationRunLifecycleProjectionHandler struct {
	store *ConversationStore
}

func (conversationRunLifecycleProjectionHandler) HandlerKey() string {
	return enterpriseconversation.RunLifecycleProjectionHandlerKey
}

func (handler conversationRunLifecycleProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || len(mutations) != 1 {
		return fmt.Errorf("conversation Run lifecycle projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("conversation Run lifecycle projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseconversation.RunLifecycleProjectionHandlerKey || mutation.Payload.Contract() != enterpriseconversation.RunCancelProjectionContract || mutation.Payload.Version() != 1 {
		return fmt.Errorf("conversation Run lifecycle projection contract is invalid")
	}
	var projection enterpriseconversation.RunCancelProjection
	if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
		return fmt.Errorf("decode conversation Run cancellation projection: %w", err)
	}
	if !projection.Valid() {
		return fmt.Errorf("conversation Run cancellation projection is invalid")
	}
	_, err := handler.store.transitionRun(ctx, tx, projection.ConversationID, projection.RunID, projection.Actor, false)
	return err
}

func (conversationInteractionProjectionHandler) HandlerKey() string {
	return enterpriseconversation.InteractionProjectionHandlerKey
}

func (handler conversationInteractionProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || len(mutations) == 0 || len(mutations) > 500 {
		return fmt.Errorf("conversation Interaction projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("conversation Interaction projection requires the Harness SQL transaction")
	}
	expirations := make([]enterpriseconversation.InteractionExpireProjection, len(mutations))
	allExpirations := true
	for index, mutation := range mutations {
		if mutation.HandlerKey != enterpriseconversation.InteractionProjectionHandlerKey || mutation.Payload.Version() != 1 {
			return fmt.Errorf("conversation Interaction projection contract is invalid")
		}
		if mutation.Payload.Contract() != enterpriseconversation.InteractionExpireProjectionContract {
			allExpirations = false
			continue
		}
		if err := json.Unmarshal(mutation.Payload.Payload(), &expirations[index]); err != nil {
			return fmt.Errorf("decode conversation Interaction expiry projection at index %d: %w", index, err)
		}
		if !expirations[index].Valid() {
			return fmt.Errorf("conversation Interaction expiry projection at index %d is invalid", index)
		}
	}
	if allExpirations {
		return handler.store.expireProjectedInteractions(ctx, tx, expirations)
	}
	if len(mutations) != 1 {
		return fmt.Errorf("conversation Interaction projection batch mixes incompatible contracts")
	}
	mutation := mutations[0]
	switch mutation.Payload.Contract() {
	case enterpriseconversation.InteractionWaitProjectionContract:
		var projection enterpriseconversation.InteractionWaitProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Interaction wait projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Interaction wait projection is invalid")
		}
		claim := agentpersistence.ConversationClaim{
			Authority: projection.Scope.Authority,
			Run:       conversationRunIdentity(projection.Scope.RunID, projection.Scope.ConversationID),
			Owner:     projection.Scope.LeaseOwner,
			Fence:     projection.Scope.Fence,
		}
		_, err := handler.store.waitExecution(ctx, tx, claim, agentpersistence.ConversationWait{
			OperationCallIDs: append([]string(nil), projection.OperationCallIDs...), Step: projection.Step, CallID: projection.CallID,
			Kind: projection.Kind, Question: projection.Question, AttentionKey: projection.AttentionKey, AttentionScope: projection.AttentionScope,
			Choices: append([]string(nil), projection.Choices...),
			TTL:     time.Duration(projection.TTLMillis) * time.Millisecond,
		})
		return err
	case enterpriseconversation.InteractionRespondProjectionContract:
		var projection enterpriseconversation.InteractionRespondProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Interaction response projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Interaction response projection is invalid")
		}
		_, err := handler.store.respondExecution(ctx, tx, projection.Scope.ConversationID, projection.Scope.RunID, projection.Response, projection.Actor)
		return err
	case enterpriseconversation.InteractionResumeProjectionContract:
		var projection enterpriseconversation.InteractionResumeProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Interaction resume projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Interaction resume projection is invalid")
		}
		_, err := handler.store.transitionRun(ctx, tx, projection.Scope.ConversationID, projection.Scope.RunID, projection.Actor, true)
		return err
	case enterpriseconversation.InteractionCancelProjectionContract:
		var projection enterpriseconversation.InteractionCancelProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Interaction cancel projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Interaction cancel projection is invalid")
		}
		_, err := handler.store.transitionRun(ctx, tx, projection.Scope.ConversationID, projection.Scope.RunID, projection.Actor, false)
		return err
	default:
		return fmt.Errorf("conversation Interaction projection contract is invalid")
	}
}

func (conversationToolProjectionHandler) HandlerKey() string {
	return enterpriseconversation.ToolProjectionHandlerKey
}

func (handler conversationToolProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || len(mutations) != 1 {
		return fmt.Errorf("conversation Tool projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("conversation Tool projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseconversation.ToolProjectionHandlerKey || mutation.Payload.Version() != 1 {
		return fmt.Errorf("conversation Tool projection contract is invalid")
	}
	switch mutation.Payload.Contract() {
	case enterpriseconversation.ToolStartProjectionContract:
		var projection enterpriseconversation.ToolStartProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Tool start projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Tool start projection is invalid")
		}
		return handler.store.startConversationToolBatch(ctx, tx, projection)
	case enterpriseconversation.ToolSettleProjectionContract:
		var projection enterpriseconversation.ToolSettleProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode conversation Tool settle projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("conversation Tool settle projection is invalid")
		}
		return handler.store.settleConversationToolBatch(ctx, tx, projection)
	default:
		return fmt.Errorf("conversation Tool projection contract is invalid")
	}
}

func (conversationTerminalProjectionHandler) HandlerKey() string {
	return enterpriseconversation.TerminalProjectionHandlerKey
}

func (handler conversationTerminalProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || len(mutations) != 1 {
		return fmt.Errorf("conversation terminal projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("conversation terminal projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseconversation.TerminalProjectionHandlerKey || mutation.Payload.Contract() != enterpriseconversation.TerminalProjectionContract || mutation.Payload.Version() != 1 {
		return fmt.Errorf("conversation terminal projection contract is invalid")
	}
	var projection enterpriseconversation.TerminalProjection
	if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
		return fmt.Errorf("decode conversation terminal projection: %w", err)
	}
	if !projection.Valid() {
		return fmt.Errorf("conversation terminal projection is invalid")
	}
	claim := agentpersistence.ConversationClaim{
		Authority: projection.Authority,
		Run:       conversationRunIdentity(projection.RunID, projection.ConversationID),
		Owner:     projection.LeaseOwner,
		Fence:     projection.Fence,
	}
	return handler.store.finishConversationRun(ctx, tx, claim, projection.Result, projection.ErrorCode)
}

func conversationRunIdentity(runID, conversationID string) agentsdk.ConversationRun {
	return agentsdk.ConversationRun{ID: runID, ConversationID: conversationID}
}

// ConversationHarnessProjectionHandlers returns the complete Enterprise
// projector set for explicit Assembly registration. Keeping this separate from
// NewConversationStore prevents a persistence constructor from silently
// selecting business projection behavior.
func ConversationHarnessProjectionHandlers(store *ConversationStore) ([]HarnessProjectionHandler, error) {
	if store == nil || store.store == nil {
		return nil, errors.New("conversation projection store is unavailable")
	}
	return []HarnessProjectionHandler{
		conversationTerminalProjectionHandler{store: store},
		conversationToolProjectionHandler{store: store},
		conversationInteractionProjectionHandler{store: store},
		conversationRunLifecycleProjectionHandler{store: store},
		conversationWorkBudgetProjectionHandler{store: store},
		conversationModelMemoryProjectionHandler{store: store},
	}, nil
}

func (s *ConversationStore) CommitDecision(ctx context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if s == nil || s.harnessCommits == nil {
		return harness.CommitReceipt{}, errors.New("conversation Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return harness.CommitReceipt{}, fmt.Errorf("initialize conversation Harness commit store: %w", s.harnessCommitErr)
	}
	if request.RunNamespace != enterpriseconversation.RunNamespace {
		return harness.CommitReceipt{}, harness.ErrCommitInvalid
	}
	return s.harnessCommits.CommitDecision(ctx, request)
}

func (s *ConversationStore) LoadCommittedState(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if s == nil || s.harnessCommits == nil {
		return harness.CommittedState{}, false, errors.New("conversation Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return harness.CommittedState{}, false, fmt.Errorf("initialize conversation Harness commit store: %w", s.harnessCommitErr)
	}
	if runNamespace != enterpriseconversation.RunNamespace {
		return harness.CommittedState{}, false, harness.ErrCommitInvalid
	}
	return s.harnessCommits.LoadCommittedState(ctx, runNamespace, scopeKey, runID)
}

func (s *ConversationStore) LoadPreparedEffects(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	if s == nil || s.harnessCommits == nil {
		return nil, errors.New("conversation Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return nil, fmt.Errorf("initialize conversation Harness commit store: %w", s.harnessCommitErr)
	}
	if runNamespace != enterpriseconversation.RunNamespace {
		return nil, harness.ErrCommitInvalid
	}
	return s.harnessCommits.LoadPreparedEffects(ctx, runNamespace, scopeKey, runID, effectIDs)
}

var _ harnessports.CommitDecisionStore = (*ConversationStore)(nil)
var _ harnessports.PreparedEffectStore = (*ConversationStore)(nil)
