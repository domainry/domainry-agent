package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

type backgroundHarnessCompiler struct{ t *testing.T }

func (compiler backgroundHarnessCompiler) DecideBackgroundRunAdmission(ctx context.Context, request enterpriseconversation.BackgroundRunAdmissionRequest) (enterpriseconversation.BackgroundRunAdmissionDecision, error) {
	if request.Task.CompletionMode == agentsdk.ConversationTaskCompletionModeAssessed && request.Task.DelegationID == "" && request.Task.FollowUp == nil && request.Task.Brief != nil {
		schema, err := execution.TaskCompletionDataSchema(*request.Task.Brief)
		if err != nil {
			return enterpriseconversation.BackgroundRunAdmissionDecision{}, err
		}
		request.CompletionDataSchema = schema
	}
	plan, err := enterpriseconversation.NewBackgroundRunAdmissionPolicy().Decide(request)
	if err != nil {
		return enterpriseconversation.BackgroundRunAdmissionDecision{}, err
	}
	envelope, err := compiler.CompileBackgroundConversationRun(ctx, enterpriseconversation.BackgroundRunAdmission{Task: plan.Task, Run: plan.Run, Message: plan.Message, Authority: request.Authority})
	if err != nil {
		return enterpriseconversation.BackgroundRunAdmissionDecision{}, err
	}
	plan.Envelope = envelope
	return plan, nil
}

func (compiler backgroundHarnessCompiler) CompileBackgroundConversationRun(_ context.Context, admission enterpriseconversation.BackgroundRunAdmission) (harness.RunEnvelope, error) {
	mode := harness.RunModeBackground
	if admission.Task.DelegationID != "" {
		mode = harness.RunModeDelegated
	}
	return enterpriseconversation.NewRunCompiler().Compile(enterpriseconversation.RunCompileRequest{
		RunID: harness.RunID(admission.Run.ID), Mode: mode, ConversationID: admission.Run.ConversationID,
		Send:      agentsdk.ConversationSend{ClientMessageID: admission.Run.ClientMessageID, Message: admission.Message.Content, Content: admission.Message.ContentBlocks, WriteScope: admission.Run.WriteScope},
		Authority: admission.Authority, Agent: harnessStoreTestRef("background-agent"), Model: harnessStoreTestRef("background-model"), ToolCatalog: harnessStoreTestRef("background-tools"), HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		PolicyRevision: "background-policy-1", Policy: map[string]any{"task_id": admission.Task.ID}, RetryPolicy: harness.NoRetryPolicy(), BusinessInput: admission.Task,
	})
}

func (compiler backgroundHarnessCompiler) CompilePeerConversationRun(_ context.Context, admission enterpriseconversation.PeerRunAdmission) (harness.RunEnvelope, error) {
	return enterpriseconversation.NewRunCompiler().Compile(enterpriseconversation.RunCompileRequest{
		RunID: harness.RunID(admission.Run.ID), Mode: harness.RunModeDelegated, ConversationID: admission.Run.ConversationID,
		Send:      agentsdk.ConversationSend{ClientMessageID: admission.Run.ClientMessageID, Message: admission.Message.Content, Content: admission.Message.ContentBlocks, WriteScope: admission.Run.WriteScope},
		Authority: admission.Authority, Agent: harnessStoreTestRef("peer-agent"), Model: harnessStoreTestRef("peer-model"), ToolCatalog: harnessStoreTestRef("peer-tools"), HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		PolicyRevision: "peer-policy-1", Policy: map[string]any{"delegation_id": admission.Delegation.ID}, RetryPolicy: harness.NoRetryPolicy(), BusinessInput: admission.Peer,
	})
}

func (compiler backgroundHarnessCompiler) DecidePeerRunAdmission(ctx context.Context, request enterpriseconversation.PeerRunAdmissionRequest) (enterpriseconversation.PeerRunAdmissionDecision, error) {
	plan, err := enterpriseconversation.NewPeerRunAdmissionPolicy().Decide(request)
	if err != nil {
		return enterpriseconversation.PeerRunAdmissionDecision{}, err
	}
	envelope, err := compiler.CompilePeerConversationRun(ctx, enterpriseconversation.PeerRunAdmission{
		Delegation: plan.Delegation, Peer: request.Peer, Task: plan.Task, Run: plan.Run, Message: plan.Message, Authority: request.Authority,
	})
	if err != nil {
		return enterpriseconversation.PeerRunAdmissionDecision{}, err
	}
	plan.Envelope = envelope
	return plan, nil
}

func harnessStoreTestRef(key string) harness.SnapshotRef {
	return harness.SnapshotRef{Key: key, Version: "1", Digest: harness.NewDigest([]byte(key))}
}

func harnessStoreTestHandlerDigest() harness.Digest {
	return harness.NewDigest([]byte("test-harness-handlers"))
}

func harnessStoreTestReleaseDigest() harness.Digest {
	return harness.NewDigest([]byte("test-release-manifest"))
}

func compileHarnessStoreConversationRun(t testing.TB, runID, conversationID string, send agentsdk.ConversationSend, authority agentsdk.ConversationAuthority, maxSteps int) harness.RunEnvelope {
	t.Helper()
	envelope, err := enterpriseconversation.NewRunCompiler().Compile(enterpriseconversation.RunCompileRequest{
		RunID: harness.RunID(runID), Mode: harness.RunModeInteractive, ConversationID: conversationID, Send: send, Authority: authority,
		Agent: harnessStoreTestRef("agent"), Model: harnessStoreTestRef("model"), ToolCatalog: harnessStoreTestRef("tools"), HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		PolicyRevision: "policy-1", Policy: map[string]any{"max_steps": maxSteps}, RetryPolicy: harness.NoRetryPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestConversationHarnessEnvelopeCommitsAtomicallyAndBindsIdempotency(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "harness-envelope"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "message-1", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_harness_envelope", conversation.ID, send, authority, 4)
	run, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != string(envelope.ID()) {
		t.Fatalf("Conversation projection and Harness Run use different IDs: %s != %s", run.ID, envelope.ID())
	}
	row, err := repository.runRow(t.Context(), store.Database(), conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if row.HarnessEnvelope == nil || !row.HarnessEnvelope.Equal(envelope) {
		t.Fatal("atomic Conversation enqueue did not persist the frozen Harness envelope")
	}
	assertHarnessAdmissionState(t, store, agentRunKindConversation, conversationRunScopeKey(authority, conversation.ID), envelope.ID(), envelope.Policy().RetryPolicy())
	replayed, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil || replayed.ID != run.ID {
		t.Fatalf("exact envelope replay was not idempotent: run=%s err=%v", replayed.ID, err)
	}
	changed := compileHarnessStoreConversationRun(t, "crun_harness_envelope", conversation.ID, send, authority, 5)
	if _, err = repository.EnqueueConversationRun(t.Context(), conversation, send, authority, changed); err == nil {
		t.Fatal("same idempotency key accepted a different frozen Run policy")
	}
}

func TestConversationHarnessAdmissionRejectsStalePreparedConversation(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "stale-prepared-admission"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	title := "changed concurrently"
	current, err := repository.Update(t.Context(), conversation.ID, agentsdk.ConversationUpdate{ExpectedRevision: conversation.Revision, Title: &title}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "stale-prepared-message", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_stale_prepared", conversation.ID, send, authority, 4)
	if _, err = repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope); err == nil || !strings.Contains(err.Error(), "revision_conflict") {
		t.Fatalf("stale prepared Conversation admission error=%v", err)
	}
	after, err := repository.Get(t.Context(), conversation.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != current.Revision || after.Title != title || after.ActiveRunID != "" {
		t.Fatalf("stale prepared admission changed Conversation: current=%+v after=%+v", current, after)
	}
	if _, err = repository.Run(t.Context(), conversation.ID, string(envelope.ID()), authority); err == nil {
		t.Fatal("stale prepared admission persisted its Run")
	}
}

func TestConversationRepositoryFinishUsesAtomicKernelTerminalProjection(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "atomic-terminal", Title: "Atomic terminal"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "atomic-terminal-message", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_atomic_terminal", conversation.ID, send, authority, 4)
	run, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "worker-atomic", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_conversation_terminal_message BEFORE INSERT ON _agent_conversation_items WHEN NEW.item_kind = 'message' AND NEW.run_id = 'crun_atomic_terminal' AND NEW.message_role = 'assistant' BEGIN SELECT RAISE(ABORT, 'injected assistant message failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = repository.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done"}, ""); err == nil {
		t.Fatal("assistant message failure unexpectedly committed terminal state")
	}
	assertConversationTerminalVisibility(t, database, repository, authority, conversation.ID, run.ID, "running", harness.RunStateRunning, 1, run.ID, 0)
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_conversation_terminal_message`); err != nil {
		t.Fatal(err)
	}
	if err = repository.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done"}, ""); err != nil {
		t.Fatal(err)
	}
	assertConversationTerminalVisibility(t, database, repository, authority, conversation.ID, run.ID, "completed", harness.RunStateCompleted, 2, "", 1)
}

func TestConversationReadRejectsPhysicalProjectionDrift(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "projection-drift"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "projection-drift-message", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_projection_drift", conversation.ID, send, authority, 4)
	run, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET conversation_attempt = -1 WHERE run_kind = 'conversation' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.runRow(t.Context(), database, conversation.ID, run.ID, authority); err == nil || !strings.Contains(err.Error(), "physical execution projection drift") {
		t.Fatalf("Conversation physical projection drift was not rejected: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET conversation_attempt = 0, conversation_agent_id = 'agent_wrong' WHERE run_kind = 'conversation' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.runRow(t.Context(), database, conversation.ID, run.ID, authority); err == nil || !strings.Contains(err.Error(), "physical projection drift") {
		t.Fatalf("Conversation Agent identity projection drift was not rejected: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET conversation_agent_id = 'default', user_id = 'tampered' WHERE run_kind = 'conversation' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.runRow(t.Context(), database, conversation.ID, run.ID, authority); err == nil || !strings.Contains(err.Error(), "authority physical projection drift") {
		t.Fatalf("Conversation authority projection drift was not rejected: %v", err)
	}
}

func TestConversationRunKeepsHotExecutionFactsOutOfPayload(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "physical-run-facts"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "physical-run-facts-message", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_physical_run_facts", conversation.ID, send, authority, 4)
	run, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	var attempt, userSeq, eventSeq int64
	var status string
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json,conversation_attempt,conversation_user_seq,event_seq,status FROM _agent_runs WHERE run_kind='conversation' AND run_id=?`, run.ID).
		Scan(&payload, &attempt, &userSeq, &eventSeq, &status); err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err = json.Unmarshal(payload, &object); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "conversation_id", "client_message_id", "request_hash", "status", "user_seq", "assistant_message_id", "attempt", "last_event_seq", "last_input_seq", "model_attempts", "metrics", "audit", "audit_complete", "started_at", "completed_at", "duration_ms", "queue_duration_ms", "error_code", "created_at", "updated_at"} {
		if _, duplicated := object[key]; duplicated {
			t.Fatalf("hot or derived Conversation Run field %q remained in payload: %s", key, payload)
		}
	}
	if attempt != int64(run.Attempt) || userSeq != run.UserSeq || eventSeq != run.LastEventSeq || status != run.Status {
		t.Fatalf("physical Conversation Run facts=(attempt:%d user:%d event:%d status:%s) run=%+v", attempt, userSeq, eventSeq, status, run)
	}
}

func TestConversationRetryDeferralSkipsEarlyClaimAndPreservesRunAttempt(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "retry-deferral"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "retry-deferral-message", Message: "review"}
	envelope := compileHarnessStoreConversationRun(t, "crun_retry_deferral", conversation.ID, send, authority, 4)
	run, err := repository.EnqueueConversationRun(t.Context(), conversation, send, authority, envelope)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "retry-worker-first", time.Minute)
	if err != nil || !found {
		t.Fatalf("initial claim found=%t err=%v", found, err)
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
	readyAt := time.Now().UTC().Add(120 * time.Millisecond)
	if _, err = session.ScheduleRetry(t.Context(), readyAt, execution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if err = repository.DeferConversationRunRetry(t.Context(), claim, readyAt); err != nil {
		t.Fatal(err)
	}
	if early, earlyFound, claimErr := repository.Claim(t.Context(), authority.RuntimeID, "retry-worker-early", time.Minute); claimErr != nil || earlyFound {
		t.Fatalf("retry claimed before ready_at: claim=%+v found=%t err=%v", early, earlyFound, claimErr)
	}
	timer := time.NewTimer(time.Until(readyAt.Add(20 * time.Millisecond)))
	defer timer.Stop()
	select {
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	case <-timer.C:
	}
	resumed, resumedFound, err := repository.Claim(t.Context(), authority.RuntimeID, "retry-worker-resumed", time.Minute)
	if err != nil || !resumedFound {
		t.Fatalf("due retry claim found=%t err=%v", resumedFound, err)
	}
	if resumed.Run.Attempt != claim.Run.Attempt || resumed.Fence <= claim.Fence {
		t.Fatalf("retry resume changed logical Run attempt or failed to rotate fence: first=%+v resumed=%+v", claim, resumed)
	}
}

func TestConversationCancellationCommitsKernelAndEnterpriseProjectionAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "atomic-cancel"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "atomic-cancel-message", Message: "cancel me"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_conversation_cancel_projection BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'conversation' AND NEW.status = 'cancelled' BEGIN SELECT RAISE(ABORT, 'injected Conversation cancel projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Cancel(t.Context(), conversation.ID, run.ID, authority); err == nil {
		t.Fatal("Conversation cancellation projection failure unexpectedly committed")
	}
	assertConversationCancellationState(t, database, run.ID, "queued", harness.RunStateQueued, 0)
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_conversation_cancel_projection`); err != nil {
		t.Fatal(err)
	}
	cancelled, err := repository.Cancel(t.Context(), conversation.ID, run.ID, authority)
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancelled=%+v err=%v", cancelled, err)
	}
	assertConversationCancellationState(t, database, run.ID, "cancelled", harness.RunStateCancelled, 1)
	if _, err = repository.Resume(t.Context(), conversation.ID, run.ID, authority); err == nil || !strings.Contains(err.Error(), "terminal_run_immutable") {
		t.Fatalf("terminal Conversation Run was resumed: %v", err)
	}
}

func assertConversationCancellationState(t *testing.T, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runID, productStatus string, kernelStatus harness.RunState, journals int) {
	t.Helper()
	var storedProduct, storedKernel string
	if err := database.QueryRowContext(t.Context(), `SELECT status, kernel_status FROM _agent_runs WHERE run_kind = 'conversation' AND run_id = ?`, runID).Scan(&storedProduct, &storedKernel); err != nil {
		t.Fatal(err)
	}
	var storedJournals int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'conversation' AND run_id = ? AND signal_kind = 'cancel'`, runID).Scan(&storedJournals); err != nil {
		t.Fatal(err)
	}
	if storedProduct != productStatus || storedKernel != string(kernelStatus) || storedJournals != journals {
		t.Fatalf("cancellation state product=%q kernel=%q journals=%d", storedProduct, storedKernel, storedJournals)
	}
}

func assertConversationTerminalVisibility(t *testing.T, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, repository *ConversationStore, authority agentsdk.ConversationAuthority, conversationID, runID, productStatus string, kernelStatus harness.RunState, messageCount int, activeRunID string, terminalJournals int) {
	t.Helper()
	var storedProduct, storedKernel string
	if err := database.QueryRowContext(t.Context(), `SELECT status, kernel_status FROM _agent_runs WHERE run_kind = 'conversation' AND run_id = ?`, runID).Scan(&storedProduct, &storedKernel); err != nil {
		t.Fatal(err)
	}
	conversation, err := repository.Get(t.Context(), conversationID, authority)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := repository.Messages(t.Context(), conversationID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil {
		t.Fatal(err)
	}
	var journals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'conversation' AND run_id = ? AND signal_kind = 'complete'`, runID).Scan(&journals); err != nil {
		t.Fatal(err)
	}
	if storedProduct != productStatus || storedKernel != string(kernelStatus) || len(messages.Items) != messageCount || conversation.ActiveRunID != activeRunID || journals != terminalJournals {
		t.Fatalf("terminal visibility product=%s kernel=%s messages=%d active=%q journals=%d", storedProduct, storedKernel, len(messages.Items), conversation.ActiveRunID, journals)
	}
}
