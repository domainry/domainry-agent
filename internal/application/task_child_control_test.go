package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskChildControlRepositoryStub struct {
	candidates []enterprisetask.ChildControlCandidate
	claimed    bool
	commitErr  error
	releaseErr error

	claimCalls   int
	commitCalls  int
	releaseCalls int
	requests     []harness.CommitRequest
	releaseToken string
	releaseCode  string
}

func (stub *taskChildControlRepositoryStub) ClaimPendingTaskChildControls(context.Context, time.Time, time.Duration, int) ([]enterprisetask.ChildControlCandidate, bool, error) {
	stub.claimCalls++
	return append([]enterprisetask.ChildControlCandidate(nil), stub.candidates...), stub.claimed, nil
}

func (stub *taskChildControlRepositoryStub) CommitDecisionBatch(_ context.Context, requests []harness.CommitRequest) ([]harness.CommitReceipt, error) {
	stub.commitCalls++
	stub.requests = append([]harness.CommitRequest(nil), requests...)
	return nil, stub.commitErr
}

func (stub *taskChildControlRepositoryStub) ReleaseTaskChildControls(_ context.Context, token string, _ time.Time, code string) error {
	stub.releaseCalls++
	stub.releaseToken, stub.releaseCode = token, code
	return stub.releaseErr
}

func TestTaskChildControlProcessorUsesOneBatchForOneTenAndOneHundredChildren(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("children_%d", size), func(t *testing.T) {
			stub := &taskChildControlRepositoryStub{claimed: true, candidates: taskChildControlCandidates(t, size, now)}
			service := &TaskStateService{childControls: stub, now: func() time.Time { return now }}
			worked, err := service.ProcessNextChildControls(t.Context())
			if err != nil || !worked {
				t.Fatalf("worked=%t err=%v", worked, err)
			}
			if stub.claimCalls != 1 || stub.commitCalls != 1 || stub.releaseCalls != 1 || len(stub.requests) != size {
				t.Fatalf("claim=%d commit_batch=%d release=%d requests=%d want=%d", stub.claimCalls, stub.commitCalls, stub.releaseCalls, len(stub.requests), size)
			}
			if stub.releaseToken != "control-claim" || stub.releaseCode != "" {
				t.Fatalf("release token=%q code=%q", stub.releaseToken, stub.releaseCode)
			}
			for index, request := range stub.requests {
				if err = request.Validate(); err != nil {
					t.Fatalf("request %d invalid: %v", index, err)
				}
				if len(request.Projections) != 1 || request.Decision.Transition.After.Status() != harness.RunStateCancelled {
					t.Fatalf("request %d projections=%d status=%s", index, len(request.Projections), request.Decision.Transition.After.Status())
				}
				var projection enterprisetask.StateProjection
				if err = json.Unmarshal(request.Projections[0].Payload.Payload(), &projection); err != nil {
					t.Fatal(err)
				}
				if projection.Run.Status != agentmodel.AgentTaskRunCancelled || projection.Run.CancellationReason != "parent_cancelled" || projection.Run.CompletedAt == nil {
					t.Fatalf("request %d Task projection=%+v", index, projection.Run)
				}
			}
		})
	}
}

func TestTaskChildControlProcessorPreservesCommitAndReleaseErrors(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	commitErr := errors.New("batch commit failed")
	releaseErr := errors.New("claim release failed")
	stub := &taskChildControlRepositoryStub{
		claimed: true, candidates: taskChildControlCandidates(t, 2, now), commitErr: commitErr, releaseErr: releaseErr,
	}
	service := &TaskStateService{childControls: stub, now: func() time.Time { return now }}
	worked, err := service.ProcessNextChildControls(t.Context())
	if !worked || !errors.Is(err, commitErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("worked=%t err=%v", worked, err)
	}
	if stub.commitCalls != 1 || stub.releaseCalls != 1 || stub.releaseCode != "child_control_commit_failed" {
		t.Fatalf("commit_batch=%d release=%d code=%q", stub.commitCalls, stub.releaseCalls, stub.releaseCode)
	}
}

func TestTaskChildControlProcessorReleasesExecutingEffectWithoutHidingIt(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	candidate := taskChildControlCandidates(t, 1, now)[0]
	kernel := harness.NewStateMachineKernel()
	started, err := kernel.Advance(candidate.Committed.State, harness.StartSignal{Sequence: 1, OccurredAt: now.Add(-3 * time.Second).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	input, err := harness.FreezeInputSnapshot("test.child-control-effect", 1, map[string]any{"index": 0})
	if err != nil {
		t.Fatal(err)
	}
	effect := harness.EffectRequest{ID: "effect-running", IdempotencyKey: "child-control:effect-running", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
	dispatched, err := kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: now.Add(-2 * time.Second).UnixMilli(), Requests: []harness.EffectRequest{effect}})
	if err != nil {
		t.Fatal(err)
	}
	executing, err := kernel.Advance(dispatched.Transition.After, harness.EffectStartedSignal{Sequence: 3, OccurredAt: now.Add(-time.Second).UnixMilli(), EffectID: effect.ID})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Committed.State = executing.Transition.After
	candidate.Committed.Revision = 3
	candidate.Run.Status = agentmodel.AgentTaskRunRunning
	candidate.Run.Revision = 4
	stub := &taskChildControlRepositoryStub{claimed: true, candidates: []enterprisetask.ChildControlCandidate{candidate}}
	service := &TaskStateService{childControls: stub, now: func() time.Time { return now }}
	worked, err := service.ProcessNextChildControls(t.Context())
	if err != nil || !worked || stub.commitCalls != 0 || stub.releaseCalls != 1 || stub.releaseCode != "child_control_effect_unsettled" {
		t.Fatalf("worked=%t commit_batch=%d release=%d code=%q err=%v", worked, stub.commitCalls, stub.releaseCalls, stub.releaseCode, err)
	}
}

func taskChildControlCandidates(t *testing.T, size int, now time.Time) []enterprisetask.ChildControlCandidate {
	t.Helper()
	cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	candidates := make([]enterprisetask.ChildControlCandidate, size)
	for index := range candidates {
		runID := fmt.Sprintf("controlled-task-%03d", index)
		tenantID := fmt.Sprintf("tenant-%03d", index)
		state, stateErr := harness.NewState(harness.RunID(runID))
		if stateErr != nil {
			t.Fatal(stateErr)
		}
		candidates[index] = enterprisetask.ChildControlCandidate{
			ClaimToken: "control-claim",
			Control: harness.ChildControlRequest{
				ParentNamespace: "conversation", ParentScopeKey: "parent-scope", ParentRunID: "parent-run", ParentEffectID: harness.EffectID(fmt.Sprintf("parent-effect-%03d", index)),
				ParentRevision: 2, ParentCommitDigest: harness.NewDigest([]byte("parent-commit")),
				ChildNamespace: enterprisetask.RunNamespace, ChildScopeKey: tenantID, ChildRunID: harness.RunID(runID),
				Kind: harness.ChildControlCancel, Cause: cause, RequestedAt: now.Add(-time.Second).UnixMilli(),
			},
			Run: agentmodel.AgentTaskRun{
				ID: runID, TenantID: tenantID, TaskKey: "controlled", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending,
				MaxAttempts: 1, IdempotencyKey: "controlled:" + runID, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute), Revision: 1,
			},
			Committed: harness.CommittedState{
				RunNamespace: enterprisetask.RunNamespace, ScopeKey: tenantID, Revision: 0,
				Fence: harness.LeaseFence{Owner: "task-control-worker", Token: 1}, Digest: harness.NewDigest([]byte("task-admission:" + runID)), State: state,
			},
		}
	}
	return candidates
}
