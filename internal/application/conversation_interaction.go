package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	workerplatform "github.com/domainry/domainry-foundation/worker"
)

var errConversationWaiting = errors.New("conversation execution is durably waiting")

type conversationInteractionWaitError struct {
	projection enterpriseconversation.InteractionWaitProjection
}

func (err *conversationInteractionWaitError) Error() string { return errConversationWaiting.Error() }
func (err *conversationInteractionWaitError) Unwrap() error { return errConversationWaiting }

func (s *conversationExecutionUseCases) waitConversation(ctx context.Context, session *execution.RunSession, claim persistence.ConversationClaim, wait persistence.ConversationWait) error {
	if session == nil {
		return fmt.Errorf("conversation Interaction requires a Run Kernel session")
	}
	if s.repositoryCapabilities().execution.interactions == nil {
		return conversationFailure("unavailable", "interaction_unavailable")
	}
	if wait.Kind != "reconciliation" {
		if _, ok := s.options.ToolHost.(agentsdk.ConversationInteractionAuthorizer); !ok {
			return conversationFailure("unavailable", "interaction_unavailable")
		}
		wait.TTL = s.options.InteractionTTL
	}
	projection := enterpriseconversation.InteractionWaitProjection{
		Scope: enterpriseconversation.InteractionProjectionScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence,
		},
		Step: wait.Step, CallID: wait.CallID, Kind: wait.Kind, Question: wait.Question,
		AttentionKey: wait.AttentionKey, AttentionScope: wait.AttentionScope,
		Choices: append([]string(nil), wait.Choices...), OperationCallIDs: append([]string(nil), wait.OperationCallIDs...), TTLMillis: wait.TTL.Milliseconds(),
	}
	mutation, err := conversationInteractionWaitMutation(projection)
	if err != nil {
		return err
	}
	waitHandler, found := s.interactionRegistry.ResolveWait(wait.Kind)
	if !found {
		return fmt.Errorf("conversation Interaction kind %q is not registered", wait.Kind)
	}
	reason := waitHandler.WaitState()
	if reason == harness.WaitStateReconciliation {
		if session.State().Status() == harness.RunStateRunning {
			for _, effect := range session.State().Effects() {
				if effect.State() == harness.EffectStateExecuting || effect.State() == harness.EffectStateCompensating {
					// An executing Effect cannot issue a second Kernel Decision before
					// its settlement. Carry the immutable wait projection through the
					// typed error so settlement commits both facts together.
					return &conversationInteractionWaitError{projection: projection}
				}
			}
			if _, err = session.Wait(ctx, reason, execution.DecisionParticipants{Projections: []harness.ProjectionMutation{mutation}}); err != nil {
				return fmt.Errorf("commit conversation reconciliation wait: %w", err)
			}
			s.signalConversationFollowUps()
			return errConversationWaiting
		}
		if session.State().Status() != harness.RunStateWaiting || session.State().Wait() != harness.WaitStateReconciliation {
			return fmt.Errorf("conversation reconciliation wait was not committed with its uncertain Effect settlement")
		}
		// The Effect settlement compiler attaches this same product projection to
		// the EffectsSettled Decision. Reaching this point means both Kernel and
		// Interaction row are already durable; do not emit a second Decision.
		_ = mutation
		s.signalConversationFollowUps()
		return errConversationWaiting
	}
	if _, err = session.Wait(ctx, reason, execution.DecisionParticipants{Projections: []harness.ProjectionMutation{mutation}}); err != nil {
		return fmt.Errorf("commit conversation Interaction wait: %w", err)
	}
	s.signalConversationFollowUps()
	return errConversationWaiting
}

func conversationInteractionWaitMutation(projection enterpriseconversation.InteractionWaitProjection) (harness.ProjectionMutation, error) {
	if !projection.Valid() {
		return harness.ProjectionMutation{}, fmt.Errorf("conversation Interaction wait projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionWaitProjectionContract, 1, projection)
	if err != nil {
		return harness.ProjectionMutation{}, fmt.Errorf("freeze conversation Interaction wait projection: %w", err)
	}
	return harness.ProjectionMutation{
		HandlerKey:     enterpriseconversation.InteractionProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":interaction:wait:" + string(payload.Digest()), Payload: payload,
	}, nil
}

func (s *conversationExecutionUseCases) toolInteraction(ctx context.Context, claim persistence.ConversationClaim, step int, call agentsdk.ConversationToolCall, definition agentsdk.ConversationToolDefinition, kind string) (persistence.ConversationInteractionRecord, bool, error) {
	repo := s.repositoryCapabilities().execution.interactions
	if repo == nil {
		return persistence.ConversationInteractionRecord{}, false, nil
	}
	if kind != "confirmation" && kind != "input" {
		return persistence.ConversationInteractionRecord{}, false, conversationFailure("bad_request", "interaction_invalid")
	}
	record, found, err := repo.ExecutionInteraction(ctx, claim, step, call.ID, kind)
	if err != nil || !found {
		return record, found, err
	}
	i := record.Interaction
	argumentsHash, hashErr := conversationJSONStringDigest(call.Arguments)
	if hashErr != nil {
		return record, found, fmt.Errorf("hash Conversation Interaction arguments: %w", hashErr)
	}
	if i.Tool != definition.Key || i.ToolVersion != definition.Version || i.ActionKey != definition.ActionKey || i.ArgumentsHash != argumentsHash || i.DefinitionHash != conversationToolDefinitionDigest(definition) {
		return record, found, conversationFailure("conflict", "tool_changed")
	}
	if i.Status == "rejected" || i.Status == "cancelled" || i.Status == "expired" {
		return record, found, conversationFailure("conflict", "interaction_closed")
	}
	return record, found, nil
}

func confirmationReceipt(i agentsdk.ConversationInteraction, a agentsdk.ConversationAuthority) *agentsdk.ConversationConfirmation {
	if i.Kind != "confirmation" || i.Status != "approved" || i.RespondedBy != a.UserID || i.RespondedAt == nil {
		return nil
	}
	return &agentsdk.ConversationConfirmation{ID: i.ID, UserID: i.RespondedBy, ActionKey: i.ActionKey, ToolVersion: i.ToolVersion, ArgumentsHash: i.ArgumentsHash, ApprovedAt: *i.RespondedAt}
}

func (s *conversationExecutionUseCases) Respond(ctx context.Context, id, runID string, response agentsdk.ConversationInteractionResponse, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}

	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if response.Scope != "" && (response.Scope != "listed_operations" || response.Decision != "approve") {
		return agentsdk.ConversationRun{}, conversationFailure("bad_request", "interaction_scope_invalid")
	}
	if !conversationKey(response.InteractionID) || !conversationKey(response.ClientID) || response.ExpectedRevision < 1 || !conversationText(response.Answer, min(s.options.MaxInputBytes, 16384), false) || response.Decision != "answer" && response.Decision != "approve" && response.Decision != "reject" {
		return agentsdk.ConversationRun{}, conversationFailure("bad_request", "interaction_response_invalid")
	}
	repo := s.repositoryCapabilities().execution.interactions
	authorizer, authorized := s.options.ToolHost.(agentsdk.ConversationInteractionAuthorizer)
	if repo == nil || !authorized {
		return agentsdk.ConversationRun{}, conversationFailure("unavailable", "interaction_unavailable")
	}
	run, err := s.repo.Run(ctx, id, runID, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if run.Interaction == nil {
		return agentsdk.ConversationRun{}, conversationFailure("not_found", "interaction_not_found")
	}
	// The repository resolves the exact response ID, including duplicate
	// responses to an earlier step. Policy never comes from the response body.
	authCtx, cancel := s.externalCallContext(ctx, 5*time.Second)
	auth, err := authorizer.AuthorizeConversationInteraction(authCtx, a, *run.Interaction)
	authCtxErr := authCtx.Err()
	cancel()
	if authCtxErr != nil && ctx.Err() == nil {
		return agentsdk.ConversationRun{}, conversationFailure("unavailable", "interaction_authorization_timeout")
	}
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if !auth.Granted {
		return agentsdk.ConversationRun{}, conversationFailure("forbidden", "interaction_access_denied")
	}
	if run.Interaction.ID == response.InteractionID && run.Interaction.Status == "pending" && response.Decision != "reject" {
		i := run.Interaction
		if response.Scope == "listed_operations" {
			if err := s.authorizeListedOperations(ctx, *i, a); err != nil {
				return agentsdk.ConversationRun{}, err
			}
		}
		_, tools, err := s.executionCatalog(ctx, a)
		if err != nil {
			return agentsdk.ConversationRun{}, err
		}
		tool, exists := tools[i.Tool]
		if !exists {
			return agentsdk.ConversationRun{}, conversationFailure("forbidden", "tool_access_denied")
		}
		argumentsHash, hashErr := conversationJSONStringDigest(i.Arguments)
		if hashErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("hash Conversation Interaction response arguments: %w", hashErr)
		}
		if conversationToolDefinitionDigest(tool.definition) != i.DefinitionHash || argumentsHash != i.ArgumentsHash {
			return agentsdk.ConversationRun{}, conversationFailure("conflict", "tool_changed")
		}
		auth, err := s.authorizeConversationTool(ctx, s.options.ToolHost, agentsdk.ConversationToolRequest{Authority: a, ConversationID: id, RunID: runID, Step: i.Step, Call: agentsdk.ConversationToolCall{ID: i.CallID, Name: i.Tool, Arguments: i.Arguments}, Definition: tool.definition})
		if err != nil {
			return agentsdk.ConversationRun{}, err
		}
		if !auth.Granted {
			return agentsdk.ConversationRun{}, conversationFailure("forbidden", "tool_access_denied")
		}
	}
	if response.Decision != "reject" {
		if err := s.authorizeConversationExecution(ctx, id, runID, "respond", a); err != nil {
			return agentsdk.ConversationRun{}, err
		}
	}
	if run.Interaction.ID != response.InteractionID {
		// This targets an earlier Interaction. Resolve only its immutable receipt;
		// a duplicate must never resume the Run's current wait.
		return repo.RespondExecution(ctx, id, runID, response, a)
	}
	if run.Interaction.Status != "pending" {
		// Exact duplicate responses are reads of the already committed receipt;
		// they must not emit a second Kernel transition or append a message.
		return repo.RespondExecution(ctx, id, runID, response, a)
	}
	session, err := s.openCurrentConversationInteractionSession(ctx, a, id, runID)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	waitHandler, registered := s.interactionRegistry.ResolveWait(run.Interaction.Kind)
	if !registered || session.State().Status() != harness.RunStateWaiting || session.State().Wait() != waitHandler.WaitState() {
		duplicate, duplicateErr := repo.RespondExecution(ctx, id, runID, response, a)
		if duplicateErr == nil {
			return duplicate, nil
		}
		return agentsdk.ConversationRun{}, errors.Join(conversationFailure("conflict", "interaction_state_changed"), duplicateErr)
	}
	reason := waitHandler.WaitState()
	projection := enterpriseconversation.InteractionRespondProjection{
		Scope:    enterpriseconversation.InteractionProjectionScope{Authority: a, ConversationID: id, RunID: runID},
		Response: response, Actor: a,
	}
	mutation, err := conversationInteractionRespondMutation(projection)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{mutation}}
	if response.Decision == "reject" {
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassCanceled, "interaction_rejected")
		if failureErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("compile rejected Interaction failure: %w", failureErr)
		}
		requestedAt := max(time.Now().UTC().UnixMilli(), session.State().UpdatedAtUnixMilli())
		cancellation, cancellationErr := harness.NewCancellationCause(harness.CancellationKindPolicyAbort, requestedAt)
		if cancellationErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("compile rejected Interaction cancellation origin: %w", cancellationErr)
		}
		_, err = session.Cancel(ctx, failure, cancellation, participants)
	} else {
		_, err = session.Resume(ctx, reason, participants)
	}
	if err != nil {
		if errors.Is(err, harness.ErrRevisionConflict) || errors.Is(err, harness.ErrFenceRejected) {
			duplicate, duplicateErr := repo.RespondExecution(ctx, id, runID, response, a)
			if duplicateErr == nil {
				return duplicate, nil
			}
			return agentsdk.ConversationRun{}, errors.Join(fmt.Errorf("commit conversation Interaction response: %w", err), duplicateErr)
		}
		return agentsdk.ConversationRun{}, fmt.Errorf("commit conversation Interaction response: %w", err)
	}
	out, err := s.repo.Run(ctx, id, runID, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	s.signal()
	return out, nil
}

func (s *conversationExecutionUseCases) openCurrentConversationInteractionSession(ctx context.Context, a agentsdk.ConversationAuthority, conversationID, runID string) (*execution.RunSession, error) {
	if s == nil || s.runRuntime == nil {
		return nil, fmt.Errorf("conversation Run Runtime is unavailable")
	}
	session, err := s.runRuntime.OpenCurrent(ctx, enterpriseconversation.RunNamespace, enterpriseconversation.RunScopeKey(a, conversationID), harness.RunID(runID))
	if err != nil {
		return nil, fmt.Errorf("open current conversation Interaction session: %w", err)
	}
	return session, nil
}

func conversationInteractionRespondMutation(projection enterpriseconversation.InteractionRespondProjection) (harness.ProjectionMutation, error) {
	if !projection.Valid() {
		return harness.ProjectionMutation{}, fmt.Errorf("conversation Interaction response projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionRespondProjectionContract, 1, projection)
	if err != nil {
		return harness.ProjectionMutation{}, fmt.Errorf("freeze conversation Interaction response projection: %w", err)
	}
	return harness.ProjectionMutation{
		HandlerKey:     enterpriseconversation.InteractionProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":interaction:respond:" + projection.Response.ClientID, Payload: payload,
	}, nil
}

func conversationInteractionResumeMutation(projection enterpriseconversation.InteractionResumeProjection) (harness.ProjectionMutation, error) {
	if !projection.Valid() {
		return harness.ProjectionMutation{}, fmt.Errorf("conversation Interaction resume projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionResumeProjectionContract, 1, projection)
	if err != nil {
		return harness.ProjectionMutation{}, fmt.Errorf("freeze conversation Interaction resume projection: %w", err)
	}
	return harness.ProjectionMutation{
		HandlerKey:     enterpriseconversation.InteractionProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":interaction:resume:" + string(payload.Digest()), Payload: payload,
	}, nil
}

func conversationInteractionCancelMutation(projection enterpriseconversation.InteractionCancelProjection) (harness.ProjectionMutation, error) {
	if !projection.Valid() {
		return harness.ProjectionMutation{}, fmt.Errorf("conversation Interaction cancel projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.InteractionCancelProjectionContract, 1, projection)
	if err != nil {
		return harness.ProjectionMutation{}, fmt.Errorf("freeze conversation Interaction cancel projection: %w", err)
	}
	return harness.ProjectionMutation{
		HandlerKey:     enterpriseconversation.InteractionProjectionHandlerKey,
		IdempotencyKey: projection.Scope.RunID + ":interaction:cancel:" + string(payload.Digest()), Payload: payload,
	}, nil
}

func (runtime *conversationMaintenanceRuntime) expireConversationInteractions(ctx context.Context, repo persistence.ConversationInteractionRepository) {
	defer runtime.wg.Done()
	s := runtime.service
	interval := conversationInteractionExpiryInterval(s.options.Poll, s.options.InteractionTTL)
	done := workerplatform.StartNamedLoop(ctx, workerplatform.Identity{Owner: "agent", Name: "conversation_interaction_expiration"}, interval, func(tickCtx context.Context) (workerplatform.TickResult, error) {
		processed, err := repo.ExpireInteractions(tickCtx, s.runtimeID, 100)
		return workerplatform.TickResult{Worked: processed > 0, ProcessedCount: processed}, err
	})
	<-done
}

func conversationInteractionExpiryInterval(poll, ttl time.Duration) time.Duration {
	// A newly created Interaction cannot expire before its TTL. Polling an empty
	// expiry index faster than that only creates database traffic; with the
	// capacity profile's 5ms Run poll and the normal 24h Interaction TTL it used
	// to open a read-only transaction every 50ms. Keep short-TTL deployments
	// responsive, while bounding ordinary expiry maintenance at one probe per
	// second unless the configured Run poll is intentionally slower.
	return max(min(poll, time.Minute), min(ttl, time.Second))
}

var _ agentsdk.ConversationInteractionService = (*ConversationService)(nil)
