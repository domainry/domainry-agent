package agent

import (
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func TestActiveHarnessRuntimeGateUsesPhysicalReleaseKernelAndHandlerDigests(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	state := agentapplication.NewTaskStateService(repository)
	request := agentsdk.TaskRequest{
		TaskRunID: "task-runtime-gate", TenantID: "tenant-runtime-gate", IdempotencyKey: "task-runtime-gate-command", MaxAttempts: 1,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	}
	handlerDigest := harnessStoreTestHandlerDigest()
	envelope := compileHarnessTaskRunWithHandler(t, request, handlerDigest)
	created, replayed, err := state.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		MaxAttempts: 1, IdempotencyKey: request.IdempotencyKey,
	}, envelope)
	if err != nil || replayed {
		t.Fatalf("create active Run replayed=%v err=%v", replayed, err)
	}
	var specPhysical, releasePhysical, kernelPhysical, handlerPhysical string
	if err = database.QueryRowContext(t.Context(), `SELECT harness_spec_digest,harness_release_digest,harness_kernel_digest,harness_handler_digest FROM _agent_runs WHERE run_kind='task' AND run_id=?`, created.ID).
		Scan(&specPhysical, &releasePhysical, &kernelPhysical, &handlerPhysical); err != nil {
		t.Fatal(err)
	}
	if specPhysical != string(envelope.Spec().Digest()) || releasePhysical != string(envelope.Spec().ReleaseDigest()) || kernelPhysical != string(harness.CurrentKernelDigest()) || handlerPhysical != string(handlerDigest) {
		t.Fatalf("physical Runtime identity spec=%q release=%q kernel=%q handler=%q", specPhysical, releasePhysical, kernelPhysical, handlerPhysical)
	}
	if err = store.ValidateActiveHarnessRuntime(t.Context(), agentRunKindTask, harness.CurrentKernelDigest(), handlerDigest); err != nil {
		t.Fatalf("matching Runtime rejected: %v", err)
	}
	targetSpec := releaseManifestSpec("rollback-compatible", "rollback-compatible")
	targetSpec.HarnessSpecDigest = string(envelope.Spec().Digest())
	target, targetErr := releasegovernance.NewManifest(targetSpec)
	if targetErr != nil {
		t.Fatal(targetErr)
	}
	if err = store.ValidateTargetRelease(t.Context(), target); err != nil {
		t.Fatalf("compatible rollback target rejected: %v", err)
	}
	incompatible := releaseManifestFixture(t, "rollback-incompatible", "rollback-incompatible")
	if err = store.ValidateTargetRelease(t.Context(), incompatible); !errors.Is(err, releasegovernance.ErrActiveSnapshotIncompatible) {
		t.Fatalf("incompatible active rollback target error=%v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET harness_release_digest=NULL WHERE run_kind='task' AND run_id=?`, created.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.ValidateActiveHarnessRuntime(t.Context(), agentRunKindTask, harness.CurrentKernelDigest(), handlerDigest); err == nil || !strings.Contains(err.Error(), "drain the old deployment first") {
		t.Fatalf("active Run without a physical Release digest was accepted: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET harness_release_digest=? WHERE run_kind='task' AND run_id=?`, releasePhysical, created.ID); err != nil {
		t.Fatal(err)
	}
	mismatch := harness.NewDigest([]byte("breaking-handler-change"))
	if err = store.ValidateActiveHarnessRuntime(t.Context(), agentRunKindTask, harness.CurrentKernelDigest(), mismatch); err == nil || !strings.Contains(err.Error(), "drain the old deployment first") {
		t.Fatalf("breaking Handler change was not rejected: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET kernel_status='completed' WHERE run_kind='task' AND run_id=?`, created.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.ValidateActiveHarnessRuntime(t.Context(), agentRunKindTask, harness.CurrentKernelDigest(), mismatch); err != nil {
		t.Fatalf("zero-active upgrade rejected: %v", err)
	}
	if err = store.ValidateTargetRelease(t.Context(), incompatible); err != nil {
		t.Fatalf("zero-active rollback target rejected: %v", err)
	}
}
