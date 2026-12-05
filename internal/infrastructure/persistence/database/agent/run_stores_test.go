package agent

import (
	"testing"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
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
	policy, err := harness.NewRunPolicySnapshot("test-policy:1", map[string]any{"test": true}, harness.DisabledMemoryPolicy())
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

func agentTestDurableJSON(t *testing.T, value any) []byte {
	t.Helper()
	payload, err := marshalDurableJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
