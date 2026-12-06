package saas

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/harness"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	server "github.com/domainry/domainry-agent/internal/transport/http/saas"
	_ "modernc.org/sqlite"
)

type repositoryRunner struct{}

func (repositoryRunner) Start(context.Context, agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunAccepted}, nil
}
func (repositoryRunner) Poll(context.Context, string, string) (agentsdk.TaskResult, error) {
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunRunning}, nil
}
func (repositoryRunner) Cancel(context.Context, string, string) (agentsdk.TaskResult, error) {
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunCancelled}, nil
}
func (repositoryRunner) Run(context.Context, agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	return agentsdk.InteractiveResult{}, nil
}

func TestSaaSBindingPersistsDefinitionsStateAndWorkerRunsRemotely(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := agentinfra.EnsureSchema(t.Context(), db, "sqlite", ""); err != nil {
		t.Fatal(err)
	}
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentinfra.NewAgentStore(db, renderer, "sqlite", "remote-test")
	if err != nil {
		t.Fatal(err)
	}
	repositories := agentstore.NewRepositories(store)
	projectors, err := agentstore.TaskHarnessProjectionHandlers(repositories.TaskRunStore())
	if err != nil {
		t.Fatal(err)
	}
	if err = repositories.TaskRunStore().BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	runner := repositoryRunner{}
	agentServer, err := server.New(server.Config{APIKey: "secret", Runner: runner, Interactive: runner, Repositories: repositories, Lifecycle: repositories.LifecycleBatchRepository()})
	if err != nil {
		t.Fatal(err)
	}
	repositoryHandler := agentServer.Handler()
	httpServer := httptest.NewServer(repositoryHandler)
	defer httpServer.Close()
	host := newRemoteHost(t, "runtime-a")
	bindingValue, err := NewFactory(Options{BaseURL: httpServer.URL, APIKey: "secret", Client: httpServer.Client()}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime-a"}, host)
	if err != nil {
		t.Fatal(err)
	}
	binding := bindingValue.(*binding)
	t.Cleanup(func() { _ = binding.Close(context.Background()) })
	definitions := binding.DefinitionRepository()
	snapshot := agentpersistence.DefinitionSnapshot{SchemaVersion: "1", SchemaHash: "hash", SourceKind: "manifest", SourceID: "app-a", Agents: []agentsdk.AgentSchema{{Key: "assistant", Name: "Assistant"}}}
	if err := definitions.SyncDefinitions(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	loaded, err := definitions.DefinitionSnapshot(t.Context())
	if err != nil || len(loaded.Agents) != 1 {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
	state := binding.AgentStateRepository()
	record := agentstate.AgentStateRecord{TenantID: "tenant-a", Kind: "session", Key: "one", Payload: []byte(`{"archived":false}`), UpdatedAt: 1}
	if err := state.Put(t.Context(), record.TenantID, record); err != nil {
		t.Fatal(err)
	}
	if _, found, err := state.Get(t.Context(), record.TenantID, record.Kind, record.Key); err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	deleted, err := binding.client.DeleteLifecycleCandidates(t.Context(), record.TenantID, []dataaccess.LifecycleDeleteCandidate{{
		ResourceType: "agent.state", ResourceID: "session:" + record.Key, StateKind: record.Kind, StateKey: record.Key, StateUpdatedAt: record.UpdatedAt,
	}})
	if err != nil || deleted != 1 {
		t.Fatalf("remote lifecycle deleted=%d err=%v", deleted, err)
	}
	if _, found, err := state.Get(t.Context(), record.TenantID, record.Kind, record.Key); err != nil || found {
		t.Fatalf("deleted state found=%v err=%v", found, err)
	}
	tasks := binding.AgentTaskRunRepository()
	ctx := agentsdk.WithAuthorizedServiceAction(t.Context(), agentsdk.ActionAgentTaskExecutionStart, agentsdk.AgentRuntimeServiceAudience)
	result, err := binding.TaskRunner().Start(ctx, agentsdk.TaskRequest{
		TaskRunID: "run-a", TenantID: "tenant-a", IdempotencyKey: "idem-a", MaxAttempts: 2,
		Input: map[string]any{},
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
			AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	})
	if err != nil || result.Status != agentsdk.ProviderRunAccepted {
		t.Fatalf("start=%#v err=%v", result, err)
	}
	run, found, err := tasks.Get(t.Context(), "tenant-a", "run-a")
	if err != nil || !found || run.Status != agentstate.AgentTaskRunPending {
		t.Fatalf("run=%#v found=%v err=%v", run, found, err)
	}
	worker, ok := binding.taskState.(interface {
		ClaimNextForWorker(context.Context, agentpersistence.SystemScope, string, time.Duration) (agentpersistence.AgentTaskClaim, bool, error)
	})
	if !ok {
		t.Fatal("SaaS Task state omitted the system worker claim operation")
	}
	claim, found, err := worker.ClaimNextForWorker(t.Context(), agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "test"}, "worker", time.Minute)
	if err != nil || !found || claim.Run.ID != "run-a" {
		t.Fatalf("claim=%#v found=%v err=%v", claim, found, err)
	}
	committed, stateFound, err := binding.tasks.LoadCommittedState(t.Context(), "task", "tenant-a", harness.RunID(run.ID))
	if err != nil || !stateFound || committed.State.Status() != harness.RunStateRunning {
		t.Fatalf("remote committed state=%+v found=%v err=%v", committed, stateFound, err)
	}
	completed, err := binding.taskState.Complete(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, agentpersistence.AgentTaskRunCompletion{
		Status: agentstate.AgentTaskRunSucceeded, Outcome: "success", Output: map[string]any{"summary": "remote atomic commit"},
	})
	if err != nil || completed.Status != agentstate.AgentTaskRunSucceeded {
		t.Fatalf("completed=%+v err=%v", completed, err)
	}
	var productStatus, kernelStatus string
	var terminalJournals int
	if err = db.QueryRowContext(t.Context(), `SELECT status, kernel_status FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, run.ID).Scan(&productStatus, &kernelStatus); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'complete'`, run.ID).Scan(&terminalJournals); err != nil {
		t.Fatal(err)
	}
	if productStatus != string(agentstate.AgentTaskRunSucceeded) || kernelStatus != string(harness.RunStateCompleted) || terminalJournals != 1 {
		t.Fatalf("remote atomic state product=%s kernel=%s terminal_journals=%d", productStatus, kernelStatus, terminalJournals)
	}
	loadedRun, found, err := tasks.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found || loadedRun.ID != run.ID || loadedRun.Status != agentstate.AgentTaskRunSucceeded {
		t.Fatalf("loaded=%#v found=%v err=%v", loadedRun, found, err)
	}
}
