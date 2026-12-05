package application

import (
	"context"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

func (s *conversationExecutionUseCases) openConversationRunSession(ctx context.Context, claim agentpersistence.ConversationClaim) (*execution.RunSession, error) {
	if s == nil || s.runRuntime == nil {
		return nil, fmt.Errorf("conversation Run Runtime is unavailable")
	}
	lease := execution.RunLease{
		Namespace: enterpriseconversation.RunNamespace,
		ScopeKey:  enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
		RunID:     harness.RunID(claim.Run.ID),
		Fence:     harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence},
	}
	session, err := s.runRuntime.Open(ctx, lease)
	if err != nil {
		return nil, fmt.Errorf("open conversation Run Kernel session: %w", err)
	}
	switch session.State().Status() {
	case harness.RunStateQueued:
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return nil, fmt.Errorf("start conversation Run Kernel session: %w", err)
		}
	case harness.RunStateRunning:
		// A reclaimed lease resumes the exact committed Kernel state.
	case harness.RunStateWaiting:
		if session.State().Wait() != harness.WaitStateReconciliation {
			return nil, fmt.Errorf("conversation Run Kernel wait state %q cannot be claimed", session.State().Wait())
		}
		// Reconciliation keeps the same Kernel attempt waiting until the durable
		// uncertain Effect is inspected and settled. Product Resume only makes the
		// Run claimable; it must not emit a separate ResumeSignal that would erase
		// the outstanding Effect obligation.
	case harness.RunStateRetryScheduled:
		// The durable Model-attempt retry time is enforced immediately before the
		// next product attempt is created. RetryReady is committed after that row
		// exists, so recovery can close either side of the two-commit crash window.
	case harness.RunStateFailed:
		// Enterprise Resume first queues the product projection. Once a Worker
		// owns the new fence, one Restart Decision begins a new attempt. A
		// cancelled Run is deliberately excluded: cancellation is immutable.
		if _, err = session.Restart(ctx, execution.DecisionParticipants{}); err != nil {
			return nil, fmt.Errorf("restart conversation Run Kernel session: %w", err)
		}
	default:
		return nil, fmt.Errorf("conversation Run Kernel state %q cannot be claimed", session.State().Status())
	}
	if err = settleSupersededConversationModelEffects(ctx, session, claim); err != nil {
		return nil, err
	}
	return session, nil
}

func settleSupersededConversationModelEffects(ctx context.Context, session *execution.RunSession, claim agentpersistence.ConversationClaim) error {
	if session == nil || claim.Run.Attempt <= 1 {
		return nil
	}
	cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "model_attempt_superseded")
	if err != nil {
		return fmt.Errorf("compile superseded Model Effect failure: %w", err)
	}
	settlements := make([]harness.EffectSettlement, 0)
	for _, effect := range session.State().Effects() {
		if effect.Kind() != harness.EffectKindModel || effect.State() != harness.EffectStatePrepared && effect.State() != harness.EffectStateExecuting && effect.State() != harness.EffectStateUncertain {
			continue
		}
		request, decodeErr := enterpriseconversation.DecodeModelEffectRequest(effect.Request())
		if decodeErr != nil {
			return fmt.Errorf("decode superseded Conversation Model Effect %q: %w", effect.ID(), decodeErr)
		}
		if request.Scope.RunAttempt >= claim.Run.Attempt {
			continue
		}
		failure := cause
		settlements = append(settlements, harness.EffectSettlement{EffectID: effect.ID(), Outcome: harness.EffectOutcomeCancelled, Failure: &failure})
	}
	if len(settlements) == 0 {
		return nil
	}
	if _, err = session.SettleEffects(ctx, settlements, execution.DecisionParticipants{}); err != nil {
		return fmt.Errorf("settle superseded Conversation Model Effects: %w", err)
	}
	return nil
}

func (s *conversationExecutionUseCases) commitConversationTerminal(ctx context.Context, session *execution.RunSession, claim agentpersistence.ConversationClaim, result agentsdk.ConversationModelResult, code string, cause error) error {
	if session == nil {
		return fmt.Errorf("conversation Run Kernel session is required")
	}
	projection := enterpriseconversation.TerminalProjection{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		LeaseOwner: claim.Owner, Fence: claim.Fence, Result: result, ErrorCode: strings.TrimSpace(code),
	}
	if !projection.Valid() {
		return fmt.Errorf("conversation terminal projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.TerminalProjectionContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze conversation terminal projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.TerminalProjectionHandlerKey, IdempotencyKey: enterpriseconversation.TerminalProjectionIdempotencyKey(claim.Run.ID), Payload: payload,
	}}}
	if projection.ErrorCode == "" {
		_, err = session.Complete(ctx, participants)
		if err != nil {
			return fmt.Errorf("complete conversation Run: %w", err)
		}
		return nil
	}
	failureClass := enterpriseconversation.NewFailureClassifier().Classify(cause, projection.ErrorCode)
	failure, err := harness.NewEffectFailure(failureClass, projection.ErrorCode)
	if err != nil {
		return fmt.Errorf("compile conversation terminal failure: %w", err)
	}
	switch failureClass {
	case harness.FailureClassCanceled:
		cancellation := session.State().Cancellation()
		if cancellation == nil {
			classifier := enterpriseconversation.NewFailureClassifier()
			value, cancellationErr := harness.NewCancellationCause(classifier.CancellationKind(failureClass, projection.ErrorCode), claim.Run.UpdatedAt.UTC().UnixMilli())
			if cancellationErr != nil {
				return fmt.Errorf("compile conversation cancellation origin: %w", cancellationErr)
			}
			cancellation = &value
		}
		_, err = session.Cancel(ctx, failure, *cancellation, participants)
	case harness.FailureClassDeadline:
		cancellation := session.State().Cancellation()
		if cancellation == nil {
			value, cancellationErr := harness.NewCancellationCause(harness.CancellationKindTimeout, claim.Run.UpdatedAt.UTC().UnixMilli())
			if cancellationErr != nil {
				return fmt.Errorf("compile conversation timeout origin: %w", cancellationErr)
			}
			cancellation = &value
		}
		_, err = session.Timeout(ctx, failure, *cancellation, participants)
	default:
		_, err = session.Fail(ctx, failure, participants)
	}
	if err != nil {
		return fmt.Errorf("commit failed conversation Run: %w", err)
	}
	return nil
}
