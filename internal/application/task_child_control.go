package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

const (
	taskChildControlBatchSize = 100
	taskChildControlLease     = 30 * time.Second
	taskChildControlRetry     = time.Second
)

// ProcessNextChildControls claims one durable Task-namespace batch, compiles
// all ready child transitions in memory, and commits them with one
// CommitDecisionBatch. It never loops RequestCancel or CommitDecision.
func (s *TaskStateService) ProcessNextChildControls(ctx context.Context) (worked bool, returnErr error) {
	if s == nil || s.now == nil {
		return false, fmt.Errorf("Task child control processor is unavailable")
	}
	if s.childControlErr != nil || s.childControls == nil {
		return false, fmt.Errorf("initialize Task child control processor: %w", s.childControlErr)
	}
	now := s.now().UTC()
	candidates, claimed, err := s.childControls.ClaimPendingTaskChildControls(ctx, now, taskChildControlLease, taskChildControlBatchSize)
	if err != nil || !claimed {
		return false, err
	}
	if len(candidates) == 0 {
		return true, nil
	}
	claimToken := candidates[0].ClaimToken
	releaseCode := ""
	defer func() {
		releaseErr := s.childControls.ReleaseTaskChildControls(ctx, claimToken, now.Add(taskChildControlRetry), releaseCode)
		if releaseErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("release Task child control claim: %w", releaseErr))
		}
	}()
	requests := make([]harness.CommitRequest, 0, len(candidates))
	blocked := false
	for _, candidate := range candidates {
		if candidate.ClaimToken != claimToken || !candidate.Valid() {
			releaseCode = "child_control_candidate_invalid"
			return true, harness.ErrCommitInvalid
		}
		request, ready, prepareErr := prepareTaskChildControl(candidate, now)
		if prepareErr != nil {
			releaseCode = "child_control_decision_failed"
			return true, prepareErr
		}
		if !ready {
			blocked = true
			continue
		}
		requests = append(requests, request)
	}
	if len(requests) > 0 {
		if _, err = s.childControls.CommitDecisionBatch(ctx, requests); err != nil {
			releaseCode = "child_control_commit_failed"
			return true, fmt.Errorf("commit Task child control batch: %w", err)
		}
	}
	if blocked {
		releaseCode = "child_control_effect_unsettled"
	}
	return true, nil
}

func prepareTaskChildControl(candidate enterprisetask.ChildControlCandidate, now time.Time) (harness.CommitRequest, bool, error) {
	if !candidate.Valid() || now.IsZero() {
		return harness.CommitRequest{}, false, harness.ErrCommitInvalid
	}
	state := candidate.Committed.State
	run := candidate.Run
	if state.Status().Terminal() || run.Status.Terminal() {
		return harness.CommitRequest{}, false, harness.ErrCommitInvalid
	}
	var signal harness.Signal
	terminalStatus := agentmodel.AgentTaskRunCancelled
	outcome, errorCode := "cancelled", "agent.task.parent_cancelled"
	cancellationKind := harness.CancellationKindParentCancelled
	requestedAt := candidate.Control.RequestedAt
	if candidate.Control.Kind == harness.ChildControlTimeout && state.Status() != harness.RunStateQueued {
		terminalStatus, outcome, errorCode = agentmodel.AgentTaskRunFailed, "error", "agent.task.parent_timed_out"
		cancellationKind = harness.CancellationKindParentTimedOut
	} else {
		cause := candidate.Control.Cause
		if candidate.Control.Kind == harness.ChildControlTimeout {
			var err error
			cause, err = harness.NewEffectFailure(harness.FailureClassCanceled, "parent_timed_out_before_start")
			if err != nil {
				return harness.CommitRequest{}, false, err
			}
			errorCode = "agent.task.parent_timed_out"
			cancellationKind = harness.CancellationKindParentTimedOut
		}
		cancellation, cancellationErr := harness.NewCancellationCause(cancellationKind, requestedAt)
		if cancellationErr != nil {
			return harness.CommitRequest{}, false, fmt.Errorf("compile Task child cancellation cause: %w", cancellationErr)
		}
		signal = harness.CancelSignal{Sequence: state.Sequence() + 1, OccurredAt: now.UnixMilli(), Cause: cause, Cancellation: cancellation}
	}
	if candidate.Control.Kind == harness.ChildControlTimeout && state.Status() != harness.RunStateQueued {
		cancellation, cancellationErr := harness.NewCancellationCause(cancellationKind, requestedAt)
		if cancellationErr != nil {
			return harness.CommitRequest{}, false, fmt.Errorf("compile Task child timeout cause: %w", cancellationErr)
		}
		signal = harness.TimeoutSignal{Sequence: state.Sequence() + 1, OccurredAt: now.UnixMilli(), Cause: candidate.Control.Cause, Cancellation: cancellation}
	}
	decision, err := harness.NewStateMachineKernel().Advance(state, signal)
	if errors.Is(err, harness.ErrEffectUnsettled) {
		return harness.CommitRequest{}, false, nil
	}
	if err != nil {
		return harness.CommitRequest{}, false, fmt.Errorf("decide Task child control for Run %q: %w", run.ID, err)
	}
	run.CancelRequestedAt = timePointer(time.UnixMilli(candidate.Control.RequestedAt).UTC())
	run.CancellationReason = candidate.Control.Cause.Code()
	run.Status, run.Outcome, run.LastErrorCode = terminalStatus, outcome, errorCode
	run.Approval, run.NextAttemptAt = nil, nil
	run.UpdatedAt, run.CompletedAt, run.Revision = now, timePointer(now), run.Revision+1
	projection := enterprisetask.StateProjection{
		Run: run, ExpectedStatus: candidate.Run.Status,
		LeaseOwner: candidate.Committed.Fence.Owner, Fence: candidate.Committed.Fence.Token,
	}
	if !projection.Valid() {
		return harness.CommitRequest{}, false, fmt.Errorf("Task child control projection is invalid")
	}
	payload, err := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, projection)
	if err != nil {
		return harness.CommitRequest{}, false, fmt.Errorf("freeze Task child control projection: %w", err)
	}
	request := harness.CommitRequest{
		RunNamespace: enterprisetask.RunNamespace, ScopeKey: candidate.Control.ChildScopeKey,
		ExpectedRevision: candidate.Committed.Revision, Fence: candidate.Committed.Fence, Decision: decision,
		Projections: []harness.ProjectionMutation{{
			HandlerKey:     enterprisetask.StateProjectionHandlerKey,
			IdempotencyKey: taskProjectionIdempotencyKey(run, decision.Transition.After.Sequence()), Payload: payload,
		}},
	}
	if err = request.Validate(); err != nil {
		return harness.CommitRequest{}, false, err
	}
	return request, true, nil
}

func timePointer(value time.Time) *time.Time {
	value = value.UTC()
	return &value
}
