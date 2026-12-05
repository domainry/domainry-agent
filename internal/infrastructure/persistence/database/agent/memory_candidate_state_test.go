package agent

import (
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
)

func testMemoryCandidate(id string) agentsdk.AgentMemoryCandidate {
	return agentsdk.AgentMemoryCandidate{
		ID: id, Kind: agentsdk.ConversationMemoryKindUserPreference, Scope: agentsdk.ConversationMemoryScopeTenant,
		Title: "Response style", Content: "Lead with the conclusion", Confidence: 0.95,
	}
}

func TestAgentTaskMemoryCandidateDeliveryIsDurablyDiscoverable(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	state := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	request := agentsdk.TaskRequest{
		TaskRunID: "memory-task-run", TenantID: "tenant-a", IdempotencyKey: "memory-task-idempotency", MaxAttempts: 1,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	}
	run, replayed, err := state.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		IdempotencyKey: request.IdempotencyKey, MaxAttempts: request.MaxAttempts,
	}, compileHarnessTaskRun(t, request))
	if err != nil || replayed {
		t.Fatalf("create replayed=%v err=%v", replayed, err)
	}
	claim, found, err := state.ClaimTask(t.Context(), run.TenantID, run.ID, "memory-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	snapshot := agentsdk.MemoryContextSnapshot{
		ID: "memory-context-fixture", Consumer: agentsdk.AgentMemoryConsumerTask, QueryHash: "query-hash", ContentHash: "content-hash",
		Receipts: []agentsdk.MemoryContextReceipt{{ProviderKey: "personal", MemoryID: "memory-context-item", Revision: "1", Decision: agentsdk.AgentMemoryDecisionSelected, Reasons: []string{"relevant"}, ContentHash: "item-hash"}},
		Ranking:  &agentsdk.MemoryContextRankingEvidence{Ranker: "fixture", CandidateCount: 1, ScoreCount: 1, ScoresHash: "scores-hash", Usage: map[string]any{"input_tokens": float64(2)}},
		FrozenAt: now,
	}
	claim.Run, err = state.FreezeMemoryContext(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, snapshot)
	if err != nil || claim.Run.Evidence.Memory == nil || claim.Run.Evidence.Memory.SnapshotID != snapshot.ID {
		t.Fatalf("frozen Memory context=%+v err=%v", claim.Run.Evidence.Memory, err)
	}
	var memoryPresent, memoryDegraded bool
	var memoryFrozenAt, memoryCandidates, memorySelected, memorySelectedBytes int64
	if err = database.QueryRowContext(t.Context(), "SELECT task_memory_present,task_memory_frozen_at,task_memory_candidate_count,task_memory_selected_count,task_memory_selected_bytes,task_memory_degraded FROM "+agentRunTable+" WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindTask, run.TenantID, run.ID).Scan(&memoryPresent, &memoryFrozenAt, &memoryCandidates, &memorySelected, &memorySelectedBytes, &memoryDegraded); err != nil {
		t.Fatal(err)
	}
	if !memoryPresent || memoryFrozenAt != now.UnixMilli() || memoryCandidates != 1 || memorySelected != 0 || memorySelectedBytes != 0 || memoryDegraded {
		t.Fatalf("Task Memory physical projection present=%t frozen=%d candidates=%d selected=%d bytes=%d degraded=%t", memoryPresent, memoryFrozenAt, memoryCandidates, memorySelected, memorySelectedBytes, memoryDegraded)
	}
	monitoring := newTestConversationStore(t, store)
	monitoringSnapshot, err := monitoring.AgentMonitoringSnapshot(t.Context(), now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if monitoringSnapshot.Memory.Queries != 1 || monitoringSnapshot.Memory.NonEmpty != 0 || monitoringSnapshot.Memory.CandidateCount != 1 || monitoringSnapshot.Memory.SelectedCount != 0 {
		t.Fatalf("Task Memory SLI=%+v", monitoringSnapshot.Memory)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET task_memory_selected_count=1 WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindTask, run.TenantID, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repository.Get(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "physical projection drift") {
		t.Fatalf("corrupted Task Memory physical projection was accepted: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET task_memory_selected_count=0 WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindTask, run.TenantID, run.ID); err != nil {
		t.Fatal(err)
	}
	candidate := testMemoryCandidate("task-candidate")
	commitTaskProviderOperationFixtureWithCandidates(t, repository, claim, "provider-memory-run", nil, []agentsdk.AgentMemoryCandidate{candidate})
	running, found, err := repository.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found || running.Evidence.Memory == nil || running.Evidence.Memory.SnapshotID != snapshot.ID || len(running.Evidence.Memory.Receipts) != 1 || running.Evidence.Memory.Ranking == nil || len(running.Evidence.Memory.Candidates) != 1 {
		t.Fatalf("Provider Memory candidates were not projected: run=%+v found=%v err=%v", running, found, err)
	}
	now = now.Add(time.Second)
	completed, err := state.Complete(t.Context(), running, claim.Lease.Owner, claim.Lease.FencingToken, agentpersistence.AgentTaskRunCompletion{
		Status: agentmodel.AgentTaskRunSucceeded, Outcome: "success", Evidence: running.Evidence,
	})
	if err != nil || !completed.Status.Terminal() {
		t.Fatalf("complete=%+v err=%v", completed, err)
	}
	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "memory candidate recovery test"}
	pending, err := repository.ListAgentTaskRunsForWorker(t.Context(), scope, agentpersistence.AgentTaskRunFilter{MemoryCandidatesPending: true, Limit: 10})
	if err != nil || len(pending) != 1 || pending[0].Evidence.Memory == nil || len(pending[0].Evidence.Memory.Candidates) != 1 {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	failed := []agentsdk.AgentMemoryCandidateReceipt{{CandidateID: candidate.ID, Disposition: agentsdk.AgentMemoryCandidateFailed, Reason: "sink_unavailable"}}
	if _, err = repository.SaveAgentTaskMemoryCandidateReceipts(t.Context(), pending[0], failed); err != nil {
		t.Fatal(err)
	}
	if pending, err = repository.ListAgentTaskRunsForWorker(t.Context(), scope, agentpersistence.AgentTaskRunFilter{MemoryCandidatesPending: true, Limit: 10}); err != nil || len(pending) != 1 || len(pending[0].Evidence.Memory.CandidateReceipts) != 1 {
		t.Fatalf("failed Memory receipt was not durably retryable: pending=%+v err=%v", pending, err)
	}
	receipts := []agentsdk.AgentMemoryCandidateReceipt{{CandidateID: "task-candidate", Disposition: "auto_approved", MemoryID: "memory-1", Revision: "1"}}
	if _, err = repository.SaveAgentTaskMemoryCandidateReceipts(t.Context(), pending[0], receipts); err != nil {
		t.Fatal(err)
	}
	if pending, err = repository.ListAgentTaskRunsForWorker(t.Context(), scope, agentpersistence.AgentTaskRunFilter{MemoryCandidatesPending: true, Limit: 10}); err != nil || len(pending) != 0 {
		t.Fatalf("delivered task remained pending: %+v err=%v", pending, err)
	}
	var receiptRows int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+agentTaskMemoryReceiptTable+" WHERE scope_key=? AND run_id=?", run.TenantID, run.ID).Scan(&receiptRows); err != nil || receiptRows != 1 {
		t.Fatalf("Memory receipt rows=%d err=%v", receiptRows, err)
	}
	var disposition, memoryID, memoryRevision string
	if err = database.QueryRowContext(t.Context(), "SELECT disposition,memory_id,memory_revision FROM "+agentTaskMemoryReceiptTable+" WHERE scope_key=? AND run_id=?", run.TenantID, run.ID).Scan(&disposition, &memoryID, &memoryRevision); err != nil || disposition != agentsdk.AgentMemoryCandidateAutoApproved || memoryID != "memory-1" || memoryRevision != "1" {
		t.Fatalf("Memory receipt disposition=%q memory=%q revision=%q err=%v", disposition, memoryID, memoryRevision, err)
	}
	var payload []byte
	if err = database.QueryRowContext(t.Context(), "SELECT payload_json FROM "+agentRunTable+" WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindTask, run.TenantID, run.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), `"memory":{"`) || strings.Contains(string(payload), `"candidates"`) || strings.Contains(string(payload), `"candidate_receipts"`) {
		t.Fatalf("Task Memory evidence remained duplicated in root JSON: %s", payload)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentTaskMemoryReceiptTable+" SET candidate_ordinal=2 WHERE scope_key=? AND run_id=?", run.TenantID, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repository.Get(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "Memory receipt projection is invalid") {
		t.Fatalf("corrupted Memory receipt projection was accepted: %v", err)
	}
}

func TestConversationMemoryCandidateDeliveryIsDurablyDiscoverable(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "memory-candidate-conversation", MemoryEnabled: true}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "memory-candidate-message", Message: "Remember that I prefer concise answers"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "memory-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	result := agentsdk.ConversationModelResult{
		Content: "Understood.",
		Memory:  &agentsdk.AgentMemoryEvidence{Candidates: []agentsdk.AgentMemoryCandidate{testMemoryCandidate("conversation-candidate")}},
	}
	if err = repository.Finish(t.Context(), claim, result, ""); err != nil {
		t.Fatal(err)
	}
	pending, err := repository.PendingConversationMemoryCandidateDeliveries(t.Context(), authority.RuntimeID, 10)
	if err != nil || len(pending) != 1 || pending[0].Run.ID != run.ID || pending[0].Authority.UserID != authority.UserID {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	receipts := []agentsdk.AgentMemoryCandidateReceipt{{CandidateID: "conversation-candidate", Disposition: "review_required", MemoryID: "memory-2", Revision: "1"}}
	if _, err = repository.RecordConversationMemoryCandidateReceipts(t.Context(), conversation.ID, run.ID, receipts, authority); err != nil {
		t.Fatal(err)
	}
	if pending, err = repository.PendingConversationMemoryCandidateDeliveries(t.Context(), authority.RuntimeID, 10); err != nil || len(pending) != 0 {
		t.Fatalf("delivered conversation remained pending: %+v err=%v", pending, err)
	}
}
