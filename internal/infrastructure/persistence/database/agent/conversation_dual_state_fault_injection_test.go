package agent

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// These checkpoints inject a database failure after a dual-state mutation has
// started. Every assertion reads both the physical control columns and the cold
// JSON value projection. A write may commit both representations or neither;
// it must never expose a half-transition after process restart.
func TestConversationDualStateMutationFaultMatrix(t *testing.T) {
	t.Run("run_event_rolls_back_insert_before_projection_update", func(t *testing.T) {
		repository, database, claim := conversationDualStateClaim(t, "run-event")
		var beforePayload []byte
		var beforeEventSeq int64
		if err := database.QueryRowContext(t.Context(), `SELECT payload_json,event_seq FROM _agent_runs WHERE run_kind='conversation' AND run_id=?`, claim.Run.ID).Scan(&beforePayload, &beforeEventSeq); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ExecContext(t.Context(), `CREATE TRIGGER fail_dual_run_event BEFORE UPDATE OF event_seq ON _agent_runs WHEN NEW.run_id='`+claim.Run.ID+`' AND NEW.event_seq>OLD.event_seq BEGIN SELECT RAISE(ABORT, 'injected run projection failure'); END`); err != nil {
			t.Fatal(err)
		}
		if err := repository.AppendEvent(t.Context(), claim, "fault.event", map[string]any{"checkpoint": "after-event-insert"}); err == nil {
			t.Fatal("injected Run projection failure was ignored")
		}
		var afterPayload []byte
		var afterEventSeq int64
		if err := database.QueryRowContext(t.Context(), `SELECT payload_json,event_seq FROM _agent_runs WHERE run_kind='conversation' AND run_id=?`, claim.Run.ID).Scan(&afterPayload, &afterEventSeq); err != nil {
			t.Fatal(err)
		}
		var eventRows int
		if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_conversation_items WHERE item_kind='run_event' AND run_id=? AND CAST(payload_json AS TEXT) LIKE '%fault.event%'`, claim.Run.ID).Scan(&eventRows); err != nil {
			t.Fatal(err)
		}
		if afterEventSeq != beforeEventSeq || !bytes.Equal(afterPayload, beforePayload) || eventRows != 0 {
			t.Fatalf("Run event partially committed: seq=%d/%d payload_equal=%t event_rows=%d", afterEventSeq, beforeEventSeq, bytes.Equal(afterPayload, beforePayload), eventRows)
		}
	})

	t.Run("model_step_rolls_back_physical_and_json_result", func(t *testing.T) {
		repository, database, claim := conversationDualStateClaim(t, "model-step")
		input := executionStoreInput()
		if _, _, err := repository.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
			t.Fatal(err)
		}
		before := readConversationStepDualState(t, database, claim.Run.ID)
		if _, err := database.ExecContext(t.Context(), `CREATE TRIGGER fail_dual_step_result BEFORE UPDATE ON _agent_run_steps WHEN NEW.run_id='`+claim.Run.ID+`' AND NEW.result_present=1 BEGIN SELECT RAISE(ABORT, 'injected step projection failure'); END`); err != nil {
			t.Fatal(err)
		}
		if err := repository.CompleteExecutionStep(t.Context(), claim, 0, sdk.ConversationStepResult{FinishReason: "stop", Message: sdk.ConversationStepMessage{Role: "assistant", Content: "done"}}); err == nil {
			t.Fatal("injected Step projection failure was ignored")
		}
		after := readConversationStepDualState(t, database, claim.Run.ID)
		if before.resultPresent != after.resultPresent || before.finishReason != after.finishReason || before.toolCalls != after.toolCalls || !bytes.Equal(before.payload, after.payload) {
			t.Fatalf("Step result partially committed: before=%+v after=%+v", before, after)
		}
	})

	t.Run("tool_receipt_rolls_back_physical_and_json_result", func(t *testing.T) {
		repository, database, claim := conversationDualStateClaim(t, "tool-result")
		input := executionStoreInput()
		if _, _, err := repository.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
			t.Fatal(err)
		}
		call := sdk.ConversationToolCall{ID: "fault-call", Name: input.Tools[0].Key, Arguments: `{}`}
		if err := repository.CompleteExecutionStep(t.Context(), claim, 0, sdk.ConversationStepResult{FinishReason: "tool_calls", Message: sdk.ConversationStepMessage{Role: "assistant", ToolCalls: []sdk.ConversationToolCall{call}}}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repository.BeginExecutionTool(t.Context(), claim, 0, call.ID, sdk.ConversationToolAuthorization{Granted: true, Revision: "fault-revision"}); err != nil {
			t.Fatal(err)
		}
		before := readConversationToolDualState(t, database, claim.Run.ID, call.ID)
		if _, err := database.ExecContext(t.Context(), `CREATE TRIGGER fail_dual_tool_result BEFORE UPDATE ON _agent_tool_calls WHEN NEW.run_id='`+claim.Run.ID+`' AND NEW.call_id='`+call.ID+`' AND NEW.state='completed' BEGIN SELECT RAISE(ABORT, 'injected Tool projection failure'); END`); err != nil {
			t.Fatal(err)
		}
		if err := repository.FinishExecutionTool(t.Context(), claim, 0, call.ID, sdk.ConversationToolResult{Status: "completed", Content: []byte(`{"ok":true}`)}); err == nil {
			t.Fatal("injected Tool projection failure was ignored")
		}
		after := readConversationToolDualState(t, database, claim.Run.ID, call.ID)
		if before.state != after.state || before.resultStatus != after.resultStatus || before.errorCode != after.errorCode || !bytes.Equal(before.payload, after.payload) {
			t.Fatalf("Tool result partially committed: before=%+v after=%+v", before, after)
		}
	})
}

func conversationDualStateClaim(t *testing.T, key string) (*ConversationStore, *sql.DB, persistence.ConversationClaim) {
	t.Helper()
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), sdk.ConversationCreate{ClientID: "dual-" + key}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, sdk.ConversationSend{ClientMessageID: "dual-message-" + key, Message: "test atomic projection"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "dual-worker-"+key, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim dual-state fixture found=%t err=%v", found, err)
	}
	return repository, database, claim
}

type conversationStepDualState struct {
	resultPresent int
	finishReason  string
	toolCalls     int
	payload       []byte
}

func readConversationStepDualState(t *testing.T, database *sql.DB, runID string) conversationStepDualState {
	t.Helper()
	var state conversationStepDualState
	if err := database.QueryRowContext(t.Context(), `SELECT result_present,finish_reason,tool_call_count,payload_json FROM _agent_run_steps WHERE run_id=? AND step_no=0`, runID).Scan(&state.resultPresent, &state.finishReason, &state.toolCalls, &state.payload); err != nil {
		t.Fatal(err)
	}
	return state
}

type conversationToolDualState struct {
	state, resultStatus, errorCode string
	payload                        []byte
}

func readConversationToolDualState(t *testing.T, database *sql.DB, runID, callID string) conversationToolDualState {
	t.Helper()
	var state conversationToolDualState
	if err := database.QueryRowContext(t.Context(), `SELECT state,result_status,error_code,payload_json FROM _agent_tool_calls WHERE run_id=? AND call_id=?`, runID, callID).Scan(&state.state, &state.resultStatus, &state.errorCode, &state.payload); err != nil {
		t.Fatal(err)
	}
	return state
}
