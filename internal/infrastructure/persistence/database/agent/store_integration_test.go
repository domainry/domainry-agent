package agent

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/sqlite"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	shareddefinition "github.com/domainry/domainry-foundation/definition"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	sharedsubjectlifecycle "github.com/domainry/domainry-foundation/subjectlifecycle"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	"github.com/domainry/domainry-orm/migration"
	_ "modernc.org/sqlite"
)

func openAgentStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	return openAgentStoreWithDSN(t, "file:"+t.Name()+"?mode=memory&cache=shared", 1)
}

func openAgentStoreWithDSN(t *testing.T, dsn string, maxConnections int) (*Store, *sql.DB) {
	t.Helper()
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(maxConnections)
	t.Cleanup(func() { _ = database.Close() })
	dialect, _ := ormdialect.New(ormdialect.SQLite)
	applyOperationMigrations(t, database, dialect.WithSchema(""))
	workerScopeMigrations, err := sharedworkerscope.SchemaMigrationsForDialect(dialect.WithSchema(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range workerScopeMigrations {
		for _, statement := range migration.Statements {
			if _, err := database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	migrations, err := schemaMigrationsForTest("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		for _, statement := range migration.Statements {
			if _, err := database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	definitionMigrations, err := shareddefinition.SchemaMigrationsForDialect(dialect.WithSchema(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range definitionMigrations {
		for _, statement := range migration.Statements {
			if _, err := database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	subjectMigrations, err := sharedsubjectlifecycle.SchemaMigrationsForDialect(dialect.WithSchema(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range subjectMigrations {
		for _, statement := range migration.Statements {
			if _, err = database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	artifactMigration, err := sharedartifact.SchemaMigrationForDialect(dialect.WithSchema(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range artifactMigration.Statements {
		if _, err = database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	store, err := NewStore(database, dialect.WithSchema(""), sqlite.NewEngine(), "agent-store-test")
	if err != nil {
		t.Fatal(err)
	}
	content, err := artifactkernel.NewContentFiles(filepath.Join(t.TempDir(), "shared-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = content.Close() })
	if err = store.BindArtifactPersistence(sharedartifact.NewSQLStore(database, dialect.WithSchema("")), content, content); err != nil {
		t.Fatal(err)
	}
	return store, database
}

type testModuleRegistrar struct{}

func (testModuleRegistrar) Driver() string { return "sqlite" }
func (testModuleRegistrar) Schema() string { return "" }
func (testModuleRegistrar) ApplyOwnedMigrations(context.Context, string, []migration.Migration) error {
	return nil
}

func newTestConversationStore(t testing.TB, store *Store) *ConversationStore {
	t.Helper()
	repository := NewConversationStore(store)
	projectors, err := ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	return repository
}

func newTestAgentTaskRunStore(t *testing.T, store *Store) *AgentTaskRunStore {
	t.Helper()
	repository := NewAgentTaskRunStore(store)
	projectors, err := TaskHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatal(err)
	}
	return repository
}

func applyOperationMigrations(t *testing.T, database *sql.DB, dialect sharedoperation.Dialect) {
	t.Helper()
	migrations, err := sharedoperation.SchemaMigrationsForDialect(dialect)
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		for _, statement := range migration.Statements {
			if _, err = database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestConversationItemsReplaceSixPrivateHistoryTables(t *testing.T) {
	_, database := openAgentStore(t)
	var count int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, conversationItemTable).Scan(&count); err != nil || count != 1 {
		t.Fatalf("conversation item table count=%d err=%v", count, err)
	}
	for _, table := range []string{"_agent_conversation_messages", "_agent_conversation_inputs", "_agent_conversation_summaries", "_agent_conversation_events", "_agent_conversation_task_agreement_updates", "_agent_conversation_task_completions"} {
		if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("retired conversation table %s count=%d err=%v", table, count, err)
		}
	}
	for _, index := range []string{"idx_agent_conversation_item_sequence_v2", "idx_agent_conversation_item_run_v2", "idx_agent_conversation_item_subject_v2"} {
		if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil || count != 1 {
			t.Fatalf("conversation item index %s count=%d err=%v", index, count, err)
		}
	}
}

func TestAgentOperationReceiptsShareOnePhysicalTableWithoutSharingStoreObjects(t *testing.T) {
	firstStore, database := openAgentStore(t)
	authority := conversationTestAuthority()
	input := agentsdk.ConversationAgentWrite{ClientID: "shared-operation", Name: "Reviewer", Instructions: "Review", ModelKey: "default", Enabled: true, MaxConcurrent: 1}
	first, err := NewConversationStore(firstStore).WriteConversationAgent(t.Context(), "", input, authority)
	if err != nil {
		t.Fatal(err)
	}

	dialect, _ := ormdialect.New(ormdialect.SQLite)
	secondStore, err := NewStore(database, dialect.WithSchema(""), sqlite.NewEngine(), "agent-store-test")
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := NewConversationStore(secondStore).WriteConversationAgent(t.Context(), "", input, authority)
	if err != nil || replayed.ID != first.ID || replayed.Revision != first.Revision {
		t.Fatalf("shared Store replay=%+v first=%+v err=%v", replayed, first, err)
	}
	var count int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _operations WHERE owner = 'agent' AND kind = 'agent.collaboration_mutation' AND status = 'succeeded'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("shared Agent operation rows=%d err=%v", count, err)
	}

	isolated, err := sql.Open("sqlite", "file:"+t.Name()+"-saas?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	isolated.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = isolated.Close() })
	applyOperationMigrations(t, isolated, dialect.WithSchema(""))
	if err = isolated.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _operations`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("isolated SaaS operation rows=%d err=%v", count, err)
	}
}

func TestPeerLinksReplaceCurrentMicroTablesAndIsolateKinds(t *testing.T) {
	_, database := openAgentStore(t)
	const owner = "owner-shared"
	const id = "link-shared"
	for _, row := range []struct {
		kind string
		peer string
	}{
		{conversationPeerLinkKindInstance, ""},
		{conversationPeerLinkKindDelegation, ""},
		{conversationPeerLinkKindParticipant, "viewer-shared"},
		{conversationPeerLinkKindUseGrant, "viewer-shared"},
	} {
		if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_peer_links (link_kind,owner_key,link_id,peer_key,scope_key,payload_json) VALUES (?,?,?,?,?,?)`, row.kind, owner, id, row.peer, id, `{}`); err != nil {
			t.Fatalf("insert peer-link kind %s: %v", row.kind, err)
		}
	}
	var count int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_peer_links WHERE owner_key=? AND link_id=?`, owner, id).Scan(&count); err != nil || count != 4 {
		t.Fatalf("peer-link kind isolation count=%d err=%v", count, err)
	}
	for _, table := range []string{"_agent_peer_instances", "_agent_delegations", "_agent_delegation_agreements", "_agent_delegation_assignments", "_agent_delegation_deliveries", "_agent_delegation_disagreements", "_agent_delegation_participants", "_agent_peer_use_grants"} {
		if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("retired peer table %s count=%d err=%v", table, count, err)
		}
	}
}

func TestAgentStateStorePersistsAndComparesRevision(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewAgentStateStore(store)
	value := agentmodel.AgentStateRecord{Kind: "session", Key: "one", TenantID: "tenant-a", UserID: "user-a", RoleKey: "operator", Payload: []byte(`{"status":"open"}`), UpdatedAt: 1}
	if err := repository.Put(t.Context(), value.TenantID, value); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := repository.Get(t.Context(), value.TenantID, value.Kind, value.Key)
	if err != nil || !found || loaded.UpdatedAt != 1 {
		t.Fatalf("loaded=%+v found=%v err=%v", loaded, found, err)
	}
	value.UpdatedAt = 2
	if updated, err := repository.CompareAndSwap(t.Context(), value.TenantID, value, 0); err != nil || updated {
		t.Fatalf("stale CAS updated=%v err=%v", updated, err)
	}
	if updated, err := repository.CompareAndSwap(t.Context(), value.TenantID, value, 1); err != nil || !updated {
		t.Fatalf("CAS updated=%v err=%v", updated, err)
	}
}

func TestAgentTaskStoreOwnsIdempotencyClaimFenceAndWorkerScope(t *testing.T) {
	store, database := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{ID: "run-a", TenantID: "tenant-a", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "idem-a", MaxAttempts: 3, CreatedAt: now, UpdatedAt: now}
	created, replay, err := createAgentTestTaskRun(t, repository, run)
	if err != nil || replay || created.ID != run.ID {
		t.Fatalf("created=%+v replay=%v err=%v", created, replay, err)
	}
	created, replay, err = createAgentTestTaskRun(t, repository, run)
	if err != nil || !replay || created.ID != run.ID {
		t.Fatalf("replay=%+v replay=%v err=%v", created, replay, err)
	}
	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "test worker"}
	claim, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "worker-a", now, time.Minute)
	if err != nil || !found || claim.Lease.FencingToken != 2 {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	if _, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "worker-b", now, time.Minute); err != nil || found {
		t.Fatalf("second found=%v err=%v", found, err)
	}
	var scopes int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _worker_scopes WHERE owner=? AND scope_key=?`, agentTaskWorkerQueueKind, run.TenantID).Scan(&scopes); err != nil || scopes != 1 {
		t.Fatalf("scopes=%d err=%v", scopes, err)
	}
}

func TestAgentTaskStoreSerializesConcurrentClaimsAndTerminalTransitions(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	now := time.Date(2026, 8, 30, 13, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{ID: "run-concurrent", TenantID: "tenant-a", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "idem-concurrent", MaxAttempts: 3, CreatedAt: now, UpdatedAt: now, Revision: 1}
	if _, replay, err := createAgentTestTaskRun(t, repository, run); err != nil || replay {
		t.Fatalf("create replay=%v err=%v", replay, err)
	}

	const contenders = 12
	claims := make(chan agentpersistence.AgentTaskClaim, contenders)
	errors := make(chan error, contenders)
	var wait sync.WaitGroup
	for index := 0; index < contenders; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			claim, found, err := repository.ClaimAgentTaskRun(context.Background(), run.TenantID, run.ID, "worker-"+strconv.Itoa(index), now, time.Minute)
			if err != nil {
				errors <- err
				return
			}
			if found {
				claims <- claim
			}
		}(index)
	}
	wait.Wait()
	close(claims)
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	claimed := make([]agentpersistence.AgentTaskClaim, 0, contenders)
	for claim := range claims {
		claimed = append(claimed, claim)
	}
	if len(claimed) != 1 || claimed[0].Run.Attempt != 1 || claimed[0].Lease.FencingToken != 2 {
		t.Fatalf("claims=%+v", claimed)
	}

	claim := claimed[0]
	transitionErrors := make(chan error, contenders)
	for index := 0; index < contenders; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			candidate := claim.Run
			candidate.Status = agentmodel.AgentTaskRunSucceeded
			candidate.Outcome = "success"
			candidate.UpdatedAt = now.Add(time.Duration(index+1) * time.Millisecond)
			completedAt := candidate.UpdatedAt
			candidate.CompletedAt = &completedAt
			transitionErrors <- repository.SaveRunning(context.Background(), candidate, claim.Lease.Owner, claim.Lease.FencingToken)
		}(index)
	}
	wait.Wait()
	close(transitionErrors)
	succeeded, rejected := 0, 0
	for err := range transitionErrors {
		if err == nil {
			succeeded++
		} else {
			rejected++
		}
	}
	if succeeded != 1 || rejected != contenders-1 {
		t.Fatalf("terminal transitions succeeded=%d rejected=%d", succeeded, rejected)
	}
	stored, found, err := repository.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found || stored.Status != agentmodel.AgentTaskRunSucceeded || stored.Outcome != "success" {
		t.Fatalf("stored=%+v found=%v err=%v", stored, found, err)
	}
}

type busyOnFirstTaskCommit struct {
	*sql.DB
	transactions int
	isolations   []sql.IsolationLevel
}

func (db *busyOnFirstTaskCommit) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	db.transactions++
	if options == nil {
		db.isolations = append(db.isolations, sql.LevelDefault)
	} else {
		db.isolations = append(db.isolations, options.Isolation)
	}
	if db.transactions == 1 {
		return nil, errors.New("database is locked")
	}
	return db.DB.BeginTx(ctx, options)
}

func TestAgentTaskStoreRetriesTransientResultCommitWithTheSameFence(t *testing.T) {
	store, database := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	now := time.Now().UTC()
	run := agentmodel.AgentTaskRun{ID: "commit-once", TenantID: "tenant-a", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "commit-once", MaxAttempts: 2, CreatedAt: now, UpdatedAt: now}
	if _, _, err := createAgentTestTaskRun(t, repository, run); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.ClaimAgentTaskRun(t.Context(), run.TenantID, run.ID, "worker", now, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	result := claim.Run
	completedAt := now.Add(time.Second)
	result.Status = agentmodel.AgentTaskRunSucceeded
	result.Outcome = "success"
	result.Output = map[string]any{"summary": "already generated"}
	result.UpdatedAt, result.CompletedAt = completedAt, &completedAt

	busy := &busyOnFirstTaskCommit{DB: database}
	repository.db = busy
	if err := repository.SaveRunning(t.Context(), result, claim.Lease.Owner, claim.Lease.FencingToken); err != nil {
		t.Fatalf("save completed result after contention: %v", err)
	}
	if busy.transactions != 2 {
		t.Fatalf("expected two transactions, got %d", busy.transactions)
	}
	if len(busy.isolations) != 2 || busy.isolations[0] != sql.LevelReadCommitted || busy.isolations[1] != sql.LevelReadCommitted {
		t.Fatalf("Task transition isolation=%v want two READ COMMITTED attempts", busy.isolations)
	}
	saved, found, err := repository.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found || saved.Status != agentmodel.AgentTaskRunSucceeded || saved.Attempt != 1 || saved.Output["summary"] != "already generated" {
		t.Fatalf("saved status=%s attempt=%d found=%v err=%v", saved.Status, saved.Attempt, found, err)
	}
}

func TestAgentInteractiveHandoffWithoutFrozenEnvelopeIsRejected(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	interactive := agentmodel.AgentInteractiveRun{ID: "interactive-a", SessionID: "session-a", TenantID: "tenant-a", UserID: "user-a", RoleKey: "operator", AgentKey: "assistant", EntrypointKey: "chat", ContextRevision: "ctx-1", Status: agentmodel.AgentInteractiveRunRunning, IdempotencyKey: "interactive-idem", CreatedAt: now, UpdatedAt: now, Context: agentsdk.GlobalContext{ContextRevision: "ctx-1", EntrypointKey: "chat", AgentKey: "assistant"}}
	if _, _, err := createAgentTestInteractiveRun(t, repository, interactive); err != nil {
		t.Fatal(err)
	}
	interactive.ExternalRunID = "provider-run-a"
	interactive.Model = "model-a"
	interactive.Usage = map[string]any{"human_interventions": 0, "model_calls": 1}
	task := agentmodel.AgentTaskRun{ID: "task-a", TenantID: interactive.TenantID, InteractiveRunID: interactive.ID, TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "task-idem", MaxAttempts: 2, CreatedAt: now, UpdatedAt: now}
	if _, _, err := repository.CommitInteractiveTaskHandoff(t.Context(), interactive, 0, task); err == nil {
		t.Fatal("legacy Interactive handoff without a frozen envelope unexpectedly succeeded")
	}
	if _, found, err := repository.Get(t.Context(), task.TenantID, task.ID); err != nil || found {
		t.Fatalf("rejected handoff task found=%v err=%v", found, err)
	}
	persisted, found, err := repository.GetInteractiveRun(t.Context(), interactive.TenantID, interactive.ID)
	if err != nil || !found || persisted.Status != agentmodel.AgentInteractiveRunRunning || persisted.TaskRunID != "" {
		t.Fatalf("persisted rejected handoff=%+v found=%v err=%v", persisted, found, err)
	}
}

func TestUnifiedAgentRunTableIsolatesTaskInteractiveAndConversationKinds(t *testing.T) {
	store, database := openAgentStore(t)
	runs := NewAgentTaskRunStore(store)
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	const tenantID = "tenant-shared"
	const sharedRunID = "run-shared"
	const sharedIdempotencyKey = "idempotency-shared"

	task := agentmodel.AgentTaskRun{ID: sharedRunID, TenantID: tenantID, TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: sharedIdempotencyKey, MaxAttempts: 2, CreatedAt: now, UpdatedAt: now}
	if _, replay, err := createAgentTestTaskRun(t, runs, task); err != nil || replay {
		t.Fatalf("create task replay=%v err=%v", replay, err)
	}
	interactive := agentmodel.AgentInteractiveRun{ID: sharedRunID, SessionID: "session-shared", TenantID: tenantID, UserID: "user-shared", RoleKey: "operator", AgentKey: "assistant", EntrypointKey: "chat", ContextRevision: "ctx-1", Status: agentmodel.AgentInteractiveRunRunning, IdempotencyKey: sharedIdempotencyKey, CreatedAt: now, UpdatedAt: now, Context: agentsdk.GlobalContext{ContextRevision: "ctx-1", EntrypointKey: "chat", AgentKey: "assistant"}}
	if _, replay, err := createAgentTestInteractiveRun(t, runs, interactive); err != nil || replay {
		t.Fatalf("create interactive replay=%v err=%v", replay, err)
	}

	conversations := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	authority.TenantID = tenantID
	conversation, err := conversations.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "unified-run-table", Title: "Unified runs"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conversations.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: sharedIdempotencyKey, Message: "verify run isolation"}, authority); err != nil {
		t.Fatal(err)
	}

	if loaded, found, err := runs.Get(t.Context(), tenantID, sharedRunID); err != nil || !found || loaded.TaskKey != task.TaskKey {
		t.Fatalf("task loaded=%+v found=%v err=%v", loaded, found, err)
	}
	if loaded, found, err := runs.GetInteractiveRun(t.Context(), tenantID, sharedRunID); err != nil || !found || loaded.SessionID != interactive.SessionID {
		t.Fatalf("interactive loaded=%+v found=%v err=%v", loaded, found, err)
	}

	rows, err := database.QueryContext(t.Context(), `SELECT run_kind, COUNT(*) FROM _agent_runs GROUP BY run_kind`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var kind string
		var count int
		if err = rows.Scan(&kind, &count); err != nil {
			t.Fatal(err)
		}
		counts[kind] = count
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{agentRunKindTask, agentRunKindInteractive, agentRunKindConversation} {
		if counts[kind] != 1 {
			t.Fatalf("run kind %s count=%d all=%v", kind, counts[kind], counts)
		}
	}
	for _, retired := range []string{"_agent_task_runs", "_agent_interactive_runs", "_agent_conversation_runs"} {
		var count int
		if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, retired).Scan(&count); err != nil || count != 0 {
			t.Fatalf("retired table %s count=%d err=%v", retired, count, err)
		}
	}
}

func TestAgentDefinitionStoreOwnsSyncRestoreAndDisable(t *testing.T) {
	store, database := openAgentStore(t)
	repository := NewDefinitionStore(store)
	first := agentpersistence.DefinitionSnapshot{
		SchemaVersion: "1", SchemaHash: "hash-1", SourceKind: "manifest", SourceID: "crm",
		Skills: []agentsdk.SkillSchema{{Key: "lookup", Name: "Lookup"}},
		Agents: []agentsdk.AgentSchema{{Key: "assistant", Name: "Assistant"}},
		Tasks: []agentsdk.AgentTaskDefinition{{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", Name: "Review", AgentKey: "assistant", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		}},
		Entrypoints: []agentsdk.AgentEntrypointAssignment{{Key: "default"}},
		Principals:  []agentsdk.AgentServicePrincipalBinding{{Key: "worker"}},
	}
	if err := repository.SyncDefinitions(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	loaded, err := repository.DefinitionSnapshot(t.Context())
	if err != nil || len(loaded.Skills) != 1 || len(loaded.Agents) != 1 || len(loaded.Tasks) != 1 || len(loaded.Entrypoints) != 1 || len(loaded.Principals) != 1 {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
	second := first
	second.SchemaHash = "hash-2"
	second.Skills = nil
	if err := repository.SyncDefinitions(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	loaded, err = repository.DefinitionSnapshot(t.Context())
	if err != nil || len(loaded.Skills) != 0 || len(loaded.Agents) != 1 || len(loaded.Tasks) != 1 || len(loaded.Entrypoints) != 1 || len(loaded.Principals) != 1 {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
	var rows int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _definitions WHERE owner = 'agent' AND kind = 'skill'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("removed shared skill rows=%d err=%v", rows, err)
	}
	for _, table := range []string{"_agent_skill_definitions", "_agent_definitions", "_agent_task_definitions", "_agent_entrypoint_definitions", "_agent_service_principal_definitions"} {
		if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("private Agent Definition table %s rows=%d err=%v", table, rows, err)
		}
	}
}

func TestAgentLifecycleStoreOwnsEligibilityReferencesAndDeleteFence(t *testing.T) {
	store, _ := openAgentStore(t)
	states := NewAgentStateStore(store)
	lifecycle := NewLifecycleStore(store)
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour).UnixNano()
	values := []agentmodel.AgentStateRecord{
		{Kind: "session", Key: "archived", TenantID: "tenant-a", Payload: []byte(`{"archived":true}`), UpdatedAt: old},
		{Kind: "session", Key: "active", TenantID: "tenant-a", Payload: []byte(`{"archived":false}`), UpdatedAt: old},
		{Kind: "proposal", Key: "decided", TenantID: "tenant-a", Payload: []byte(`{"status":"approved"}`), UpdatedAt: old},
	}
	if err := states.PutBatch(t.Context(), "tenant-a", values); err != nil {
		t.Fatal(err)
	}
	candidates, err := lifecycle.ListLifecycleCandidates(t.Context(), "tenant-a", agentpersistence.LifecycleQuery{PolicyKey: "agent.dialog.v1", Now: now, Retention: time.Hour})
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates=%#v err=%v", candidates, err)
	}
	query := candidates[0]
	query.State.UpdatedAt++
	if deleted, err := lifecycle.DeleteLifecycleCandidates(t.Context(), "tenant-a", lifecycleDeleteCandidates(query)); err != nil || deleted != 0 {
		t.Fatalf("stale deleted=%d err=%v", deleted, err)
	}
}
