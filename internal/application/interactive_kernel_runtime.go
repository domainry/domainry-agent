package application

import (
	"context"
	"fmt"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

type interactiveRunClaimContextKey struct{}

func withInteractiveRunClaim(ctx context.Context, claim enterpriseinteractive.RunClaim) context.Context {
	return context.WithValue(ctx, interactiveRunClaimContextKey{}, claim)
}

// ContextWithInteractiveRunClaim is used by internal adapters and focused
// persistence tests that already acquired the claim through the Enterprise
// repository. Product callers cannot manufacture a valid database fence.
func ContextWithInteractiveRunClaim(ctx context.Context, claim enterpriseinteractive.RunClaim) context.Context {
	return withInteractiveRunClaim(ctx, claim)
}

func interactiveRunClaimFromContext(ctx context.Context, run agentmodel.AgentInteractiveRun) (enterpriseinteractive.RunClaim, error) {
	claim, ok := ctx.Value(interactiveRunClaimContextKey{}).(enterpriseinteractive.RunClaim)
	if !ok || !claim.Valid() || claim.Run.ID != run.ID || claim.Run.TenantID != run.TenantID {
		return enterpriseinteractive.RunClaim{}, fmt.Errorf("Interactive Run %q has no current execution claim", run.ID)
	}
	return claim, nil
}

type interactiveStateClock struct{ now func() time.Time }

func (clock interactiveStateClock) Now() time.Time {
	if clock.now == nil {
		return time.Now().UTC()
	}
	return clock.now().UTC()
}

func (s *InteractiveStateService) openInteractiveKernel(ctx context.Context, run agentmodel.AgentInteractiveRun) (*execution.RunSession, error) {
	if s == nil || s.runRuntime == nil {
		return nil, fmt.Errorf("Interactive Run Runtime is unavailable")
	}
	claim, err := interactiveRunClaimFromContext(ctx, run)
	if err != nil {
		return nil, err
	}
	session, err := s.runRuntime.Open(ctx, execution.RunLease{
		Namespace: enterpriseinteractive.RunNamespace,
		ScopeKey:  enterpriseinteractive.RunScopeKey(run.TenantID),
		RunID:     harness.RunID(run.ID),
		Fence:     harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence},
	})
	if err != nil {
		return nil, fmt.Errorf("open Interactive Run Kernel session: %w", err)
	}
	return session, nil
}

func (s *InteractiveStateService) openInteractiveModelEffectSession(ctx context.Context, run agentmodel.AgentInteractiveRun) (*execution.RunSession, error) {
	if run.Status != agentmodel.AgentInteractiveRunRunning {
		return nil, fmt.Errorf("Interactive Run %q is not running", run.ID)
	}
	return s.openInteractiveKernel(ctx, run)
}

func (s *InteractiveStateService) startInteractiveKernel(ctx context.Context, run agentmodel.AgentInteractiveRun) error {
	if s.runtimeErr != nil {
		return fmt.Errorf("initialize Interactive Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return fmt.Errorf("Interactive Run Runtime is unavailable")
	}
	if run.Status.Terminal() {
		return nil
	}
	session, err := s.openInteractiveKernel(ctx, run)
	if err != nil {
		return err
	}
	switch session.State().Status() {
	case harness.RunStateQueued:
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("start Interactive Run: %w", err)
		}
	case harness.RunStateRunning:
		return nil
	default:
		return fmt.Errorf("Interactive Run Kernel state %q cannot start", session.State().Status())
	}
	return nil
}

func (s *InteractiveStateService) commitInteractiveTerminal(ctx context.Context, run agentmodel.AgentInteractiveRun, expectedRevision int64, failure *harness.EffectFailure) error {
	session, err := s.openInteractiveKernel(ctx, run)
	if err != nil {
		return err
	}
	if session.State().Status() == harness.RunStateQueued {
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("recover Interactive Run start: %w", err)
		}
	}
	if session.State().Status() != harness.RunStateRunning {
		return fmt.Errorf("Interactive Run Kernel state %q cannot complete", session.State().Status())
	}
	claim, err := interactiveRunClaimFromContext(ctx, run)
	if err != nil {
		return err
	}
	projection := enterpriseinteractive.StateProjection{Run: run, ExpectedStatus: agentmodel.AgentInteractiveRunRunning, ExpectedRevision: expectedRevision, LeaseOwner: claim.Owner, Fence: claim.Fence}
	if !projection.Valid() {
		return fmt.Errorf("Interactive terminal projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseinteractive.StateProjectionContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze Interactive terminal projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey:     enterpriseinteractive.StateProjectionHandlerKey,
		IdempotencyKey: enterpriseinteractive.ProjectionIdempotencyKey(run.ID, run.Revision),
		Payload:        payload,
	}}}
	switch run.Status {
	case agentmodel.AgentInteractiveRunCompleted, agentmodel.AgentInteractiveRunHandedOff:
		if failure != nil {
			return fmt.Errorf("successful Interactive terminal transition has a failure")
		}
		_, err = session.Complete(ctx, participants)
	case agentmodel.AgentInteractiveRunCancelled:
		if failure == nil || !failure.Valid() || failure.Class() != harness.FailureClassCanceled || failure.Code() != run.ErrorCode {
			return fmt.Errorf("Interactive cancellation failure is invalid")
		}
		cancellation, cancellationErr := interactiveCancellationCause(run, harness.CancellationKindUserRequest)
		if cancellationErr != nil {
			return fmt.Errorf("compile Interactive cancellation origin: %w", cancellationErr)
		}
		_, err = session.Cancel(ctx, *failure, cancellation, participants)
	case agentmodel.AgentInteractiveRunFailed:
		if failure == nil || !failure.Valid() || failure.Class() == harness.FailureClassCanceled || failure.Class() == harness.FailureClassUncertain || failure.Code() != run.ErrorCode {
			return fmt.Errorf("Interactive terminal failure is invalid")
		}
		if failure.Class() == harness.FailureClassDeadline {
			cancellation, cancellationErr := interactiveCancellationCause(run, harness.CancellationKindTimeout)
			if cancellationErr != nil {
				return fmt.Errorf("compile Interactive timeout origin: %w", cancellationErr)
			}
			_, err = session.Timeout(ctx, *failure, cancellation, participants)
		} else {
			_, err = session.Fail(ctx, *failure, participants)
		}
	default:
		return fmt.Errorf("Interactive terminal status %q is invalid", run.Status)
	}
	if err != nil {
		return fmt.Errorf("commit Interactive terminal transition: %w", err)
	}
	return nil
}

func interactiveCancellationCause(run agentmodel.AgentInteractiveRun, kind harness.CancellationKind) (harness.CancellationCause, error) {
	requestedAt := run.UpdatedAt.UTC()
	if run.CompletedAt != nil {
		requestedAt = run.CompletedAt.UTC()
	}
	return harness.NewCancellationCause(kind, requestedAt.UnixMilli())
}

func (s *InteractiveStateService) commitInteractiveTaskHandoff(ctx context.Context, run agentmodel.AgentInteractiveRun, expectedRevision int64, task agentmodel.AgentTaskRun, envelope harness.RunEnvelope) error {
	session, err := s.openInteractiveKernel(ctx, run)
	if err != nil {
		return err
	}
	if session.State().Status() == harness.RunStateQueued {
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return fmt.Errorf("recover Interactive Task handoff start: %w", err)
		}
	}
	if session.State().Status() != harness.RunStateRunning {
		return fmt.Errorf("Interactive Run Kernel state %q cannot hand off Task", session.State().Status())
	}
	claim, err := interactiveRunClaimFromContext(ctx, run)
	if err != nil {
		return err
	}
	projection := enterpriseinteractive.TaskHandoffProjection{Run: run, ExpectedRevision: expectedRevision, LeaseOwner: claim.Owner, Fence: claim.Fence, Task: task, TaskEnvelope: envelope}
	if !projection.Valid() {
		return fmt.Errorf("Interactive Task handoff projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseinteractive.TaskHandoffContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze Interactive Task handoff projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey:     enterpriseinteractive.TaskHandoffHandlerKey,
		IdempotencyKey: enterpriseinteractive.ProjectionIdempotencyKey(run.ID, run.Revision),
		Payload:        payload,
	}}}
	if _, err = session.Wait(ctx, harness.WaitStateChildren, participants); err != nil {
		return fmt.Errorf("commit Interactive Task handoff: %w", err)
	}
	return nil
}

func interactiveFailureCode(code, fallback string) string {
	if code = strings.TrimSpace(code); code != "" {
		return code
	}
	return fallback
}
