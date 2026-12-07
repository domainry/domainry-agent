package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/observability"
)

func conversationModelFailureDetails(err error) agentsdk.ConversationModelFailureDetails {
	return enterpriseconversation.NormalizeModelFailureDetails(err)
}

// conversationRunRetryDeferred is an internal worker control outcome, not a
// failure. The Kernel retry Decision is already durable; the execution source
// must stop the heartbeat before releasing this lease until ReadyAt. Model and
// retry-safe Effect failures share this one scheduling protocol.
type conversationRunRetryDeferred struct{ ReadyAt time.Time }

func (outcome *conversationRunRetryDeferred) Error() string {
	return "Conversation Run retry is durably scheduled"
}

func (s *conversationModelUseCases) resumePendingConversationModelRetry(ctx context.Context) error {
	session := conversationRunSession(ctx)
	if session == nil {
		return fmt.Errorf("Conversation Run retry Kernel session is unavailable")
	}
	state := session.State()
	if state.Status() != harness.RunStateRetryScheduled {
		return nil
	}
	if state.RetryAtUnixMilli() <= 0 {
		return fmt.Errorf("Conversation Model retry time is unavailable")
	}
	retryAt := time.UnixMilli(state.RetryAtUnixMilli()).UTC()
	if time.Now().UTC().Before(retryAt) {
		// Claim normally filters ready_at. If database/runtime clock skew
		// still exposes the row early, release the lease through the same durable
		// deferral path; never park a Worker on a timer while holding the claim.
		return &conversationRunRetryDeferred{ReadyAt: retryAt}
	}
	return readyConversationModelRetryKernel(ctx)
}

func scheduleConversationRunRetryKernel(ctx context.Context, retryAt time.Time) (time.Time, error) {
	session := conversationRunSession(ctx)
	if session == nil {
		return time.Time{}, fmt.Errorf("Conversation Run retry Kernel session is unavailable")
	}
	return scheduleConversationRunRetrySession(ctx, session, retryAt)
}

func scheduleConversationRunRetrySession(ctx context.Context, session *execution.RunSession, retryAt time.Time) (time.Time, error) {
	if session == nil {
		return time.Time{}, fmt.Errorf("Conversation Run retry Kernel session is unavailable")
	}
	switch session.State().Status() {
	case harness.RunStateRunning:
		decision, err := session.ScheduleRetry(ctx, retryAt, execution.DecisionParticipants{})
		if err != nil {
			return time.Time{}, fmt.Errorf("schedule Conversation Run retry in Kernel: %w", err)
		}
		return time.UnixMilli(decision.Transition.After.RetryAtUnixMilli()), nil
	case harness.RunStateRetryScheduled:
		// Recovery after the durable retry Decision reuses the same schedule.
		return time.UnixMilli(session.State().RetryAtUnixMilli()), nil
	default:
		return time.Time{}, fmt.Errorf("Conversation Run retry cannot be scheduled from Kernel state %q", session.State().Status())
	}
}

func readyConversationModelRetryKernel(ctx context.Context) error {
	session := conversationRunSession(ctx)
	if session == nil {
		return fmt.Errorf("Conversation Run retry Kernel session is unavailable")
	}
	switch session.State().Status() {
	case harness.RunStateRetryScheduled:
		if _, err := session.RetryReady(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("resume Conversation Model retry in Kernel: %w", err)
		}
	case harness.RunStateRunning:
		// Initial attempts and recovery after an already-committed RetryReady
		// Decision are both already executable.
	default:
		return fmt.Errorf("Conversation Model attempt cannot start from Kernel state %q", session.State().Status())
	}
	return nil
}

func (s *conversationModelUseCases) beginConversationModelAttempt(ctx context.Context, claim persistence.ConversationClaim, step int) (agentsdk.ConversationModelAttempt, error) {
	if err := s.resumePendingConversationModelRetry(ctx); err != nil {
		return agentsdk.ConversationModelAttempt{}, err
	}
	attempt, fresh, err := conversationModelAttemptFromKernel(conversationRunSession(ctx), claim, step)
	if err != nil {
		return agentsdk.ConversationModelAttempt{}, err
	}
	if fresh && step >= -1 {
		if err = s.repo.AppendEvent(ctx, claim, "model.generation.started", map[string]any{
			"step": step, "attempt": claim.Run.Attempt, "model_attempt": attempt.Number, "started_at": attempt.StartedAt,
		}); err != nil {
			return agentsdk.ConversationModelAttempt{}, fmt.Errorf("project Conversation Model attempt start: %w", err)
		}
	}
	return attempt, nil
}

func conversationModelAttemptFromKernel(session *execution.RunSession, claim persistence.ConversationClaim, step int) (agentsdk.ConversationModelAttempt, bool, error) {
	if session == nil {
		return agentsdk.ConversationModelAttempt{}, false, fmt.Errorf("Conversation Model Effect Run session is unavailable")
	}
	state := session.State()
	if state.Status() != harness.RunStateRunning {
		return agentsdk.ConversationModelAttempt{}, false, fmt.Errorf("Conversation Model attempt cannot start from Kernel state %q", state.Status())
	}
	var latest *harness.EffectSnapshot
	for _, effect := range state.Effects() {
		operation := effect.Request().Operation
		if effect.Kind() != harness.EffectKindModel || operation == nil || operation.Scope() != "conversation.model" || int(operation.RunAttempt()) != claim.Run.Attempt || int(operation.Step()) != step {
			continue
		}
		if latest == nil || operation.Attempt() > latest.Request().Operation.Attempt() {
			copy := effect
			latest = &copy
		} else if operation.Attempt() == latest.Request().Operation.Attempt() {
			return agentsdk.ConversationModelAttempt{}, false, fmt.Errorf("duplicate Conversation Model Effect attempt %d for step %d", operation.Attempt(), step)
		}
	}
	now := time.Now().UTC()
	if latest == nil {
		return agentsdk.ConversationModelAttempt{Step: step, RunAttempt: claim.Run.Attempt, Number: 1, Status: "started", StartedAt: now}, true, nil
	}
	operation := latest.Request().Operation
	if operation == nil || latest.AttemptNumber() > state.AttemptNumber() {
		return agentsdk.ConversationModelAttempt{}, false, fmt.Errorf("Conversation Model Effect attempt projection drift")
	}
	number := int(operation.Attempt())
	if latest.State() == harness.EffectStateFailed || latest.State() == harness.EffectStateCancelled {
		if latest.AttemptNumber() < state.AttemptNumber() {
			return agentsdk.ConversationModelAttempt{Step: step, RunAttempt: claim.Run.Attempt, Number: number + 1, Status: "started", StartedAt: now}, true, nil
		}
	}
	return agentsdk.ConversationModelAttempt{Step: step, RunAttempt: claim.Run.Attempt, Number: number, Status: "started", StartedAt: now}, false, nil
}

func (s *conversationModelUseCases) failConversationModelAttempt(ctx context.Context, claim persistence.ConversationClaim, attempt agentsdk.ConversationModelAttempt, cause error) error {
	// Graceful shutdown and explicit cancellation leave the claimed request
	// unfinished. The claim fence or cancellation transaction decides recovery;
	// do not turn a committed stream fragment into a provider failure here.
	if errors.Is(cause, context.Canceled) {
		return nil
	}
	details := conversationModelFailureDetails(cause)
	safeDiagnostic := ""
	var diagnostic interface{ ConversationModelSafeDiagnostic() string }
	if errors.As(cause, &diagnostic) {
		safeDiagnostic = strings.TrimSpace(diagnostic.ConversationModelSafeDiagnostic())
		if len(safeDiagnostic) > 128 {
			safeDiagnostic = safeDiagnostic[:128]
		}
	}
	// The durable Run projection intentionally exposes only a stable error code.
	// Preserve the original Go error at the asynchronous boundary in logs so
	// callers can diagnose failures without persisting model text or secrets.
	slog.ErrorContext(ctx, "conversation_model_attempt_failed",
		"run_id", claim.Run.ID,
		"step", attempt.Step,
		"model_attempt", attempt.Number,
		"error_code", details.ErrorCode,
		"retryable", details.Retryable,
		"retry_after", details.RetryAfter,
		"safe_diagnostic", safeDiagnostic,
		"error", cause,
	)
	event := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleModelFailed)
	event.Step = attempt.Step
	event.ModelAttempt = attempt.Number
	event.Purpose = conversationLifecycleModelPurpose(attempt.Step)
	event.ModelKey = s.conversationLifecycleModelKey(ctx)
	event.Failure = &agentsdk.ConversationLifecycleFailure{ErrorCode: details.ErrorCode, Retryable: details.Retryable, RetryAfterMilliseconds: details.RetryAfter.Milliseconds()}
	decision, lifecycleErr := s.evaluateConversationLifecyclePolicies(ctx, event)
	session := conversationRunSession(ctx)
	if session == nil {
		return fmt.Errorf("Conversation Run retry Kernel session is unavailable")
	}
	retryPolicy := session.State().RetryPolicy()
	attemptLimit := retryPolicy.MaxAttempts()
	retry := details.Retryable
	minimumDelay := int64(0)
	if decision.Retry != nil {
		if !decision.Retry.Retry {
			retry = false
		}
		if decision.Retry.MaxAttempts > 0 {
			attemptLimit = min(attemptLimit, uint32(decision.Retry.MaxAttempts))
		}
		minimumDelay = max(int64(0), decision.Retry.DelayMilliseconds)
	}
	if lifecycleErr != nil {
		retry = false
	}
	settled := conversationModelFailureWasSettled(cause, attempt)
	if !settled {
		// A failure before Effect dispatch (for example a lifecycle veto) has no
		// canonical provider-attempt fact to resume. Do not manufacture retries
		// outside the Effect ledger.
		retry = false
	}
	var retryAt *time.Time
	if retry && uint32(attempt.Number) < attemptLimit {
		observedAt := time.Now().UTC()
		if claim.Run.CreatedAt.IsZero() {
			return fmt.Errorf("Conversation Model retry Run start time is unavailable")
		}
		retryDecision, retryDecisionErr := retryPolicy.Decide(harness.RetryObservation{
			Attempt: uint32(attempt.Number), StartedAtUnixMilli: claim.Run.CreatedAt.UTC().UnixMilli(), ObservedAtUnixMilli: observedAt.UnixMilli(),
			RetryAfterMilliseconds: max(int64(0), details.RetryAfter.Milliseconds()), MinimumDelayMilliseconds: minimumDelay,
			AttemptLimit: attemptLimit, JitterKey: fmt.Sprintf("%s:%d", claim.Run.ID, attempt.Step), Retryable: true,
		})
		if retryDecisionErr != nil {
			return fmt.Errorf("decide Conversation Model retry: %w", retryDecisionErr)
		}
		if retryDecision.Scheduled() {
			value := time.UnixMilli(retryDecision.ReadyAtUnixMilli()).UTC()
			if deadline, ok := ctx.Deadline(); !ok || value.Before(deadline) {
				retryAt = &value
			}
		}
	}
	if attempt.Step >= -1 {
		if err := s.repo.AppendEvent(context.WithoutCancel(ctx), claim, "model.generation.failed", map[string]any{
			"step": attempt.Step, "attempt": attempt.RunAttempt, "model_attempt": attempt.Number,
			"error_code": details.ErrorCode, "completed_at": time.Now().UTC(),
		}); err != nil {
			return fmt.Errorf("project Conversation Model attempt failure: %w", err)
		}
	}
	if retryAt != nil {
		actualRetryAt, err := scheduleConversationRunRetryKernel(ctx, *retryAt)
		if err != nil {
			return err
		}
		retryAt = &actualRetryAt
	}
	slog.InfoContext(ctx, "conversation_model_retry_decision",
		"run_id", claim.Run.ID,
		"step", attempt.Step,
		"model_attempt", attempt.Number,
		"error_code", details.ErrorCode,
		"retryable", details.Retryable,
		"settled_effect", settled,
		"attempt_limit", attemptLimit,
		"scheduled", retryAt != nil,
	)
	if lifecycleErr != nil {
		return lifecycleErr
	}
	if retryAt == nil {
		return nil
	}
	retryEvent := conversationLifecycleEventForClaim(claim, agentsdk.ConversationLifecycleModelRetry)
	retryEvent.Step = attempt.Step
	retryEvent.ModelAttempt = attempt.Number
	retryEvent.Purpose = conversationLifecycleModelPurpose(attempt.Step)
	retryEvent.ModelKey = s.conversationLifecycleModelKey(ctx)
	retryEvent.Failure = &agentsdk.ConversationLifecycleFailure{ErrorCode: details.ErrorCode, Retryable: true, RetryAfterMilliseconds: max(int64(0), time.Until(*retryAt).Milliseconds())}
	s.observeConversationLifecycle(ctx, retryEvent)
	return &conversationRunRetryDeferred{ReadyAt: *retryAt}
}

func (s *conversationModelUseCases) completeConversationModelAttempt(ctx context.Context, claim persistence.ConversationClaim, attempt agentsdk.ConversationModelAttempt, usage map[string]any) error {
	return nil
}

func conversationModelFailureWasSettled(cause error, attempt agentsdk.ConversationModelAttempt) bool {
	var failure *recoveredConversationModelFailure
	return errors.As(cause, &failure) && failure.settledAttempt(attempt)
}

func (s *conversationModelUseCases) generateConversationSummary(ctx context.Context, claim persistence.ConversationClaim, step int, input agentsdk.ConversationModelRequest, invocation enterpriseconversation.ModelInvocationBoundary) (agentsdk.ConversationModelResult, error) {
	authorizationStage := "summary"
	if input.Purpose == "memory" {
		authorizationStage = "memory"
	}
	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	for {
		recovering, recoveryErr := recoveringConversationModelEffect(ctx, claim, step)
		if recoveryErr != nil {
			return agentsdk.ConversationModelResult{}, recoveryErr
		}
		if !recovering {
			if err := s.authorizeConversationClaim(ctx, claim, authorizationStage); err != nil {
				return agentsdk.ConversationModelResult{}, err
			}
			if err := s.authorizeConversationModelInput(ctx, claim, input); err != nil {
				return agentsdk.ConversationModelResult{}, err
			}
		}
		attempt, err := s.beginConversationModelAttempt(ctx, claim, step)
		if err != nil {
			return agentsdk.ConversationModelResult{}, err
		}
		modelCtx, modelTrace := observability.StartModel(ctx, "agent.conversation.model", claim.Run.ID, observability.ContentReference("model", claim.Run.ID, attempt.Step, attempt.Number), input.ModelIdentity.Provider, input.ModelIdentity.Model, attempt.Step, attempt.Number)
		if err = s.dispatchConversationModelRequestLifecycle(modelCtx, claim, attempt, &input, nil); err != nil {
			details := conversationModelFailureDetails(err)
			modelTrace.Finish(observability.ModelResult{ErrorCode: details.ErrorCode, Usage: details.Usage}, err)
			recordErr := s.failConversationModelAttempt(modelCtx, claim, attempt, err)
			if recordErr != nil {
				return agentsdk.ConversationModelResult{}, recordErr
			}
			return agentsdk.ConversationModelResult{}, err
		}
		modelEffect, callErr := s.runConversationModelEffect(modelCtx, conversationModelEffectCommand{
			claim: claim, attempt: attempt, descriptor: descriptor, mode: enterpriseconversation.ModelEffectModeSummary,
			request: &input, memory: input.MemoryContext, invocation: invocation,
		})
		var result agentsdk.ConversationModelResult
		if callErr == nil {
			if modelEffect.Result == nil {
				callErr = errors.New("Conversation Model Effect returned no summary result")
			} else {
				result = *modelEffect.Result
			}
		}
		if callErr == nil {
			modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, Usage: result.Usage}, nil)
			if err = s.completeConversationModelAttempt(ctx, claim, attempt, result.Usage); err != nil {
				return agentsdk.ConversationModelResult{}, err
			}
			s.dispatchConversationModelCompletedLifecycle(ctx, claim, attempt, result.Model, result.Usage)
			return result, nil
		}
		details := conversationModelFailureDetails(callErr)
		modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, ErrorCode: details.ErrorCode, Usage: details.Usage}, callErr)
		recordErr := s.failConversationModelAttempt(modelCtx, claim, attempt, callErr)
		if recordErr != nil {
			return agentsdk.ConversationModelResult{}, recordErr
		}
		return agentsdk.ConversationModelResult{}, callErr
	}
}
