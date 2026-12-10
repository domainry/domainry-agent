package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskStateClock struct{ now func() time.Time }

type claimedTaskKernelSessionContextKey struct{}

func withClaimedTaskKernelSession(ctx context.Context, session *execution.RunSession) context.Context {
	if ctx == nil || session == nil {
		return ctx
	}
	return context.WithValue(ctx, claimedTaskKernelSessionContextKey{}, session)
}

func claimedTaskKernelSession(ctx context.Context) (*execution.RunSession, bool) {
	if ctx == nil {
		return nil, false
	}
	session, ok := ctx.Value(claimedTaskKernelSessionContextKey{}).(*execution.RunSession)
	return session, ok && session != nil
}

func (clock taskStateClock) Now() time.Time {
	if clock.now == nil {
		return time.Now().UTC()
	}
	return clock.now().UTC()
}

func validateActivatedTaskClaim(claim agentpersistence.AgentTaskClaim, found bool, claimErr error) (agentpersistence.AgentTaskClaim, bool, error) {
	if claimErr != nil || !found {
		return claim, found, claimErr
	}
	if claim.Run.Status != agentmodel.AgentTaskRunRunning || claim.Run.ID == "" || claim.Run.TenantID == "" ||
		!claim.Run.Lease.Matches(claim.Lease.Owner, claim.Lease.FencingToken) || claim.Lease.Owner == "" || claim.Lease.FencingToken <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("activated Task claim is invalid")
	}
	return claim, true, nil
}

func (s *TaskStateService) activateClaimSession(ctx context.Context, claim agentpersistence.AgentTaskClaim) (*execution.RunSession, error) {
	if s.runtimeErr != nil {
		return nil, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return nil, fmt.Errorf("Task Run Runtime is unavailable")
	}
	session, err := s.openClaimedTaskSession(ctx, claim.Run, claim.Lease.Owner, claim.Lease.FencingToken)
	if err != nil {
		return nil, err
	}
	switch session.State().Status() {
	case harness.RunStateQueued:
		if _, err = session.Start(ctx, execution.DecisionParticipants{}); err != nil {
			return nil, fmt.Errorf("start claimed Task Run: %w", err)
		}
	case harness.RunStateRetryScheduled:
		if _, err = session.RetryReady(ctx, execution.DecisionParticipants{}); err != nil {
			return nil, fmt.Errorf("ready claimed Task retry: %w", err)
		}
	case harness.RunStateRunning:
		// An expired product lease was reclaimed with a new physical fence. The
		// already-running Kernel attempt continues without inventing a new one.
	case harness.RunStateWaiting:
		if session.State().Wait() != harness.WaitStateReconciliation {
			return nil, fmt.Errorf("Task Run Kernel wait state %q cannot be claimed", session.State().Wait())
		}
		// EffectRuntime owns reconciliation settlement. Do not synthesize a Resume
		// signal: recovering the uncertain Effect will atomically leave this wait.
	default:
		return nil, fmt.Errorf("Task Run Kernel state %q cannot be claimed", session.State().Status())
	}
	return session, nil
}

func (s *TaskStateService) activateClaim(ctx context.Context, claim agentpersistence.AgentTaskClaim, found bool, claimErr error) (agentpersistence.AgentTaskClaim, bool, error) {
	claim, found, claimErr = validateActivatedTaskClaim(claim, found, claimErr)
	if claimErr != nil || !found {
		return claim, found, claimErr
	}
	if _, err := s.activateClaimSession(ctx, claim); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return claim, true, nil
}

func (s *TaskStateService) openClaimedTaskSession(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64) (*execution.RunSession, error) {
	if s == nil || s.runRuntime == nil {
		return nil, fmt.Errorf("Task Run Runtime is unavailable")
	}
	lease := execution.RunLease{
		Namespace: enterprisetask.RunNamespace,
		ScopeKey:  enterprisetask.RunScopeKey(run.TenantID),
		RunID:     harness.RunID(run.ID),
		Fence:     harness.LeaseFence{Owner: strings.TrimSpace(owner), Token: token},
	}
	if session, ok := claimedTaskKernelSession(ctx); ok {
		committedLease, valid := session.Lease()
		if !valid || committedLease != lease || session.State().RunID() != lease.RunID {
			return nil, fmt.Errorf("claimed Task Run Kernel session does not match its lease")
		}
		return session, nil
	}
	session, err := s.runRuntime.Open(ctx, lease)
	if err != nil {
		return nil, fmt.Errorf("open Task Run Kernel session: %w", err)
	}
	return session, nil
}

func (s *TaskStateService) claimTaskWithSession(ctx context.Context, tenantID, runID, owner string, leaseDuration time.Duration) (agentpersistence.AgentTaskClaim, *execution.RunSession, bool, error) {
	if s == nil || s.repository == nil {
		return agentpersistence.AgentTaskClaim{}, nil, false, unavailable("agent.task.worker_unavailable")
	}
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if s.ports.activatedDirectClaims == nil || !validTenant(tenantID) || runID == "" || owner == "" || leaseDuration <= 0 {
		claim, found, err := s.ClaimTask(ctx, tenantID, runID, owner, leaseDuration)
		return claim, nil, found, err
	}
	claim, committed, found, err := s.ports.activatedDirectClaims.ClaimAgentTaskRunWithCommittedState(ctx, tenantID, runID, owner, s.now().UTC(), leaseDuration)
	claim, found, err = validateActivatedTaskClaim(claim, found, err)
	if err != nil || !found {
		return claim, nil, found, err
	}
	if !committed.Valid() {
		session, activateErr := s.activateClaimSession(ctx, claim)
		return claim, session, true, activateErr
	}
	if s.runRuntime == nil {
		return agentpersistence.AgentTaskClaim{}, nil, false, fmt.Errorf("Task Run Runtime is unavailable")
	}
	lease := execution.RunLease{
		Namespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(claim.Run.TenantID), RunID: harness.RunID(claim.Run.ID),
		Fence: harness.LeaseFence{Owner: claim.Lease.Owner, Token: claim.Lease.FencingToken},
	}
	session, err := s.runRuntime.OpenCommitted(lease, committed, true)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, nil, false, fmt.Errorf("open atomically claimed Task Run Kernel session: %w", err)
	}
	return claim, session, true, nil
}

func (s *TaskStateService) openTaskProviderEffectSession(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64) (*execution.RunSession, error) {
	return s.openClaimedTaskSession(ctx, run, owner, token)
}

func (s *TaskStateService) openCurrentTaskEffectSession(ctx context.Context, run agentmodel.AgentTaskRun) (*execution.RunSession, error) {
	if s == nil || s.runRuntime == nil || strings.TrimSpace(run.ID) == "" || strings.TrimSpace(run.TenantID) == "" {
		return nil, fmt.Errorf("Task Run Runtime is unavailable")
	}
	session, err := s.runRuntime.OpenCurrent(ctx, enterprisetask.RunNamespace, enterprisetask.RunScopeKey(run.TenantID), harness.RunID(run.ID))
	if err != nil {
		return nil, fmt.Errorf("open current Task Effect session: %w", err)
	}
	if session.State().RunID() != harness.RunID(run.ID) {
		return nil, fmt.Errorf("current Task Effect session identity is invalid")
	}
	return session, nil
}

type taskKernelTransition uint8

const (
	taskKernelWaitApproval taskKernelTransition = iota + 1
	taskKernelScheduleRetry
	taskKernelComplete
	taskKernelFail
	taskKernelCancel
	taskKernelTimeout
)

func (s *TaskStateService) commitClaimedTaskProjection(ctx context.Context, run agentmodel.AgentTaskRun, expectedStatus agentmodel.AgentTaskRunStatus, owner string, token int64, transition taskKernelTransition, failureClass harness.FailureClass, failureCode string) error {
	if s == nil || s.runRuntime == nil {
		return fmt.Errorf("Task Run Runtime is unavailable")
	}
	session, err := s.openClaimedTaskSession(ctx, run, owner, token)
	if err != nil {
		return err
	}
	return s.commitTaskProjection(ctx, session, run, expectedStatus, owner, token, transition, failureClass, failureCode)
}

func (s *TaskStateService) commitCurrentTaskProjection(ctx context.Context, run agentmodel.AgentTaskRun, expectedStatus agentmodel.AgentTaskRunStatus, transition taskKernelTransition, failureClass harness.FailureClass, failureCode string) error {
	if s == nil || s.runRuntime == nil {
		return fmt.Errorf("Task Run Runtime is unavailable")
	}
	session, err := s.runRuntime.OpenCurrent(ctx, enterprisetask.RunNamespace, enterprisetask.RunScopeKey(run.TenantID), harness.RunID(run.ID))
	if err != nil {
		return fmt.Errorf("open current Task Run Kernel session: %w", err)
	}
	if session.State().Status() != harness.RunStateWaiting || session.State().Wait() != harness.WaitStateApproval {
		return fmt.Errorf("Task Run Kernel state %q/%q cannot resolve approval", session.State().Status(), session.State().Wait())
	}
	return s.commitTaskProjection(ctx, session, run, expectedStatus, run.Lease.Owner, run.Lease.FencingToken, transition, failureClass, failureCode)
}

func (s *TaskStateService) commitUnclaimedTaskCancellation(ctx context.Context, run agentmodel.AgentTaskRun, expectedStatus agentmodel.AgentTaskRunStatus) error {
	if s == nil || s.runRuntime == nil {
		return fmt.Errorf("Task Run Runtime is unavailable")
	}
	session, err := s.runRuntime.Open(ctx, execution.RunLease{
		Namespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(run.TenantID), RunID: harness.RunID(run.ID),
		Fence: harness.LeaseFence{Owner: run.Lease.Owner, Token: run.Lease.FencingToken},
	})
	if err != nil {
		return fmt.Errorf("open unclaimed Task Run for cancellation: %w", err)
	}
	if expectedStatus == agentmodel.AgentTaskRunPending && session.State().Status() != harness.RunStateQueued ||
		expectedStatus == agentmodel.AgentTaskRunRetryScheduled && session.State().Status() != harness.RunStateRetryScheduled {
		return fmt.Errorf("Task Run Kernel state %q cannot cancel product state %q", session.State().Status(), expectedStatus)
	}
	projection := enterprisetask.StateProjection{Run: run, ExpectedStatus: expectedStatus, LeaseOwner: run.Lease.Owner, Fence: run.Lease.FencingToken}
	payload, err := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze unclaimed Task cancellation projection: %w", err)
	}
	failure, err := harness.NewEffectFailure(harness.FailureClassCanceled, "agent.task.cancelled")
	if err != nil {
		return fmt.Errorf("compile unclaimed Task cancellation: %w", err)
	}
	cancellation, err := taskCancellationCause(run, taskKernelCancel)
	if err != nil {
		return fmt.Errorf("compile unclaimed Task cancellation origin: %w", err)
	}
	_, err = session.Cancel(ctx, failure, cancellation, execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterprisetask.StateProjectionHandlerKey, IdempotencyKey: taskProjectionIdempotencyKey(run, session.State().Sequence()+1), Payload: payload,
	}}})
	if err != nil {
		return fmt.Errorf("commit unclaimed Task cancellation: %w", err)
	}
	return nil
}

func (s *TaskStateService) commitTaskProjection(ctx context.Context, session *execution.RunSession, run agentmodel.AgentTaskRun, expectedStatus agentmodel.AgentTaskRunStatus, owner string, token int64, transition taskKernelTransition, failureClass harness.FailureClass, failureCode string) error {
	projection := enterprisetask.StateProjection{Run: run, ExpectedStatus: expectedStatus, LeaseOwner: strings.TrimSpace(owner), Fence: token}
	if !projection.Valid() {
		return fmt.Errorf("Task state projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, projection)
	if err != nil {
		return fmt.Errorf("freeze Task state projection: %w", err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterprisetask.StateProjectionHandlerKey, IdempotencyKey: taskProjectionIdempotencyKey(run, session.State().Sequence()+1), Payload: payload,
	}}}
	switch transition {
	case taskKernelWaitApproval:
		_, err = session.Wait(ctx, harness.WaitStateApproval, participants)
	case taskKernelScheduleRetry:
		if run.NextAttemptAt == nil {
			return fmt.Errorf("Task retry schedule is missing next-attempt time")
		}
		_, err = session.ScheduleRetry(ctx, *run.NextAttemptAt, participants)
	case taskKernelComplete:
		if session.State().Status() == harness.RunStateWaiting {
			_, err = session.CompleteWait(ctx, harness.WaitStateApproval, participants)
		} else {
			_, err = session.Complete(ctx, participants)
		}
	case taskKernelFail, taskKernelCancel, taskKernelTimeout:
		failure, failureErr := harness.NewEffectFailure(failureClass, stableTaskFailureCode(failureCode, transition))
		if failureErr != nil {
			return fmt.Errorf("compile Task terminal failure: %w", failureErr)
		}
		switch transition {
		case taskKernelFail:
			_, err = session.Fail(ctx, failure, participants)
		case taskKernelCancel:
			cancellation, cancellationErr := taskCancellationCause(run, transition)
			if cancellationErr != nil {
				return fmt.Errorf("compile Task cancellation origin: %w", cancellationErr)
			}
			_, err = session.Cancel(ctx, failure, cancellation, participants)
		case taskKernelTimeout:
			cancellation, cancellationErr := taskCancellationCause(run, transition)
			if cancellationErr != nil {
				return fmt.Errorf("compile Task timeout origin: %w", cancellationErr)
			}
			_, err = session.Timeout(ctx, failure, cancellation, participants)
		}
	default:
		return fmt.Errorf("Task Kernel transition is invalid")
	}
	if err != nil {
		return fmt.Errorf("commit Task Kernel transition: %w", err)
	}
	return nil
}

func taskCancellationCause(run agentmodel.AgentTaskRun, transition taskKernelTransition) (harness.CancellationCause, error) {
	kind := harness.CancellationKindTimeout
	requestedAt := run.UpdatedAt.UTC()
	if transition == taskKernelCancel {
		kind = harness.CancellationKindUserRequest
		if run.CancelRequestedAt != nil {
			requestedAt = run.CancelRequestedAt.UTC()
		}
	}
	return harness.NewCancellationCause(kind, requestedAt.UnixMilli())
}

func taskProjectionIdempotencyKey(run agentmodel.AgentTaskRun, revision uint64) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("task-state\x00%s\x00%s\x00%d\x00%d", run.TenantID, run.ID, run.Revision, revision)))
	return "task-state:" + hex.EncodeToString(digest[:])
}

func stableTaskFailureCode(code string, transition taskKernelTransition) string {
	code = strings.TrimSpace(code)
	if code != "" {
		return code
	}
	switch transition {
	case taskKernelCancel:
		return "agent.task.cancelled"
	case taskKernelTimeout:
		return "agent.task.timeout"
	default:
		return "agent.task.failed"
	}
}

func taskFailureClass(class string, retryable bool) (harness.FailureClass, error) {
	failureClass := harness.FailureClass(strings.TrimSpace(class))
	if !failureClass.Valid() || failureClass == harness.FailureClassUncertain || failureClass == harness.FailureClassCanceled {
		return "", fmt.Errorf("Task failure class %q is invalid", class)
	}
	if retryable != (failureClass == harness.FailureClassRetryable) {
		return "", fmt.Errorf("Task retryable=%t conflicts with failure class %q", retryable, failureClass)
	}
	return failureClass, nil
}

func taskTerminalKernelTransition(status agentmodel.AgentTaskRunStatus) (taskKernelTransition, harness.FailureClass) {
	switch status {
	case agentmodel.AgentTaskRunCancelled:
		return taskKernelCancel, harness.FailureClassCanceled
	case agentmodel.AgentTaskRunFailed, agentmodel.AgentTaskRunDeadLetter:
		return taskKernelFail, harness.FailureClassTerminal
	default:
		return taskKernelComplete, ""
	}
}
