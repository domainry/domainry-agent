package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

func TestConversationToolProjectionMutationsUseOneStatementForOneTenAndHundredItems(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	claim := persistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "crun_tool_projection", ConversationID: "conv_tool_projection"}}
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Millisecond)
			records := make([]persistence.ConversationToolExecution, size)
			for index := range records {
				records[index] = persistence.ConversationToolExecution{
					Step: 2, Call: agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%03d", index), Name: "records_read", Arguments: `{}`},
					Definition:     agentsdk.ConversationToolDefinition{Key: "records_read", Version: "1", ActionKey: "records.read", Effect: "read", Idempotency: "natural", TimeoutMillis: 1000, MaxOutputBytes: 4096},
					IdempotencyKey: fmt.Sprintf("tool:%03d", index), Authorization: agentsdk.ConversationToolAuthorization{Granted: true}, State: "started", CreatedAt: now, UpdatedAt: now,
				}
			}
			insertExecutor := &peerInboxStatementDB{conversationDB: database, rows: int64(size)}
			if err := repository.insertConversationToolBatch(t.Context(), insertExecutor, claim, 2, records); err != nil {
				t.Fatal(err)
			}
			if insertExecutor.execs != 1 || !strings.Contains(insertExecutor.statement, "INSERT") {
				t.Fatalf("insert size=%d execs=%d statement=%s", size, insertExecutor.execs, insertExecutor.statement)
			}
			updateExecutor := &peerInboxStatementDB{conversationDB: database, rows: int64(size)}
			if err := repository.updateConversationToolBatch(t.Context(), updateExecutor, claim, 2, records); err != nil {
				t.Fatal(err)
			}
			if updateExecutor.execs != 1 || !strings.Contains(updateExecutor.statement, "CASE") {
				t.Fatalf("update size=%d execs=%d statement=%s", size, updateExecutor.execs, updateExecutor.statement)
			}
		})
	}
}

func TestConversationToolProjectionCommitsKernelAndProductBatchAtomically(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "tool-projection-atomic", Title: "Tool projection"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "tool-projection-atomic", Message: "Read records"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "tool-projection-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%t err=%v", found, err)
	}
	definition := agentsdk.ConversationToolDefinition{
		Key: "records_read", Version: "1", ActionKey: "records.read", Effect: "read", Idempotency: "natural", Parallelism: toolsdk.ToolParallelismIndependentRead,
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
	stepInput := executionStoreInput()
	stepInput.Tools, stepInput.MaxToolCalls, stepInput.MaxParallelTools = []agentsdk.ConversationToolDefinition{definition}, 10, 10
	if _, found, err = repository.ExecutionStep(t.Context(), claim, 0, &stepInput); err != nil || !found {
		t.Fatalf("execution step found=%t err=%v", found, err)
	}
	calls := make([]agentsdk.ConversationToolCall, 10)
	for index := range calls {
		calls[index] = agentsdk.ConversationToolCall{ID: fmt.Sprintf("call-%02d", index), Name: definition.Key, Arguments: fmt.Sprintf(`{"index":%d}`, index)}
	}
	if err = repository.CompleteExecutionStep(t.Context(), claim, 0, agentsdk.ConversationStepResult{FinishReason: "tool_calls", Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: calls}}); err != nil {
		t.Fatal(err)
	}
	runtime, err := execution.NewRunRuntime(harness.NewStateMachineKernel(), agentTestRunStores(t, repository, repository), execution.WallClock{})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), execution.RunLease{
		Namespace: enterpriseconversation.RunNamespace, ScopeKey: enterpriseconversation.RunScopeKey(authority, conversation.ID), RunID: harness.RunID(run.ID),
		Fence: harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Start(t.Context(), execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	prepared := make([]harness.PreparedEffect, len(calls))
	startItems := make([]enterpriseconversation.ToolStartProjectionItem, len(calls))
	ids := make([]harness.EffectID, len(calls))
	for index, call := range calls {
		ids[index] = harness.EffectID(fmt.Sprintf("tool-effect-%02d", index))
		input := harnessCommitTestInput(t, "test.conversation-tool-effect", map[string]any{"call_id": call.ID})
		request := harness.EffectRequest{ID: ids[index], IdempotencyKey: fmt.Sprintf("conversation-tool:%02d", index), Kind: harness.EffectKindTool, HandlerKey: "conversation_tool.records_read", HandlerVersion: "1", Input: input}
		prepared[index], err = harness.NewPreparedEffect(request, harness.NewDigest([]byte("records-read-descriptor")), input, input)
		if err != nil {
			t.Fatal(err)
		}
		startItems[index] = enterpriseconversation.ToolStartProjectionItem{EffectID: ids[index], Call: call, Definition: definition, Authorization: agentsdk.ConversationToolAuthorization{Granted: true, Revision: "r1"}, IdempotencyKey: request.IdempotencyKey}
	}
	if _, err = session.Dispatch(t.Context(), prepared, execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	scope := enterpriseconversation.ToolProjectionScope{Authority: authority, ConversationID: conversation.ID, RunID: run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence, Step: 0}
	startProjection := enterpriseconversation.ToolStartProjection{Scope: scope, Items: startItems}
	startPayload, err := harness.FreezeInputSnapshot(enterpriseconversation.ToolStartProjectionContract, 1, startProjection)
	if err != nil {
		t.Fatal(err)
	}
	startParticipants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.ToolProjectionHandlerKey, IdempotencyKey: run.ID + ":tools:start:0", Payload: startPayload}}}
	if _, err = session.StartEffects(t.Context(), ids, startParticipants); err != nil {
		t.Fatal(err)
	}
	var toolRows int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+store.Renderer().Table(conversationToolCallTable)+" WHERE run_id=$1", run.ID).Scan(&toolRows); err != nil || toolRows != len(calls) {
		t.Fatalf("started Tool rows=%d err=%v", toolRows, err)
	}
	settlements := make([]harness.EffectSettlement, len(calls))
	settleItems := make([]enterpriseconversation.ToolSettleProjectionItem, len(calls))
	for index, call := range calls {
		result := agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(fmt.Sprintf(`{"index":%d}`, index))}
		resultSnapshot := harnessCommitTestInput(t, "test.conversation-tool-result", result)
		receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: resultSnapshot})
		if receiptErr != nil {
			t.Fatal(receiptErr)
		}
		settlements[index] = harness.EffectSettlement{EffectID: ids[index], Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
		settleItems[index] = enterpriseconversation.ToolSettleProjectionItem{EffectID: ids[index], CallID: call.ID, IdempotencyKey: startItems[index].IdempotencyKey, Result: result}
	}
	settleProjection := enterpriseconversation.ToolSettleProjection{Scope: scope, Items: settleItems}
	settlePayload, err := harness.FreezeInputSnapshot(enterpriseconversation.ToolSettleProjectionContract, 1, settleProjection)
	if err != nil {
		t.Fatal(err)
	}
	settleParticipants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.ToolProjectionHandlerKey, IdempotencyKey: run.ID + ":tools:settle:0", Payload: settlePayload}}}
	if _, err = session.SettleEffects(t.Context(), settlements, settleParticipants); err != nil {
		t.Fatal(err)
	}
	records, err := repository.ExecutionTools(t.Context(), claim, 0)
	if err != nil || len(records) != len(calls) {
		t.Fatalf("settled records=%d err=%v", len(records), err)
	}
	for index, record := range records {
		if record.State != "completed" || record.Result == nil || record.Result.Status != "completed" || record.Call.ID != calls[index].ID {
			t.Fatalf("settled record %d=%+v", index, record)
		}
	}
	detail, err := repository.Run(t.Context(), conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Metrics.ToolCalls != len(calls) || detail.Metrics.ToolAttempts != len(calls) || detail.Metrics.AuthorizationChecks != len(calls) {
		t.Fatalf("batch Tool metrics=%+v", detail.Metrics)
	}
	for index, tool := range detail.Steps[0].Calls {
		if tool.StartedAt == nil || tool.CompletedAt == nil || tool.Authorization == nil || tool.Authorization.Status != "granted" || tool.Authorization.Revision != "r1" || tool.Authorization.Checks != 1 {
			t.Fatalf("batch Tool audit projection %d=%+v", index, tool)
		}
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+store.Renderer().Table(conversationToolCallTable)+" SET state='started' WHERE run_id=$1 AND call_id=$2", run.ID, calls[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.ExecutionTools(t.Context(), claim, 0); err == nil || !strings.Contains(err.Error(), "tool_projection_invalid") {
		t.Fatalf("invalid physical Tool state was not rejected: %v", err)
	}
}

func TestConversationToolProjectionAllowsKernelApprovedRetryToReplaceOnlyFailedCurrentReceipt(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "tool-projection-retry", Title: "Tool projection retry"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "tool-projection-retry", Message: "Read record"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "tool-projection-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%t err=%v", found, err)
	}
	definition := agentsdk.ConversationToolDefinition{
		Key: "records_read", Version: "1", ActionKey: "records.read", Effect: "read", Idempotency: "natural", Parallelism: toolsdk.ToolParallelismIndependentRead,
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
	call := agentsdk.ConversationToolCall{ID: "retry-call", Name: definition.Key, Arguments: `{}`}
	stepInput := executionStoreInput()
	stepInput.Tools, stepInput.MaxToolCalls, stepInput.MaxParallelTools = []agentsdk.ConversationToolDefinition{definition}, 1, 1
	if _, found, err = repository.ExecutionStep(t.Context(), claim, 0, &stepInput); err != nil || !found {
		t.Fatalf("execution step found=%t err=%v", found, err)
	}
	if err = repository.CompleteExecutionStep(t.Context(), claim, 0, agentsdk.ConversationStepResult{FinishReason: "tool_calls", Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{call}}}); err != nil {
		t.Fatal(err)
	}
	scope := enterpriseconversation.ToolProjectionScope{Authority: authority, ConversationID: conversation.ID, RunID: run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence, Step: 0}
	idempotencyKey := "conversation-tool:retry-call"
	start := func(effectID harness.EffectID) {
		t.Helper()
		tx, beginErr := database.BeginTx(t.Context(), nil)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		projection := enterpriseconversation.ToolStartProjection{Scope: scope, Items: []enterpriseconversation.ToolStartProjectionItem{{
			EffectID: effectID, Call: call, Definition: definition, Authorization: agentsdk.ConversationToolAuthorization{Granted: true, Revision: "r1"}, IdempotencyKey: idempotencyKey,
		}}}
		if applyErr := repository.startConversationToolBatch(t.Context(), tx, projection); applyErr != nil {
			_ = tx.Rollback()
			t.Fatal(applyErr)
		}
		if commitErr := tx.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
	}
	settle := func(effectID harness.EffectID, result agentsdk.ConversationToolResult) {
		t.Helper()
		tx, beginErr := database.BeginTx(t.Context(), nil)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		projection := enterpriseconversation.ToolSettleProjection{Scope: scope, Items: []enterpriseconversation.ToolSettleProjectionItem{{
			EffectID: effectID, CallID: call.ID, IdempotencyKey: idempotencyKey, Result: result,
		}}}
		if applyErr := repository.settleConversationToolBatch(t.Context(), tx, projection); applyErr != nil {
			_ = tx.Rollback()
			t.Fatal(applyErr)
		}
		if commitErr := tx.Commit(); commitErr != nil {
			t.Fatal(commitErr)
		}
	}

	start("retry-effect-1")
	settle("retry-effect-1", agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "tool_unavailable", Content: json.RawMessage(`{"error":"tool_unavailable"}`)})
	start("retry-effect-2")
	records, err := repository.ExecutionTools(t.Context(), claim, 0)
	if err != nil || len(records) != 1 || records[0].State != "started" || records[0].Result != nil {
		t.Fatalf("retry start did not replace failed current projection: records=%+v err=%v", records, err)
	}
	settle("retry-effect-2", agentsdk.ConversationToolResult{Status: "completed", ResourceID: "record-1", Content: json.RawMessage(`{"status":"active"}`)})
	records, err = repository.ExecutionTools(t.Context(), claim, 0)
	if err != nil || len(records) != 1 || records[0].Result == nil || records[0].Result.Status != "completed" || records[0].Result.ResourceID != "record-1" {
		t.Fatalf("retry success was not projected: records=%+v err=%v", records, err)
	}
}

func TestConversationToolProjectionFailureRollsBackKernelAndProductRows(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "tool-projection-rollback", Title: "Tool projection rollback"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "tool-projection-rollback", Message: "Read"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "tool-projection-worker", time.Minute)
	if err != nil || !found {
		t.Fatal(err)
	}
	runtime, err := execution.NewRunRuntime(harness.NewStateMachineKernel(), agentTestRunStores(t, repository, repository), execution.WallClock{})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), execution.RunLease{Namespace: enterpriseconversation.RunNamespace, ScopeKey: enterpriseconversation.RunScopeKey(authority, conversation.ID), RunID: harness.RunID(run.ID), Fence: harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Start(t.Context(), execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	input := harnessCommitTestInput(t, "test.rollback-tool", map[string]any{"call": "missing"})
	request := harness.EffectRequest{ID: "rollback-effect", IdempotencyKey: "rollback-effect", Kind: harness.EffectKindTool, HandlerKey: "conversation_tool.missing", HandlerVersion: "1", Input: input}
	prepared, _ := harness.NewPreparedEffect(request, harness.NewDigest([]byte("rollback-descriptor")), input, input)
	if _, err = session.Dispatch(t.Context(), []harness.PreparedEffect{prepared}, execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	invalidProjection := enterpriseconversation.ToolStartProjection{Scope: enterpriseconversation.ToolProjectionScope{Authority: authority, ConversationID: conversation.ID, RunID: run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence, Step: 0}}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.ToolStartProjectionContract, 1, invalidProjection)
	if err != nil {
		t.Fatal(err)
	}
	participants := execution.DecisionParticipants{Projections: []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.ToolProjectionHandlerKey, IdempotencyKey: run.ID + ":invalid-tools", Payload: payload}}}
	if _, err = session.StartEffects(t.Context(), []harness.EffectID{request.ID}, participants); err == nil {
		t.Fatal("invalid Tool projection committed")
	}
	if session.State().Effects()[0].State() != harness.EffectStatePrepared {
		t.Fatalf("in-memory Kernel state advanced after rollback: %+v", session.State().Effects()[0])
	}
	committed, found, err := repository.LoadCommittedState(t.Context(), enterpriseconversation.RunNamespace, enterpriseconversation.RunScopeKey(authority, conversation.ID), harness.RunID(run.ID))
	if err != nil || !found || committed.State.Effects()[0].State() != harness.EffectStatePrepared {
		t.Fatalf("persisted Kernel state after rollback=%+v found=%t err=%v", committed.State, found, err)
	}
	var count int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+conversationToolCallTable+" WHERE run_id=?", run.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back Tool rows=%d err=%v", count, err)
	}
}
