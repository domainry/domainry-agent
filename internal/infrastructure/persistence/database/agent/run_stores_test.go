package agent

import (
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

func agentTestRunStores(t *testing.T, commits harnessports.CommitDecisionStore, preparedEffects harnessports.PreparedEffectStore) harnessports.RunStores {
	t.Helper()
	stores, err := harnessports.NewRunStores(commits, preparedEffects)
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

func agentTestRunEnvelope(t *testing.T, runID string, mode harness.RunMode) harness.RunEnvelope {
	return agentTestRunEnvelopeWithRetry(t, runID, mode, harness.NoRetryPolicy())
}

func agentTestRunEnvelopeWithRetry(t *testing.T, runID string, mode harness.RunMode, retry harness.RetryPolicy) harness.RunEnvelope {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("agent.persistence.test-input", 1, map[string]any{"run_id": runID})
	if err != nil {
		t.Fatal(err)
	}
	reference := func(key string) harness.SnapshotRef {
		return harness.SnapshotRef{Key: key, Version: "1", Digest: harness.NewDigest([]byte(key + ":1"))}
	}
	spec, err := harness.NewHarnessSpecSnapshot(reference("test-agent"), reference("test-model"), reference("test-tools"), harness.DisabledMemoryPolicy(), harness.NewDigest([]byte("test-handler")))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewRunPolicySnapshotWithRetryPolicy("test-policy:1", map[string]any{"test": true}, retry, harness.DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := harness.NewRunEnvelope(harness.RunID(runID), mode, input, spec, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func createAgentTestTaskRun(t *testing.T, repository *AgentTaskRunStore, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	t.Helper()
	return repository.CreateTaskRun(t.Context(), run, agentTestRunEnvelope(t, run.ID, harness.RunModeTask))
}

func createAgentTestInteractiveRun(t *testing.T, repository *AgentTaskRunStore, run agentmodel.AgentInteractiveRun) (agentmodel.AgentInteractiveRun, bool, error) {
	t.Helper()
	return repository.CreateInteractiveHarnessRun(t.Context(), run, agentTestRunEnvelope(t, run.ID, harness.RunModeInteractive))
}

func scheduleAgentTestTaskRetry(t *testing.T, repository *AgentTaskRunStore, run agentmodel.AgentTaskRun, readyAt time.Time) {
	t.Helper()
	committed, found, err := repository.LoadCommittedState(t.Context(), enterprisetask.RunNamespace, enterprisetask.RunScopeKey(run.TenantID), harness.RunID(run.ID))
	if err != nil || !found {
		t.Fatalf("load Task retry Kernel state found=%t err=%v", found, err)
	}
	if committed.State.Status() != harness.RunStateRunning || run.Status != agentmodel.AgentTaskRunRetryScheduled || run.NextAttemptAt == nil {
		t.Fatalf("invalid Task retry fixture state kernel=%s product=%s next=%v", committed.State.Status(), run.Status, run.NextAttemptAt)
	}
	if run.Revision < 1 {
		run.Revision = 1
	}
	payload, err := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, enterprisetask.StateProjection{
		Run: run, ExpectedStatus: agentmodel.AgentTaskRunRunning, LeaseOwner: committed.Fence.Owner, Fence: committed.Fence.Token,
	})
	if err != nil {
		t.Fatal(err)
	}
	occurredAt := committed.State.UpdatedAtUnixMilli() + 1
	decision, err := harness.NewStateMachineKernel().Advance(committed.State, harness.ScheduleRetrySignal{
		Sequence: committed.State.Sequence() + 1, OccurredAt: occurredAt, ReadyAt: readyAt.UTC().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = repository.CommitDecision(t.Context(), harness.CommitRequest{
		RunNamespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(run.TenantID), ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: decision,
		Projections: []harness.ProjectionMutation{{HandlerKey: enterprisetask.StateProjectionHandlerKey, IdempotencyKey: "task-retry:" + run.ID, Payload: payload}},
	})
	if err != nil {
		t.Fatalf("commit Task retry fixture: %v", err)
	}
}

func agentTestDurableJSON(t *testing.T, value any) []byte {
	t.Helper()
	payload, err := marshalDurableJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
