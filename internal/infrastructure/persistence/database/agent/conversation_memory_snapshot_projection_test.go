package agent

import (
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationModelInputProjectsMemoryIdentityIntoPhysicalColumns(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "memory-snapshot-projection", MemoryEnabled: true}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "memory-snapshot-input", Message: "remember"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "memory-projection-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	input := agentsdk.ConversationModelRequest{
		Purpose: "reply", Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "remember"}},
		MemoryContext: &agentsdk.MemoryContextSnapshot{
			ID: "memctx_projection", ContentHash: strings.Repeat("a", 64), FrozenAt: time.Now().UTC(),
			Items: []agentsdk.MemoryContextItem{{ID: "memory-1", Content: "concise answers"}},
			Receipts: []agentsdk.MemoryContextReceipt{
				{MemoryID: "memory-1", Decision: agentsdk.AgentMemoryDecisionSelected},
				{MemoryID: "memory-2", Decision: agentsdk.AgentMemoryDecisionExcluded},
			},
		},
	}
	if _, found, err = repository.ModelInput(t.Context(), claim, &input); err != nil || !found {
		t.Fatalf("freeze model input found=%v err=%v", found, err)
	}
	var snapshotID, contentHash string
	var present, degraded bool
	var frozenAt, candidates, selected, selectedBytes int64
	if err = database.QueryRowContext(t.Context(), "SELECT memory_snapshot_id,memory_content_hash,memory_present,memory_frozen_at,memory_candidate_count,memory_selected_count,memory_selected_bytes,memory_degraded FROM "+conversationStepInputTable+" WHERE owner_key=? AND conversation_id=? AND run_id=? AND step_no=-1", conversationOwner(authority), conversation.ID, run.ID).Scan(&snapshotID, &contentHash, &present, &frozenAt, &candidates, &selected, &selectedBytes, &degraded); err != nil {
		t.Fatal(err)
	}
	if snapshotID != input.MemoryContext.ID || contentHash != input.MemoryContext.ContentHash || !present || frozenAt != input.MemoryContext.FrozenAt.UnixMilli() || candidates != 2 || selected != 1 || selectedBytes != int64(len("concise answers")) || degraded {
		t.Fatalf("physical Memory projection=%q/%q present=%t frozen=%d candidates=%d selected=%d bytes=%d degraded=%t", snapshotID, contentHash, present, frozenAt, candidates, selected, selectedBytes, degraded)
	}
	monitoring, err := repository.AgentMonitoringSnapshot(t.Context(), input.MemoryContext.FrozenAt.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if monitoring.Memory.Queries != 1 || monitoring.Memory.NonEmpty != 1 || monitoring.Memory.CandidateCount != 2 || monitoring.Memory.SelectedCount != 1 || monitoring.Memory.SelectedBytes != int64(len("concise answers")) {
		t.Fatalf("Conversation Memory SLI=%+v", monitoring.Memory)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+conversationStepInputTable+" SET memory_content_hash=? WHERE owner_key=? AND conversation_id=? AND run_id=? AND step_no=-1", strings.Repeat("b", 64), conversationOwner(authority), conversation.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repository.ModelInput(t.Context(), claim, nil); err == nil || !strings.Contains(err.Error(), "memory_snapshot_projection_drift") {
		t.Fatalf("Memory physical projection drift was accepted: %v", err)
	}
}
