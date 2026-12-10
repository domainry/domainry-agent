package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	agentpostgres "github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	"github.com/domainry/domainry-orm/query"
)

// postgresHarnessFixture owns one schema-scoped Harness persistence boundary.
// It deliberately exposes lifecycle operations instead of leaking SQL setup
// into each acceptance test.
type postgresHarnessFixture struct {
	postgresql *databasetest.PostgreSQL
	store      *Store
	commits    *HarnessCommitStore
	kernel     *harness.StateMachineKernel
}

type postgresCommitLoadMetrics struct {
	Workers             int
	Operations          int
	Statements          int64
	Duration            time.Duration
	QueueP50            time.Duration
	QueueP95            time.Duration
	QueueP99            time.Duration
	P50                 time.Duration
	P95                 time.Duration
	P99                 time.Duration
	PoolWaitCount       int64
	PoolWaitDuration    time.Duration
	OperationsPerSecond float64
}

type postgresCommitLoad struct {
	fixture  *postgresHarnessFixture
	requests []harness.CommitRequest
	workers  int
}

type postgresEffectLifecycleStatementCounts struct {
	Dispatch int64
	Started  int64
	Settled  int64
}

type postgresCommitResult struct {
	receipt harness.CommitReceipt
	err     error
	elapsed time.Duration
}

func newPostgresHarnessFixture(testingContext testing.TB) *postgresHarnessFixture {
	testingContext.Helper()
	postgresql := databasetest.OpenPostgreSQL(testingContext)
	baseDialect, err := ormdialect.New(ormdialect.Postgres)
	if err != nil {
		testingContext.Fatalf("initialize Agent PostgreSQL dialect: %v", err)
	}
	renderer := baseDialect.WithSchema(postgresql.Schema())
	migrations, err := schemaMigrationsForTest("postgres", postgresql.Schema())
	if err != nil {
		testingContext.Fatalf("compile Agent PostgreSQL schema: %v", err)
	}
	if err = (databasetest.PostgreSQLMigrationBatch{}).Apply(testingContext.Context(), postgresql.Database(), migrations); err != nil {
		testingContext.Fatalf("apply Agent PostgreSQL migration batch: %v", err)
	}
	store, err := NewStore(postgresql.Database(), renderer, agentpostgres.NewEngine(), "harness-postgres-acceptance")
	if err != nil {
		testingContext.Fatalf("open Agent PostgreSQL store: %v", err)
	}
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		testingContext.Fatalf("open PostgreSQL Harness commit store: %v", err)
	}
	postgresql.ResetStatementCount()
	return &postgresHarnessFixture{postgresql: postgresql, store: store, commits: commits, kernel: harness.NewStateMachineKernel()}
}

func TestHarnessCommitStorePostgreSQLOrdinaryStartDispatchAndSettleUseOneStatementEach(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	runID := harness.RunID("atomic-ordinary-run")
	scope := "atomic-ordinary-scope"
	fence := harness.LeaseFence{Owner: "atomic-ordinary-worker", Token: 1}
	state, err := harness.NewState(runID)
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, fixture.store, scope, runID, fence)

	started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, fence, started)); err != nil {
		t.Fatalf("commit atomic Start: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("atomic Start statements=%d want=1", statements)
	}

	effect := harness.EffectRequest{
		ID: "atomic-provider-effect", IdempotencyKey: "atomic-provider-attempt", Kind: harness.EffectKindModel,
		HandlerKey: "atomic-provider", HandlerVersion: "1", Input: harnessCommitTestInput(t, "test.atomic.provider", map[string]any{"run_id": runID}),
	}
	dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchStartedSignal{Sequence: 2, OccurredAt: 20, Requests: []harness.EffectRequest{effect}})
	if err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, fence, dispatched)); err != nil {
		t.Fatalf("commit atomic DispatchStarted: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("atomic DispatchStarted statements=%d want=1", statements)
	}

	var effectStatus string
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(), "SELECT status FROM "+fixture.store.Renderer().Table(harnessRunEffectTable)+" WHERE run_namespace=$1 AND scope_key=$2 AND run_id=$3 AND effect_id=$4", agentRunKindConversation, scope, runID, effect.ID).Scan(&effectStatus); err != nil {
		t.Fatal(err)
	}
	if effectStatus != string(harness.EffectStateExecuting) {
		t.Fatalf("atomic Provider Effect status=%q", effectStatus)
	}

	result := harnessCommitTestInput(t, "test.atomic.provider-result", map[string]any{"run_id": runID})
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsSettledSignal{
		Sequence: 3, OccurredAt: 30,
		Settlements: []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, fence, settled)); err != nil {
		t.Fatalf("commit atomic EffectsSettled: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("atomic EffectsSettled statements=%d want=1", statements)
	}
	var runStatus string
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(), "SELECT kernel_status FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3", agentRunKindConversation, scope, runID).Scan(&runStatus); err != nil {
		t.Fatal(err)
	}
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(), "SELECT status FROM "+fixture.store.Renderer().Table(harnessRunEffectTable)+" WHERE run_namespace=$1 AND scope_key=$2 AND run_id=$3 AND effect_id=$4", agentRunKindConversation, scope, runID, effect.ID).Scan(&effectStatus); err != nil {
		t.Fatal(err)
	}
	if runStatus != string(harness.RunStateRunning) || effectStatus != string(harness.EffectStateSucceeded) {
		t.Fatalf("atomic settlement Run status=%q Effect status=%q", runStatus, effectStatus)
	}
}

func TestConversationPostgreSQLOrdinaryTerminalUsesThreeReadsAndOneAtomicCommit(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "atomic-conversation-terminal"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "atomic-conversation-terminal-message", Message: "finish"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "atomic-conversation-terminal-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim ordinary Conversation found=%v err=%v", found, err)
	}
	stores, err := harnessports.NewRunStores(repository, repository)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := agentexecution.NewRunRuntime(harness.NewStateMachineKernel(), stores, agentexecution.WallClock{})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), agentexecution.RunLease{
		Namespace: enterpriseconversation.RunNamespace,
		ScopeKey:  enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID),
		RunID:     harness.RunID(claim.Run.ID),
		Fence:     harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Start(t.Context(), agentexecution.DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	input := executionStoreInput()
	input.Tools = nil
	if _, _, err = repository.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
		t.Fatal(err)
	}
	result := agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "done"}, FinishReason: "stop", Model: "atomic-model"}
	if err = repository.CompleteExecutionStep(t.Context(), claim, 0, result); err != nil {
		t.Fatal(err)
	}
	projection := enterpriseconversation.TerminalProjection{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		LeaseOwner: claim.Owner, Fence: claim.Fence, Result: agentsdk.ConversationModelResult{Content: "done", Model: "atomic-model"},
	}
	payload, err := harness.FreezeInputSnapshot(enterpriseconversation.TerminalProjectionContract, 1, projection)
	if err != nil {
		t.Fatal(err)
	}
	participants := agentexecution.DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: enterpriseconversation.TerminalProjectionHandlerKey, IdempotencyKey: enterpriseconversation.TerminalProjectionIdempotencyKey(claim.Run.ID), Payload: payload,
	}}}
	fixture.postgresql.ResetStatementCount()
	if _, err = session.Complete(t.Context(), participants); err != nil {
		t.Fatalf("commit ordinary Conversation terminal Decision: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 4 {
		t.Fatalf("ordinary Conversation terminal statements=%d want=4", statements)
	}

	var productStatus, kernelStatus, assistantMessageID string
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT status,kernel_status,conversation_assistant_message_id FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3", enterpriseconversation.RunNamespace, enterpriseconversation.RunScopeKey(claim.Authority, claim.Run.ConversationID), claim.Run.ID).Scan(&productStatus, &kernelStatus, &assistantMessageID); err != nil {
		t.Fatal(err)
	}
	var activeRunID string
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT active_run_id FROM "+fixture.store.Renderer().Table("_agent_conversations")+" WHERE owner_key=$1 AND conversation_id=$2", conversationOwner(authority), conversation.ID).Scan(&activeRunID); err != nil {
		t.Fatal(err)
	}
	var terminalEvents int
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND item_kind=$4 AND CAST(payload_json AS TEXT) LIKE '%\"type\":\"run.completed\"%'", conversationOwner(authority), conversation.ID, claim.Run.ID, conversationItemRunEvent).Scan(&terminalEvents); err != nil {
		t.Fatal(err)
	}
	if productStatus != "completed" || kernelStatus != string(harness.RunStateCompleted) || assistantMessageID == "" || activeRunID != "" || terminalEvents != 1 {
		t.Fatalf("ordinary Conversation terminal projection product=%q kernel=%q message=%q active=%q events=%d", productStatus, kernelStatus, assistantMessageID, activeRunID, terminalEvents)
	}
}

func TestConversationPostgreSQLOrdinaryReplyFinishCreatesMessageAtomically(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "atomic-conversation-reply"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "atomic-conversation-reply-message", Message: "finish"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "atomic-conversation-reply-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim ordinary Conversation reply found=%v err=%v", found, err)
	}
	fixture.postgresql.ResetStatementCount()
	if err = repository.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done", Model: "atomic-model"}, ""); err != nil {
		t.Fatalf("finish ordinary Conversation reply: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 6 {
		t.Fatalf("ordinary Conversation reply Finish statements=%d want=6", statements)
	}
	var messages, terminalEvents int
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND item_kind=$4 AND message_role='assistant'", conversationOwner(authority), conversation.ID, claim.Run.ID, conversationItemMessage).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND item_kind=$4 AND CAST(payload_json AS TEXT) LIKE '%\"type\":\"run.completed\"%'", conversationOwner(authority), conversation.ID, claim.Run.ID, conversationItemRunEvent).Scan(&terminalEvents); err != nil {
		t.Fatal(err)
	}
	if messages != 1 || terminalEvents != 1 {
		t.Fatalf("ordinary Conversation reply messages=%d terminal_events=%d", messages, terminalEvents)
	}
}

func TestConversationPreparedAdmissionPostgreSQLSkipsDuplicateRootRead(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	preparedConversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "prepared-admission"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	unpreparedConversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "unprepared-admission"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	preparedSend := agentsdk.ConversationSend{ClientMessageID: "prepared-admission-message", Message: "review"}
	preparedEnvelope := compileHarnessStoreConversationRun(t, "crun_prepared_admission", preparedConversation.ID, preparedSend, authority, 4)
	fixture.postgresql.ResetStatementCount()
	if _, err = repository.enqueueConversationRun(t.Context(), preparedConversation.ID, preparedConversation, preparedSend, authority, &preparedEnvelope); err != nil {
		t.Fatal(err)
	}
	preparedStatements := fixture.postgresql.StatementCount()

	unpreparedSend := agentsdk.ConversationSend{ClientMessageID: "unprepared-admission-message", Message: "review"}
	unpreparedEnvelope := compileHarnessStoreConversationRun(t, "crun_unprepared_admission", unpreparedConversation.ID, unpreparedSend, authority, 4)
	fixture.postgresql.ResetStatementCount()
	if _, err = repository.enqueueConversationRun(t.Context(), unpreparedConversation.ID, agentsdk.Conversation{}, unpreparedSend, authority, &unpreparedEnvelope); err != nil {
		t.Fatal(err)
	}
	unpreparedStatements := fixture.postgresql.StatementCount()
	if preparedStatements != 9 {
		t.Fatalf("prepared admission statements=%d want=9", preparedStatements)
	}
	if unpreparedStatements != preparedStatements+1 {
		t.Fatalf("prepared admission statements=%d unprepared=%d want exactly one root read removed", preparedStatements, unpreparedStatements)
	}
}

func TestPostgreSQLConversationInputAdmissionUsesOneStatement(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository, authority := fixture.prepareConversationClaims(t, 1, false)
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "input-admission-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim Conversation Run found=%t err=%v", found, err)
	}
	input := agentsdk.ConversationModelRequest{
		Purpose: "reply", Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "atomic input admission"}},
	}
	if _, frozen, freezeErr := repository.ModelInput(t.Context(), claim, &input); freezeErr != nil || !frozen {
		t.Fatalf("freeze Conversation Model input found=%t err=%v", frozen, freezeErr)
	}
	var beforeSequence int64
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT event_seq FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3", agentRunKindConversation, conversationRunScopeKey(claim.Authority, claim.Run.ConversationID), claim.Run.ID).Scan(&beforeSequence); err != nil {
		t.Fatal(err)
	}

	epoch := strings.Repeat("a", 64)
	fixture.postgresql.ResetStatementCount()
	changed, err := repository.AdmitConversationInput(t.Context(), claim, -1, conversationContextInputRevision, epoch)
	if err != nil || !changed {
		t.Fatalf("atomic input admission changed=%t err=%v", changed, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("atomic input admission statements=%d want=1", statements)
	}

	fixture.postgresql.ResetStatementCount()
	changed, err = repository.AdmitConversationInput(t.Context(), claim, -1, conversationContextInputRevision, epoch)
	if err != nil || changed {
		t.Fatalf("replayed input admission changed=%t err=%v", changed, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("replayed input admission statements=%d want=1", statements)
	}

	var savedEpoch string
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT authorization_epoch FROM "+fixture.store.Renderer().Table(conversationStepInputTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND step_no=$4", conversationOwner(claim.Authority), claim.Run.ConversationID, claim.Run.ID, -1).Scan(&savedEpoch); err != nil || savedEpoch != epoch {
		t.Fatalf("saved authorization epoch=%q err=%v", savedEpoch, err)
	}
	var eventSequence int64
	var eventPayload []byte
	if err = fixture.store.Database().QueryRowContext(t.Context(), "SELECT seq,payload_json FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND item_kind=$3 AND run_id=$4 AND seq=$5", conversationOwner(claim.Authority), claim.Run.ConversationID, conversationItemRunEvent, claim.Run.ID, beforeSequence+1).Scan(&eventSequence, &eventPayload); err != nil {
		t.Fatal(err)
	}
	var event agentsdk.ConversationEvent
	if err = unmarshalDurableJSON(eventPayload, &event); err != nil || eventSequence != beforeSequence+1 || event.Seq != eventSequence || event.Type != "context.input_admitted" {
		t.Fatalf("atomic input admission event sequence=%d event=%+v err=%v", eventSequence, event, err)
	}
}

func TestPostgreSQLConversationModelInputFreezeUsesOneStatement(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository, authority := fixture.prepareConversationClaims(t, 1, false)
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "model-input-freeze-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim Conversation Run found=%t err=%v", found, err)
	}
	input := agentsdk.ConversationModelRequest{
		Purpose: "reply", IdempotencyKey: "atomic-model-input", MaxOutputBytes: 1024,
		Messages:      []agentsdk.ConversationModelMessage{{Role: "system", Content: "Answer safely."}, {Role: "user", Content: "freeze atomically"}},
		Sources:       &agentsdk.ConversationSources{Version: 1, Runs: []agentsdk.ConversationRunReference{{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, BeforeStep: 0}}},
		ContextWindow: &agentsdk.ConversationContextWindow{LimitBytes: 65536, InputBytes: 4096, PressurePermille: 62},
	}
	fixture.postgresql.ResetStatementCount()
	frozen, saved, err := repository.ModelInput(t.Context(), claim, &input)
	if err != nil || !saved || frozen.IdempotencyKey != input.IdempotencyKey {
		t.Fatalf("atomic model input freeze saved=%t input=%+v err=%v", saved, frozen, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("atomic model input freeze statements=%d want=1", statements)
	}

	var inputs, sources, fragments, parents, events int
	owner := conversationOwner(claim.Authority)
	database := fixture.store.Database()
	if err = database.QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationStepInputTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND step_no=-1", owner, claim.Run.ConversationID, claim.Run.ID).Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationStepSourceTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND step_no=-1", owner, claim.Run.ConversationID, claim.Run.ID).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationContextFragmentTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND step_no=-1", owner, claim.Run.ConversationID, claim.Run.ID).Scan(&fragments); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationContextParentTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND step_no=-1", owner, claim.Run.ConversationID, claim.Run.ID).Scan(&parents); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT count(*) FROM "+fixture.store.Renderer().Table(conversationItemTable)+" WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND item_kind=$4 AND payload_json LIKE '%context.assembled%'", owner, claim.Run.ConversationID, claim.Run.ID, conversationItemRunEvent).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if inputs != 1 || sources != 1 || fragments < 4 || parents < 3 || events != 1 {
		t.Fatalf("atomic model input projections inputs=%d sources=%d fragments=%d parents=%d events=%d", inputs, sources, fragments, parents, events)
	}
	replayed, replayedFound, replayErr := repository.ModelInput(t.Context(), claim, &input)
	if replayErr != nil || !replayedFound || replayed.Sources == nil || len(replayed.Sources.Runs) != 1 || replayed.Sources.Runs[0] != input.Sources.Runs[0] {
		t.Fatalf("replayed atomic model input lost sources: found=%t input=%+v err=%v", replayedFound, replayed, replayErr)
	}
}

func TestPostgreSQLOrdinaryTaskAdmissionAndDirectClaimStatementBudget(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	workerMigrations, err := sharedworkerscope.SchemaMigrationsForDialect(fixture.store.Renderer())
	if err != nil {
		t.Fatal(err)
	}
	if err = (databasetest.PostgreSQLMigrationBatch{}).Apply(t.Context(), fixture.postgresql.Database(), workerMigrations); err != nil {
		t.Fatal(err)
	}
	repository := newTestAgentTaskRunStore(t, fixture.store)
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "atomic-admission-claim-run", TenantID: "atomic-admission-claim-tenant", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "atomic-admission-claim-command",
		MaxAttempts: 1, CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	fixture.postgresql.ResetStatementCount()
	created, replayed, err := createAgentTestTaskRun(t, repository, run)
	if err != nil || replayed || created.ID != run.ID {
		t.Fatalf("create=%+v replayed=%v err=%v", created, replayed, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("ordinary Task admission statements=%d want=1", statements)
	}

	fixture.postgresql.ResetStatementCount()
	claim, committed, found, err := repository.ClaimAgentTaskRunWithCommittedState(t.Context(), run.TenantID, run.ID, "worker-1", now.Add(time.Millisecond), time.Minute)
	if err != nil || !found || claim.Run.Status != agentmodel.AgentTaskRunRunning || claim.Run.Attempt != 1 {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	if !committed.Valid() || committed.RunNamespace != agentRunKindTask || committed.ScopeKey != run.TenantID ||
		committed.State.RunID() != harness.RunID(run.ID) || committed.State.Status() != harness.RunStateRunning ||
		committed.Revision != committed.State.Sequence() || committed.Fence.Owner != claim.Lease.Owner ||
		committed.Fence.Token != claim.Lease.FencingToken {
		t.Fatalf("atomic claim committed state drift: claim=%+v committed=%+v", claim, committed)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 2 {
		t.Fatalf("ordinary Task direct Claim+Start statements=%d want=2", statements)
	}
}

func TestPostgreSQLWorkflowCallbackClaimAndAcknowledgementUseOneStatementEach(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	workerMigrations, err := sharedworkerscope.SchemaMigrationsForDialect(fixture.store.Renderer())
	if err != nil {
		t.Fatal(err)
	}
	if err = (databasetest.PostgreSQLMigrationBatch{}).Apply(t.Context(), fixture.postgresql.Database(), workerMigrations); err != nil {
		t.Fatal(err)
	}
	repository := newTestAgentTaskRunStore(t, fixture.store)
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	completedAt := now.Add(-time.Second)
	run := agentmodel.AgentTaskRun{
		ID: "atomic-workflow-callback-run", TenantID: "atomic-workflow-callback-tenant", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunSucceeded, Outcome: "success", IdempotencyKey: "atomic-workflow-callback-command",
		MaxAttempts: 1, CreatedAt: now.Add(-time.Minute), UpdatedAt: completedAt, CompletedAt: &completedAt, Revision: 4,
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"},
	}
	created, replayed, err := createAgentTestTaskRun(t, repository, run)
	if err != nil || replayed {
		t.Fatalf("create replayed=%v err=%v", replayed, err)
	}
	claimed := created
	claimed.Reconciliation.State = "workflow_callback_delivering"
	claimed.Reconciliation.Reason = "workflow completion callback delivery is in progress"
	claimed.Reconciliation.LastCheckedAt = &now
	claimed.UpdatedAt, claimed.Revision = now, claimed.Revision+1
	fixture.postgresql.ResetStatementCount()
	owned, err := repository.ClaimTaskWorkflowCompletionDelivery(t.Context(), claimed, created.Revision, now.Add(-2*time.Minute))
	if err != nil || !owned {
		t.Fatalf("callback owned=%v err=%v", owned, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("workflow callback claim statements=%d want=1", statements)
	}

	delivered := claimed
	delivered.Reconciliation.Required = false
	delivered.Reconciliation.State = "workflow_callback_delivered"
	delivered.Reconciliation.Reason = ""
	delivered.UpdatedAt, delivered.Revision = now.Add(time.Millisecond), delivered.Revision+1
	fixture.postgresql.ResetStatementCount()
	acknowledged, err := repository.UpdateTaskWorkflowCompletionDelivered(t.Context(), delivered, claimed.Revision)
	if err != nil || !acknowledged {
		t.Fatalf("callback acknowledged=%v err=%v", acknowledged, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("workflow callback acknowledgement statements=%d want=1", statements)
	}
}

func (fixture *postgresHarnessFixture) prepareDispatchRequests(testingContext testing.TB, prefix string, requestCount, effectCount int) []harness.CommitRequest {
	testingContext.Helper()
	if fixture == nil || fixture.store == nil || fixture.commits == nil || fixture.kernel == nil || requestCount < 1 || effectCount < 1 {
		testingContext.Fatal("PostgreSQL Harness dispatch request factory is invalid")
	}
	requests := make([]harness.CommitRequest, requestCount)
	for requestIndex := range requests {
		runID := harness.RunID(fmt.Sprintf("%s-run-%09d", prefix, requestIndex))
		scope := fmt.Sprintf("%s-scope-%09d", prefix, requestIndex)
		fence := harness.LeaseFence{Owner: prefix + "-worker", Token: 1}
		state, err := harness.NewState(runID)
		if err != nil {
			testingContext.Fatalf("create PostgreSQL dispatch state %d: %v", requestIndex, err)
		}
		seedHarnessCommitRun(testingContext, fixture.store, scope, runID, fence)
		started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 1})
		if err != nil {
			testingContext.Fatalf("start PostgreSQL dispatch state %d: %v", requestIndex, err)
		}
		if _, err = fixture.commits.CommitDecision(testingContext.Context(), harnessCommitTestRequest(scope, fence, started)); err != nil {
			testingContext.Fatalf("commit PostgreSQL dispatch start %d: %v", requestIndex, err)
		}
		effects := make([]harness.EffectRequest, effectCount)
		for effectIndex := range effects {
			effectID := harness.EffectID(fmt.Sprintf("%s-effect-%03d", prefix, effectIndex))
			effects[effectIndex] = harness.EffectRequest{
				ID: effectID, IdempotencyKey: fmt.Sprintf("%s:%09d:%03d", prefix, requestIndex, effectIndex),
				Kind: harness.EffectKindTool, HandlerKey: "postgres-load-tool", HandlerVersion: "1",
				Input: harnessCommitTestInput(testingContext, "test.postgres.load.effect", map[string]any{"index": effectIndex}),
			}
		}
		dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: effects})
		if err != nil {
			testingContext.Fatalf("dispatch PostgreSQL load batch %d: %v", requestIndex, err)
		}
		requests[requestIndex] = harnessCommitTestRequest(scope, fence, dispatched)
	}
	return requests
}

func (load *postgresCommitLoad) Run(ctx context.Context) (postgresCommitLoadMetrics, error) {
	if load == nil || load.fixture == nil || load.fixture.commits == nil || load.fixture.postgresql == nil || len(load.requests) == 0 || load.workers < 1 {
		return postgresCommitLoadMetrics{}, errors.New("PostgreSQL Harness commit load is invalid")
	}
	latencies := make([]time.Duration, len(load.requests))
	queueWaits := make([]time.Duration, len(load.requests))
	failures := make([]error, len(load.requests))
	var next atomic.Int64
	next.Store(-1)
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(load.workers)
	load.fixture.postgresql.ResetStatementCount()
	poolBefore := load.fixture.postgresql.Database().Stats()
	var releasedAt time.Time
	for workerIndex := 0; workerIndex < load.workers; workerIndex++ {
		go func() {
			defer workers.Done()
			<-start
			for {
				requestIndex := int(next.Add(1))
				if requestIndex >= len(load.requests) {
					return
				}
				queueWaits[requestIndex] = time.Since(releasedAt)
				operationStartedAt := time.Now()
				_, err := load.fixture.commits.CommitDecision(ctx, load.requests[requestIndex])
				latencies[requestIndex] = time.Since(operationStartedAt)
				if err != nil {
					failures[requestIndex] = fmt.Errorf("commit PostgreSQL load request %d: %w", requestIndex, err)
				}
			}
		}()
	}
	releasedAt = time.Now()
	close(start)
	workers.Wait()
	duration := time.Since(releasedAt)
	poolAfter := load.fixture.postgresql.Database().Stats()
	joined := make([]error, 0)
	for _, err := range failures {
		if err != nil {
			joined = append(joined, err)
		}
	}
	if err := errors.Join(joined...); err != nil {
		return postgresCommitLoadMetrics{}, err
	}
	sorted := append([]time.Duration(nil), latencies...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
	sortedQueueWaits := append([]time.Duration(nil), queueWaits...)
	sort.Slice(sortedQueueWaits, func(left, right int) bool { return sortedQueueWaits[left] < sortedQueueWaits[right] })
	return postgresCommitLoadMetrics{
		Workers: load.workers, Operations: len(load.requests), Statements: load.fixture.postgresql.StatementCount(), Duration: duration,
		QueueP50: percentileDuration(sortedQueueWaits, 0.50), QueueP95: percentileDuration(sortedQueueWaits, 0.95), QueueP99: percentileDuration(sortedQueueWaits, 0.99),
		P50: percentileDuration(sorted, 0.50), P95: percentileDuration(sorted, 0.95), P99: percentileDuration(sorted, 0.99),
		PoolWaitCount: poolAfter.WaitCount - poolBefore.WaitCount, PoolWaitDuration: poolAfter.WaitDuration - poolBefore.WaitDuration,
		OperationsPerSecond: float64(len(load.requests)) / duration.Seconds(),
	}, nil
}

func percentileDuration(sorted []time.Duration, percentile float64) time.Duration {
	if len(sorted) == 0 || percentile <= 0 || percentile > 1 {
		return 0
	}
	index := int(math.Ceil(float64(len(sorted))*percentile)) - 1
	return sorted[max(0, index)]
}

func (fixture *postgresHarnessFixture) verifyEffectLifecycleBatch(testingContext testing.TB, size int) postgresEffectLifecycleStatementCounts {
	testingContext.Helper()
	state, err := harness.NewState(harness.RunID(fmt.Sprintf("postgres-batch-%03d", size)))
	if err != nil {
		testingContext.Fatalf("create PostgreSQL Harness state: %v", err)
	}
	scope := fmt.Sprintf("postgres-scope-%03d", size)
	fence := harness.LeaseFence{Owner: "postgres-worker", Token: 1}
	seedHarnessCommitRun(testingContext, fixture.store, scope, state.RunID(), fence)

	started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 1})
	if err != nil {
		testingContext.Fatalf("start PostgreSQL Harness run: %v", err)
	}
	if _, err = fixture.commits.CommitDecision(testingContext.Context(), harnessCommitTestRequest(scope, fence, started)); err != nil {
		testingContext.Fatalf("commit PostgreSQL Harness start: %v", err)
	}

	effects := make([]harness.EffectRequest, size)
	effectIDs := make([]harness.EffectID, size)
	settlements := make([]harness.EffectSettlement, size)
	for index := range effects {
		effectID := harness.EffectID(fmt.Sprintf("postgres-effect-%03d", index))
		input := harnessCommitTestInput(testingContext, "test.postgres.effect", map[string]any{"index": index})
		result := harnessCommitTestInput(testingContext, "test.postgres.result", map[string]any{"index": index})
		receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
		if receiptErr != nil {
			testingContext.Fatalf("create PostgreSQL Effect receipt %d: %v", index, receiptErr)
		}
		effects[index] = harness.EffectRequest{
			ID: effectID, IdempotencyKey: fmt.Sprintf("postgres:%03d", index), Kind: harness.EffectKindTool,
			HandlerKey: "postgres-test-tool", HandlerVersion: "1", Input: input,
		}
		effectIDs[index] = effectID
		settlements[index] = harness.EffectSettlement{EffectID: effectID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
	}

	dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: effects})
	if err != nil {
		testingContext.Fatalf("dispatch PostgreSQL Effect batch size %d: %v", size, err)
	}
	dispatchRequest := harnessCommitTestRequest(scope, fence, dispatched)
	dispatchBatch, err := newHarnessEffectMutationBatch(dispatchRequest)
	if err != nil {
		testingContext.Fatalf("compile PostgreSQL Effect batch size %d: %v", size, err)
	}
	statements, err := dispatchBatch.statements(fixture.store.Renderer(), dispatchRequest)
	if err != nil {
		testingContext.Fatalf("build PostgreSQL Effect batch size %d: %v", size, err)
	}
	if len(statements) != 1 {
		testingContext.Fatalf("PostgreSQL Effect batch size %d generated %d statements, want 1", size, len(statements))
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(testingContext.Context(), dispatchRequest); err != nil {
		testingContext.Fatalf("commit PostgreSQL Effect batch size %d: %v", size, err)
	}
	statementCounts := postgresEffectLifecycleStatementCounts{Dispatch: fixture.postgresql.StatementCount()}

	executing, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: 3, EffectIDs: effectIDs})
	if err != nil {
		testingContext.Fatalf("start PostgreSQL Effect batch size %d: %v", size, err)
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(testingContext.Context(), harnessCommitTestRequest(scope, fence, executing)); err != nil {
		testingContext.Fatalf("commit PostgreSQL Effect start batch size %d: %v", size, err)
	}
	statementCounts.Started = fixture.postgresql.StatementCount()

	settled, err := fixture.kernel.Advance(executing.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: 4, Settlements: settlements})
	if err != nil {
		testingContext.Fatalf("settle PostgreSQL Effect batch size %d: %v", size, err)
	}
	fixture.postgresql.ResetStatementCount()
	if _, err = fixture.commits.CommitDecision(testingContext.Context(), harnessCommitTestRequest(scope, fence, settled)); err != nil {
		testingContext.Fatalf("commit PostgreSQL Effect settlement batch size %d: %v", size, err)
	}
	statementCounts.Settled = fixture.postgresql.StatementCount()

	statement, args, err := query.NewSelectBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Projections(query.Project(query.CountAll())).
		Where(query.And(
			query.Equal("run_namespace", agentRunKindConversation),
			query.Equal("scope_key", scope),
			query.Equal("run_id", string(state.RunID())),
			query.Equal("status", string(harness.EffectStateSucceeded)),
		)).Build()
	if err != nil {
		testingContext.Fatalf("build PostgreSQL settled Effect count: %v", err)
	}
	var count int
	if err = fixture.store.Database().QueryRowContext(testingContext.Context(), statement, args...).Scan(&count); err != nil {
		testingContext.Fatalf("count PostgreSQL settled Effects: %v", err)
	}
	if count != size {
		testingContext.Fatalf("PostgreSQL settled Effect count=%d want=%d", count, size)
	}
	return statementCounts
}

func TestHarnessCommitStorePostgreSQLBatchesEffectLifecycle(t *testing.T) {
	const expectedStatementsPerPhase int64 = 6
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("effects_%03d", size), func(t *testing.T) {
			counts := newPostgresHarnessFixture(t).verifyEffectLifecycleBatch(t, size)
			t.Logf("PostgreSQL CommitDecision statements dispatch=%d started=%d settled=%d effects=%d", counts.Dispatch, counts.Started, counts.Settled, size)
			expectedSettledStatements := expectedStatementsPerPhase
			if size == 1 {
				expectedSettledStatements = 1
			}
			if counts.Dispatch != expectedStatementsPerPhase || counts.Started != expectedStatementsPerPhase || counts.Settled != expectedSettledStatements {
				t.Fatalf(
					"PostgreSQL lifecycle statements=%+v effects=%d want dispatch=%d started=%d settled=%d",
					counts, size, expectedStatementsPerPhase, expectedStatementsPerPhase, expectedSettledStatements,
				)
			}
		})
	}
}

func TestHarnessCommitStorePostgreSQLConcurrentCommits(t *testing.T) {
	const operations = 128
	const statementsPerCommit int64 = 6
	for _, workerCount := range []int{1, 8, 32, 128} {
		t.Run(fmt.Sprintf("workers_%03d", workerCount), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			requests := fixture.prepareDispatchRequests(t, fmt.Sprintf("postgres-load-%03d", workerCount), operations, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			metrics, err := (&postgresCommitLoad{fixture: fixture, requests: requests, workers: workerCount}).Run(ctx)
			if err != nil {
				t.Fatalf("run PostgreSQL Harness commit load: %v", err)
			}
			if metrics.Statements != int64(operations)*statementsPerCommit {
				t.Fatalf("PostgreSQL concurrent statements=%d workers=%d want=%d", metrics.Statements, workerCount, int64(operations)*statementsPerCommit)
			}
			t.Logf(
				"PostgreSQL concurrent Harness commits workers=%d operations=%d throughput=%.2f/s queue_p50=%s queue_p95=%s queue_p99=%s operation_p50=%s operation_p95=%s operation_p99=%s pool_wait_count=%d pool_wait_duration=%s statements=%d",
				metrics.Workers, metrics.Operations, metrics.OperationsPerSecond,
				metrics.QueueP50, metrics.QueueP95, metrics.QueueP99, metrics.P50, metrics.P95, metrics.P99,
				metrics.PoolWaitCount, metrics.PoolWaitDuration, metrics.Statements,
			)
		})
	}
}

func TestHarnessCommitStorePostgreSQLObservesRowLockWait(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	request := fixture.prepareDispatchRequests(t, "postgres-row-lock", 1, 1)[0]
	blocker, err := fixture.postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatalf("begin PostgreSQL row-lock blocker: %v", err)
	}
	released := false
	defer func() {
		if !released {
			if rollbackErr := blocker.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("rollback PostgreSQL row-lock blocker: %v", rollbackErr)
			}
		}
	}()
	lockStatement, lockArguments, err := query.NewSelectBuilder(fixture.store.Renderer(), agentRunTable).
		Columns("run_id").
		Where(query.And(
			query.Equal("run_kind", request.RunNamespace), query.Equal("scope_key", request.ScopeKey),
			query.Equal("run_id", string(request.Decision.Transition.After.RunID())),
		)).ForUpdate().Build()
	if err != nil {
		t.Fatalf("compile PostgreSQL row-lock blocker: %v", err)
	}
	var lockedRunID string
	if err = blocker.QueryRowContext(t.Context(), lockStatement, lockArguments...).Scan(&lockedRunID); err != nil {
		t.Fatalf("lock PostgreSQL Harness row: %v", err)
	}

	resultChannel := make(chan postgresCommitResult, 1)
	go func() {
		startedAt := time.Now()
		receipt, commitErr := fixture.commits.CommitDecision(t.Context(), request)
		resultChannel <- postgresCommitResult{receipt: receipt, err: commitErr, elapsed: time.Since(startedAt)}
	}()

	waitContext, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	observedLockWait := false
	for !observedLockWait && waitContext.Err() == nil {
		var waiting int
		if err = fixture.postgresql.Database().QueryRowContext(waitContext, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, "%"+fixture.postgresql.Schema()+"%").Scan(&waiting); err != nil {
			break
		}
		observedLockWait = waiting > 0
		if !observedLockWait {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if rollbackErr := blocker.Rollback(); rollbackErr != nil {
		t.Fatalf("release PostgreSQL row-lock blocker: %v", rollbackErr)
	}
	released = true
	result := <-resultChannel
	if err != nil {
		t.Fatalf("observe PostgreSQL row-lock wait: %v", err)
	}
	if !observedLockWait {
		t.Fatal("PostgreSQL Harness commit did not expose an observable row-lock wait")
	}
	if result.err != nil {
		t.Fatalf("commit after PostgreSQL row-lock release: %v", result.err)
	}
	if result.receipt.Duplicate || result.elapsed <= 0 {
		t.Fatalf("unexpected PostgreSQL row-lock commit result: %+v elapsed=%s", result.receipt, result.elapsed)
	}
	t.Logf("PostgreSQL Harness row-lock wait observed; blocked commit elapsed=%s", result.elapsed)
}

func TestConversationHeartbeatRetriesPostgreSQLLockTimeoutWithoutSelfFencing(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "heartbeat-lock-timeout"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "heartbeat-lock-timeout-message", Message: "hold the run row"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "heartbeat-lock-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("claim=%+v found=%t err=%v", claim, found, err)
	}
	blocker, err := fixture.store.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			if rollbackErr := blocker.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("rollback Conversation heartbeat blocker: %v", rollbackErr)
			}
		}
	}()
	statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentRunTable).
		Set("updated_at", time.Now().UTC().UnixMilli()).
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("run_id", run.ID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = blocker.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	type heartbeatResult struct {
		retained bool
		err      error
	}
	result := make(chan heartbeatResult, 1)
	go func() {
		retained, heartbeatErr := repository.Heartbeat(t.Context(), claim, time.Minute)
		result <- heartbeatResult{retained: retained, err: heartbeatErr}
	}()
	// PostgreSQL connections use a 5s lock_timeout. Keep the row locked just
	// beyond that boundary so the first UPDATE fails transiently, then prove a
	// repository-owned retry renews the same fence instead of cancelling work.
	timer := time.NewTimer(5200 * time.Millisecond)
	select {
	case <-t.Context().Done():
		if !timer.Stop() {
			<-timer.C
		}
		t.Fatal(t.Context().Err())
	case <-timer.C:
	}
	if err = blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	released = true
	select {
	case outcome := <-result:
		if outcome.err != nil || !outcome.retained {
			t.Fatalf("heartbeat self-fenced after PostgreSQL lock timeout: retained=%t err=%v", outcome.retained, outcome.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("heartbeat retry did not finish after PostgreSQL row lock release")
	}
}

func TestHarnessCommitStorePostgreSQLSameRunCASConflict(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	first := fixture.prepareDispatchRequests(t, "postgres-cas-conflict", 1, 1)[0]
	alternativeEffect := harness.EffectRequest{
		ID: "postgres-cas-alternative", IdempotencyKey: "postgres-cas-alternative", Kind: harness.EffectKindTool,
		HandlerKey: "postgres-load-tool", HandlerVersion: "1",
		Input: harnessCommitTestInput(t, "test.postgres.cas.effect", map[string]any{"alternative": true}),
	}
	alternativeDecision, err := fixture.kernel.Advance(first.Decision.Transition.Before, harness.DispatchSignal{
		Sequence: first.Decision.Transition.Sequence, OccurredAt: first.Decision.Transition.OccurredAt, Requests: []harness.EffectRequest{alternativeEffect},
	})
	if err != nil {
		t.Fatalf("compile alternative PostgreSQL CAS decision: %v", err)
	}
	second := harnessCommitTestRequest(first.ScopeKey, first.Fence, alternativeDecision)
	requests := []harness.CommitRequest{first, second}
	results := make([]postgresCommitResult, len(requests))
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(len(requests))
	for index := range requests {
		go func(index int) {
			defer workers.Done()
			<-start
			results[index].receipt, results[index].err = fixture.commits.CommitDecision(t.Context(), requests[index])
		}(index)
	}
	close(start)
	workers.Wait()
	succeeded, conflicted := 0, 0
	for index, result := range results {
		switch {
		case result.err == nil:
			succeeded++
		case errors.Is(result.err, harness.ErrRevisionConflict):
			conflicted++
		default:
			t.Fatalf("PostgreSQL same-Run CAS result %d returned unexpected error: %v", index, result.err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("PostgreSQL same-Run CAS outcomes succeeded=%d conflicted=%d, want 1/1", succeeded, conflicted)
	}
	statement, arguments, err := query.NewSelectBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Projections(query.Project(query.CountAll())).
		Where(query.And(
			query.Equal("run_namespace", first.RunNamespace), query.Equal("scope_key", first.ScopeKey),
			query.Equal("run_id", string(first.Decision.Transition.After.RunID())),
		)).Build()
	if err != nil {
		t.Fatalf("compile PostgreSQL CAS Effect count: %v", err)
	}
	var effects int
	if err = fixture.postgresql.Database().QueryRowContext(t.Context(), statement, arguments...).Scan(&effects); err != nil {
		t.Fatalf("count PostgreSQL CAS Effects: %v", err)
	}
	if effects != 1 {
		t.Fatalf("PostgreSQL same-Run CAS persisted %d Effects, want exactly one winner", effects)
	}
}

func TestHarnessCommitStorePostgreSQLFailureCarriesPhysicalReleaseCorrelation(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	request := fixture.prepareDispatchRequests(t, "postgres-log-secret", 1, 2)[0]
	request.Fence = harness.LeaseFence{Owner: "stale-owner-secret", Token: 99}

	_, err := fixture.commits.CommitDecision(t.Context(), request)
	if !errors.Is(err, harness.ErrFenceRejected) {
		t.Fatalf("PostgreSQL stale Harness fence error = %v, want ErrFenceRejected", err)
	}
	var failure agentexecution.CommitFailure
	if !errors.As(err, &failure) || failure == nil {
		t.Fatalf("PostgreSQL Harness failure has no safe correlation contract: %v", err)
	}
	correlation := failure.HarnessCommitFailureCorrelation()
	if correlation.RunRef == "" || !correlation.DecisionDigest.Valid() || correlation.EffectBatchRef == "" || correlation.LeaseOwnerRef == "" || correlation.Fence != 99 || correlation.Signal != harness.SignalKindDispatch || correlation.EffectCount != 2 {
		t.Fatalf("PostgreSQL Harness failure correlation is incomplete: %+v", correlation)
	}
	if correlation.ReleaseDigest != harness.DevelopmentReleaseDigest() {
		t.Fatalf("PostgreSQL Harness release digest = %v, want physical release digest", correlation.ReleaseDigest)
	}
	encoded, err := json.Marshal(correlation)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"postgres-log-secret", "stale-owner-secret"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("PostgreSQL Harness failure log leaked %q: %s", forbidden, encoded)
		}
	}
}

var benchmarkPostgresHarnessReceipt harness.CommitReceipt
var benchmarkPostgresCommittedState harness.CommittedState

func BenchmarkHarnessCommitStorePostgreSQLCommitDecision(b *testing.B) {
	for _, size := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("effects_%03d", size), func(b *testing.B) {
			fixture := newPostgresHarnessFixture(b)
			requests := fixture.prepareDispatchRequests(b, fmt.Sprintf("postgres-benchmark-%03d", size), b.N, size)
			fixture.postgresql.ResetStatementCount()
			b.ReportAllocs()
			b.ResetTimer()
			for iteration := range requests {
				receipt, err := fixture.commits.CommitDecision(b.Context(), requests[iteration])
				if err != nil {
					b.Fatalf("commit PostgreSQL benchmark batch: %v", err)
				}
				benchmarkPostgresHarnessReceipt = receipt
			}
			b.StopTimer()
			b.ReportMetric(float64(size), "effects/op")
			b.ReportMetric(float64(fixture.postgresql.StatementCount())/float64(b.N), "statements/op")
		})
	}
}

func BenchmarkHarnessCommitStorePostgreSQLLoadCommittedState(b *testing.B) {
	b.StopTimer()
	fixture := newPostgresHarnessFixture(b)
	requests := fixture.prepareDispatchRequests(b, "postgres-benchmark-projection-read", b.N, 1)
	fixture.postgresql.ResetStatementCount()
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	for _, request := range requests {
		state, found, err := fixture.commits.LoadCommittedState(b.Context(), request.RunNamespace, request.ScopeKey, request.Decision.Transition.After.RunID())
		if err != nil || !found {
			b.Fatalf("read PostgreSQL committed Harness projection: found=%t err=%v", found, err)
		}
		benchmarkPostgresCommittedState = state
	}
	b.StopTimer()
	b.ReportMetric(float64(fixture.postgresql.StatementCount())/float64(b.N), "statements/op")
}

func TestHarnessCommitStorePostgreSQLCommittedStateReadStatementBudget(t *testing.T) {
	const reads = 10
	fixture := newPostgresHarnessFixture(t)
	requests := fixture.prepareDispatchRequests(t, "postgres-projection-read-gate", reads, 1)
	fixture.postgresql.ResetStatementCount()
	for _, request := range requests {
		if _, found, err := fixture.commits.LoadCommittedState(t.Context(), request.RunNamespace, request.ScopeKey, request.Decision.Transition.After.RunID()); err != nil || !found {
			t.Fatalf("read PostgreSQL committed Harness projection: found=%t err=%v", found, err)
		}
	}
	if statements := fixture.postgresql.StatementCount(); statements != reads {
		t.Fatalf("PostgreSQL committed projection reads used %d statements for %d rows, want one per point read", statements, reads)
	}
}

func BenchmarkHarnessCommitStorePostgreSQLEffectsStarted(b *testing.B) {
	benchmarkPostgresHarnessEffectPhase(b, harness.SignalKindEffectsStarted)
}

func BenchmarkHarnessCommitStorePostgreSQLEffectsSettled(b *testing.B) {
	benchmarkPostgresHarnessEffectPhase(b, harness.SignalKindEffectsSettled)
}

func benchmarkPostgresHarnessEffectPhase(b *testing.B, phase harness.SignalKind) {
	b.Helper()
	for _, size := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("effects_%03d", size), func(b *testing.B) {
			b.StopTimer()
			fixture := newPostgresHarnessFixture(b)
			requests := fixture.prepareEffectPhaseRequests(b, fmt.Sprintf("postgres-benchmark-%s-%03d", phase, size), b.N, size, phase)
			fixture.postgresql.ResetStatementCount()
			b.ReportAllocs()
			b.ResetTimer()
			b.StartTimer()
			for iteration := range requests {
				receipt, err := fixture.commits.CommitDecision(b.Context(), requests[iteration])
				if err != nil {
					b.Fatalf("commit PostgreSQL %s benchmark batch: %v", phase, err)
				}
				benchmarkPostgresHarnessReceipt = receipt
			}
			b.StopTimer()
			b.ReportMetric(float64(size), "effects/op")
			b.ReportMetric(float64(fixture.postgresql.StatementCount())/float64(b.N), "statements/op")
		})
	}
}

func (fixture *postgresHarnessFixture) prepareEffectPhaseRequests(testingContext testing.TB, prefix string, requestCount, effectCount int, phase harness.SignalKind) []harness.CommitRequest {
	testingContext.Helper()
	if phase != harness.SignalKindEffectsStarted && phase != harness.SignalKindEffectsSettled {
		testingContext.Fatalf("unsupported PostgreSQL Effect benchmark phase %q", phase)
	}
	dispatches := fixture.prepareDispatchRequests(testingContext, prefix, requestCount, effectCount)
	requests := make([]harness.CommitRequest, len(dispatches))
	for requestIndex, dispatch := range dispatches {
		if _, err := fixture.commits.CommitDecision(testingContext.Context(), dispatch); err != nil {
			testingContext.Fatalf("prepare PostgreSQL Effect dispatch %d: %v", requestIndex, err)
		}
		effectIDs := make([]harness.EffectID, len(dispatch.Decision.Effects))
		for effectIndex, effect := range dispatch.Decision.Effects {
			effectIDs[effectIndex] = effect.ID
		}
		started, err := fixture.kernel.Advance(dispatch.Decision.Transition.After, harness.EffectsStartedSignal{
			Sequence: 3, OccurredAt: 3, EffectIDs: effectIDs,
		})
		if err != nil {
			testingContext.Fatalf("compile PostgreSQL Effect start %d: %v", requestIndex, err)
		}
		startedRequest := harnessCommitTestRequest(dispatch.ScopeKey, dispatch.Fence, started)
		if phase == harness.SignalKindEffectsStarted {
			requests[requestIndex] = startedRequest
			continue
		}
		if _, err = fixture.commits.CommitDecision(testingContext.Context(), startedRequest); err != nil {
			testingContext.Fatalf("prepare PostgreSQL Effect start %d: %v", requestIndex, err)
		}
		settlements := make([]harness.EffectSettlement, len(effectIDs))
		for effectIndex, effectID := range effectIDs {
			result := harnessCommitTestInput(testingContext, "test.postgres.benchmark.result", map[string]any{"index": effectIndex})
			receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
			if receiptErr != nil {
				testingContext.Fatalf("prepare PostgreSQL Effect receipt %d/%d: %v", requestIndex, effectIndex, receiptErr)
			}
			settlements[effectIndex] = harness.EffectSettlement{EffectID: effectID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
		}
		settled, err := fixture.kernel.Advance(started.Transition.After, harness.EffectsSettledSignal{
			Sequence: 4, OccurredAt: 4, Settlements: settlements,
		})
		if err != nil {
			testingContext.Fatalf("compile PostgreSQL Effect settlement %d: %v", requestIndex, err)
		}
		requests[requestIndex] = harnessCommitTestRequest(dispatch.ScopeKey, dispatch.Fence, settled)
	}
	return requests
}

var benchmarkConversationClaim agentpersistence.ConversationClaim

func BenchmarkConversationReadyQueuePostgreSQLClaim(b *testing.B) {
	benchmarkConversationPostgreSQLClaim(b, false)
}

func BenchmarkConversationReadyQueuePostgreSQLLeaseTakeover(b *testing.B) {
	benchmarkConversationPostgreSQLClaim(b, true)
}

func benchmarkConversationPostgreSQLClaim(b *testing.B, takeover bool) {
	b.Helper()
	b.StopTimer()
	fixture := newPostgresHarnessFixture(b)
	repository, authority := fixture.prepareConversationClaims(b, b.N, takeover)
	fixture.postgresql.ResetStatementCount()
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	for index := 0; index < b.N; index++ {
		claim, found, err := repository.Claim(b.Context(), authority.RuntimeID, "postgres-benchmark-worker", time.Minute)
		if err != nil || !found {
			b.Fatalf("claim PostgreSQL Ready Queue run %d: found=%t err=%v", index, found, err)
		}
		benchmarkConversationClaim = claim
	}
	b.StopTimer()
	b.ReportMetric(float64(fixture.postgresql.StatementCount())/float64(b.N), "statements/op")
}

func (fixture *postgresHarnessFixture) prepareConversationClaims(testingContext testing.TB, count int, takeover bool) (*ConversationStore, agentsdk.ConversationAuthority) {
	testingContext.Helper()
	if fixture == nil || fixture.store == nil || count < 1 {
		testingContext.Fatal("PostgreSQL Conversation claim fixture is invalid")
	}
	repository := newTestConversationStore(testingContext, fixture.store)
	authority := conversationTestAuthority()
	for index := 0; index < count; index++ {
		identity := fmt.Sprintf("postgres-ready-%t-%09d", takeover, index)
		conversation, err := repository.Create(testingContext.Context(), agentsdk.ConversationCreate{ClientID: identity}, authority)
		if err != nil {
			testingContext.Fatalf("create PostgreSQL Ready Queue conversation %d: %v", index, err)
		}
		send := agentsdk.ConversationSend{ClientMessageID: identity + "-message", Message: "benchmark ready queue claim"}
		envelope := compileHarnessStoreConversationRun(testingContext, "crun_"+identity, conversation.ID, send, authority, 4)
		if _, err = repository.EnqueueConversationRun(testingContext.Context(), conversation, send, authority, envelope); err != nil {
			testingContext.Fatalf("enqueue PostgreSQL Ready Queue run %d: %v", index, err)
		}
	}
	if !takeover {
		return repository, authority
	}
	for index := 0; index < count; index++ {
		if _, found, err := repository.Claim(testingContext.Context(), authority.RuntimeID, "postgres-crashed-worker", time.Minute); err != nil || !found {
			testingContext.Fatalf("prepare PostgreSQL lease takeover %d: found=%t err=%v", index, found, err)
		}
	}
	statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentRunTable).
		Set("lease_expires_at", int64(1)).
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("runtime_id", authority.RuntimeID), query.Equal("status", "running"))).Build()
	if err != nil {
		testingContext.Fatalf("build PostgreSQL lease expiry batch: %v", err)
	}
	if _, err = fixture.store.Database().ExecContext(testingContext.Context(), statement, args...); err != nil {
		testingContext.Fatalf("expire PostgreSQL leases as one batch: %v", err)
	}
	clock := fixture.store.Renderer().Table(agentRunSchedulerClockTable)
	if _, err = fixture.store.Database().ExecContext(testingContext.Context(), "UPDATE "+clock+" SET last_recovery_at=0 WHERE queue_key=$1", runReadyQueueKey(agentRunKindConversation, authority.RuntimeID)); err != nil {
		testingContext.Fatalf("make PostgreSQL lease recovery probe due: %v", err)
	}
	return repository, authority
}

func TestConversationReadyQueuePostgreSQLStatementBudget(t *testing.T) {
	const claims = 3
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprintf("takeover_%t", takeover), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository, authority := fixture.prepareConversationClaims(t, claims, takeover)
			fixture.postgresql.ResetStatementCount()
			for index := 0; index < claims; index++ {
				if _, found, err := repository.Claim(t.Context(), authority.RuntimeID, "postgres-statement-worker", time.Minute); err != nil || !found {
					t.Fatalf("claim PostgreSQL Ready Queue run %d: found=%t err=%v", index, found, err)
				}
			}
			expected := int64(24)
			if takeover {
				expected = 30
			}
			if statements := fixture.postgresql.StatementCount(); statements != expected {
				t.Fatalf("PostgreSQL Ready Queue statements=%d claims=%d takeover=%t want=%d", statements, claims, takeover, expected)
			}
		})
	}
}

func TestConversationReadyQueuePostgreSQLConcurrentClaimsRemainUnique(t *testing.T) {
	const (
		runCount = 64
		workers  = 16
	)
	fixture := newPostgresHarnessFixture(t)
	repository, authority := fixture.prepareConversationClaims(t, runCount, false)
	var deadlocksBefore int64
	if err := fixture.store.Database().QueryRowContext(t.Context(), "SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()").Scan(&deadlocksBefore); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	claims := make(chan agentpersistence.ConversationClaim, runCount)
	errorsByWorker := make(chan error, workers)
	var claimed atomic.Int64
	var wait sync.WaitGroup
	wait.Add(workers)
	for workerIndex := 0; workerIndex < workers; workerIndex++ {
		go func(workerIndex int) {
			defer wait.Done()
			<-start
			owner := fmt.Sprintf("postgres-concurrent-worker-%02d", workerIndex)
			for claimed.Load() < runCount {
				claim, found, err := repository.Claim(ctx, authority.RuntimeID, owner, time.Minute)
				if err != nil {
					errorsByWorker <- fmt.Errorf("worker %d claim: %w", workerIndex, err)
					return
				}
				if !found {
					if ctx.Err() != nil {
						errorsByWorker <- ctx.Err()
						return
					}
					continue
				}
				claimed.Add(1)
				claims <- claim
			}
		}(workerIndex)
	}
	startedAt := time.Now()
	close(start)
	wait.Wait()
	elapsed := time.Since(startedAt)
	close(claims)
	close(errorsByWorker)
	for err := range errorsByWorker {
		t.Error(err)
	}
	seen := make(map[string]agentpersistence.ConversationClaim, runCount)
	for claim := range claims {
		if prior, duplicate := seen[claim.Run.ID]; duplicate {
			t.Fatalf("Conversation Run %q was claimed twice: first=%+v second=%+v", claim.Run.ID, prior, claim)
		}
		if claim.Fence != 2 || claim.Owner == "" || claim.Run.Status != "running" {
			t.Fatalf("invalid concurrent claim: %+v", claim)
		}
		seen[claim.Run.ID] = claim
	}
	if len(seen) != runCount || claimed.Load() != runCount {
		t.Fatalf("unique claims=%d claimed_counter=%d want=%d", len(seen), claimed.Load(), runCount)
	}
	throughput := float64(runCount) / elapsed.Seconds()
	t.Logf("Ready Queue concurrent claim throughput %.2f claims/s (%d claims in %s)", throughput, runCount, elapsed)
	if throughput < 4 {
		t.Fatalf("Ready Queue claim throughput %.2f claims/s is below the 4 claims/s acceptance floor", throughput)
	}
	var deadlocksAfter int64
	if err := fixture.store.Database().QueryRowContext(t.Context(), "SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()").Scan(&deadlocksAfter); err != nil {
		t.Fatal(err)
	}
	if deadlocksAfter != deadlocksBefore {
		t.Fatalf("Ready Queue concurrent claims added %d PostgreSQL deadlock(s)", deadlocksAfter-deadlocksBefore)
	}
}

func TestConversationReadyQueuePostgreSQLSequenceDoesNotWaitOnClockRow(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository, authority := fixture.prepareConversationClaims(t, 1, false)
	database := fixture.store.Database()
	queueKey := runReadyQueueKey(agentRunKindConversation, authority.RuntimeID)
	clockTable := fixture.store.Renderer().Table(agentRunSchedulerClockTable)
	if _, err := database.ExecContext(t.Context(), "INSERT INTO "+clockTable+" (queue_key,next_sequence,updated_at) VALUES ($1,0,0) ON CONFLICT (queue_key) DO NOTHING", queueKey); err != nil {
		t.Fatal(err)
	}
	blocker, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	var sequence int64
	if err = blocker.QueryRowContext(t.Context(), "SELECT next_sequence FROM "+clockTable+" WHERE queue_key=$1 FOR UPDATE", queueKey).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	type claimResult struct {
		found bool
		err   error
	}
	result := make(chan claimResult, 1)
	startedAt := time.Now()
	go func() {
		_, found, claimErr := repository.Claim(t.Context(), authority.RuntimeID, "postgres-clock-wait-worker", time.Minute)
		result <- claimResult{found: found, err: claimErr}
	}()
	select {
	case claimed := <-result:
		if claimed.err != nil || !claimed.found {
			t.Fatalf("claim while clock row is locked found=%v err=%v", claimed.found, claimed.err)
		}
		if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
			t.Fatalf("Ready Queue sequence claim took %s while legacy clock row was locked", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PostgreSQL Ready Queue claim waited on the legacy clock row")
	}
	if err = blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestConversationCapacityPostgreSQLBusyGuardDoesNotOccupyPoolConnection(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	if err := repository.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{
		MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 4, MaxRunningPerTenant: 4,
	}); err != nil {
		t.Fatal(err)
	}
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "postgres-capacity-skip-locked"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "postgres-capacity-message", Message: "claim"}, authority); err != nil {
		t.Fatal(err)
	}
	tenantKey := conversationStringsHash(authority.RuntimeID, authority.TenantID)
	scopeKey := authority.RuntimeID + ":" + tenantKey
	blocker, err := fixture.store.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	statement := "SELECT checkpoint FROM " + fixture.store.Renderer().Table(sharedworkerscope.TableName) + " WHERE owner=$1 AND scope_key=$2 FOR UPDATE"
	var checkpoint int64
	if err = blocker.QueryRowContext(t.Context(), statement, conversationCapacityOwner, scopeKey).Scan(&checkpoint); err != nil {
		t.Fatal(err)
	}
	type claimResult struct {
		found bool
		err   error
	}
	result := make(chan claimResult, 1)
	go func() {
		_, found, claimErr := repository.Claim(t.Context(), authority.RuntimeID, "postgres-capacity-worker", time.Minute)
		result <- claimResult{found: found, err: claimErr}
	}()
	select {
	case claimed := <-result:
		if claimed.err != nil || claimed.found {
			t.Fatalf("claim against busy capacity guard found=%v err=%v", claimed.found, claimed.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Conversation claim occupied a PostgreSQL connection waiting on the busy capacity guard")
	}
	if err = blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, found, claimErr := repository.Claim(t.Context(), authority.RuntimeID, "postgres-capacity-worker", time.Minute); claimErr != nil || !found {
		t.Fatalf("claim after capacity guard release found=%v err=%v", found, claimErr)
	}
}

func TestConversationHeartbeatPostgreSQLDistinguishesTerminalReleaseFromTakeover(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "pg-heartbeat-terminal"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "pg-heartbeat-message", Message: "finish"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "pg-heartbeat-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	if err = repository.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done"}, ""); err != nil {
		t.Fatal(err)
	}
	retained, err := repository.Heartbeat(t.Context(), claim, time.Minute)
	if err != nil || !retained {
		t.Fatalf("terminal heartbeat retained=%v err=%v", retained, err)
	}
	superseded := claim
	superseded.Fence++
	retained, err = repository.Heartbeat(t.Context(), superseded, time.Minute)
	if err != nil || retained {
		t.Fatalf("superseded heartbeat retained=%v err=%v", retained, err)
	}
}
