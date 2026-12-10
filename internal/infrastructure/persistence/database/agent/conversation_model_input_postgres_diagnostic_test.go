//go:build diagnostic

package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

// This diagnostic deliberately exercises only Conversation admission, claim
// and ModelInput persistence. It excludes Runtime workers, Providers, Tasks and
// heartbeats so a reproduced 40001 belongs to the Conversation transaction
// boundary itself rather than to the mixed-load harness.
func TestDiagnosticPostgreSQLConcurrentModelInputsRemainIndependent(t *testing.T) {
	verifyPostgreSQLConcurrentModelInputs(t, false)
}

func TestDiagnosticPostgreSQLConcurrentModelInputsAcrossUsersRemainIndependent(t *testing.T) {
	verifyPostgreSQLConcurrentModelInputs(t, true)
}

func TestDiagnosticPostgreSQLConcurrentInputAdmissionsRemainIndependent(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)

	const (
		concurrency = 6
		maxRounds   = 12
	)
	for round := 0; round < maxRounds; round++ {
		claims := diagnosticModelInputClaims(t, repository, round, concurrency, false)
		for index, err := range runDiagnosticModelInputs(t, repository, claims) {
			if err != nil {
				t.Fatalf("round=%d Run=%d prepare ModelInput: %v", round, index, err)
			}
		}
		fixture.postgresql.ResetStatementCount()
		errorsByRun := runDiagnosticInputAdmissions(t, repository, claims)
		trace := fixture.postgresql.QueryTraceSnapshot()
		for index, err := range errorsByRun {
			if err != nil {
				t.Fatalf("round=%d Run=%d AdmitConversationInput failed: %v", round, index, err)
			}
		}
		if trace.Errors != 0 || trace.TransientErrors != 0 {
			t.Fatalf("round=%d PostgreSQL errors=%d transient=%d errors=%v transient_errors=%v", round, trace.Errors, trace.TransientErrors, trace.ErrorSamples, trace.TransientErrorSamples)
		}
	}
}

func TestDiagnosticPostgreSQLMissingModelInputsSharePredicateLockPage(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	claims := diagnosticModelInputClaims(t, repository, 0, 6, true)

	held := make([]diagnosticHeldTransaction, 0, len(claims))
	t.Cleanup(func() {
		for _, item := range held {
			_ = item.tx.Rollback()
		}
	})
	for _, claim := range claims {
		tx, err := fixture.store.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			t.Fatal(err)
		}
		var pid int
		if err = tx.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err = repository.claimed(t.Context(), tx, claim); err != nil {
			t.Fatal(err)
		}
		statement, args, buildErr := query.NewSelectBuilder(repository.store.Renderer(), conversationStepInputTable).
			Columns("input_revision").
			Where(executionScope(claim, -1)).
			Build()
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		var revision int64
		if err = tx.QueryRowContext(t.Context(), statement, args...).Scan(&revision); err != sql.ErrNoRows {
			t.Fatalf("missing ModelInput lookup err=%v revision=%d", err, revision)
		}
		held = append(held, diagnosticHeldTransaction{tx: tx, pid: pid})
	}

	locks := diagnosticPredicateLocks(t, fixture.postgresql.Database(), fixture.postgresql.Schema(), held)
	t.Logf("Serializable predicate locks after independent missing ModelInput lookups: %v", locks)
	sharedInputRelation := false
	sharedRunPage := false
	for _, lock := range locks {
		if lock.LockType == "relation" && strings.Contains(lock.Relation, "_agent_step_inputs_owner_key_conversation_id_run_id_step_no_key") && lock.Count == len(claims) {
			sharedInputRelation = true
		}
		if lock.LockType == "page" && lock.Relation == "idx_agent_run_memory_candidates_v37" && lock.Count == len(claims) {
			sharedRunPage = true
		}
	}
	if !sharedInputRelation || !sharedRunPage {
		t.Fatalf("independent ModelInput transactions did not share the expected step-input relation and Run-index page predicate locks: %v", locks)
	}
}

type diagnosticPredicateLock struct {
	LockType string
	Mode     string
	Relation string
	Page     int64
	Count    int
}

type diagnosticHeldTransaction struct {
	tx  *sql.Tx
	pid int
}

func diagnosticPredicateLocks(t *testing.T, database *sql.DB, schema string, held []diagnosticHeldTransaction) []diagnosticPredicateLock {
	t.Helper()
	pids := make([]string, len(held))
	for index, item := range held {
		pids[index] = fmt.Sprintf("%d", item.pid)
	}
	statement := `SELECT l.locktype,l.mode,c.relname,COALESCE(l.page,-1),COUNT(*)
		FROM pg_locks l
		JOIN pg_class c ON c.oid=l.relation
		JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE l.pid IN (` + strings.Join(pids, ",") + `) AND l.mode='SIReadLock' AND n.nspname=$1
		GROUP BY l.locktype,l.mode,c.relname,l.page
		ORDER BY c.relname,l.locktype,l.page`
	rows, err := database.QueryContext(context.Background(), statement, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	locks := []diagnosticPredicateLock{}
	for rows.Next() {
		var lock diagnosticPredicateLock
		if err = rows.Scan(&lock.LockType, &lock.Mode, &lock.Relation, &lock.Page, &lock.Count); err != nil {
			t.Fatal(err)
		}
		locks = append(locks, lock)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return locks
}

func verifyPostgreSQLConcurrentModelInputs(t *testing.T, distinctUsers bool) {
	t.Helper()
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)

	const (
		concurrency = 6
		maxRounds   = 12
	)
	var statements int64
	for round := 0; round < maxRounds; round++ {
		claims := diagnosticModelInputClaims(t, repository, round, concurrency, distinctUsers)
		if round == 0 {
			logDiagnosticModelInputPlans(t, fixture.postgresql.Database(), repository, claims[0])
		}
		fixture.postgresql.ResetStatementCount()

		errorsByRun := runDiagnosticModelInputs(t, repository, claims)
		trace := fixture.postgresql.QueryTraceSnapshot()
		for index, err := range errorsByRun {
			if err != nil {
				t.Fatalf("distinct_users=%t round=%d Run=%d ModelInput failed: %v", distinctUsers, round, index, err)
			}
		}
		if trace.Errors != 0 || trace.TransientErrors != 0 {
			t.Fatalf("distinct_users=%t round=%d PostgreSQL errors=%d transient=%d errors=%v transient_errors=%v", distinctUsers, round, trace.Errors, trace.TransientErrors, trace.ErrorSamples, trace.TransientErrorSamples)
		}
		statements += trace.Statements
	}
	t.Logf("independent ModelInput transactions passed: distinct_users=%t rounds=%d concurrency=%d statements=%d", distinctUsers, maxRounds, concurrency, statements)
}

func diagnosticModelInputClaims(t *testing.T, repository *ConversationStore, round, count int, distinctUsers bool) []agentpersistence.ConversationClaim {
	t.Helper()
	runIDs := make(map[string]struct{}, count)
	for index := 0; index < count; index++ {
		authority := conversationTestAuthority()
		if distinctUsers {
			authority.UserID = fmt.Sprintf("model-input-diagnostic-user-%02d", index)
		}
		key := fmt.Sprintf("model-input-diagnostic-%02d-%02d", round, index)
		conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: key}, authority)
		if err != nil {
			t.Fatalf("create diagnostic Conversation %s: %v", key, err)
		}
		run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: key, Message: key}, authority)
		if err != nil {
			t.Fatalf("enqueue diagnostic Conversation %s: %v", key, err)
		}
		runIDs[run.ID] = struct{}{}
	}

	claims := make([]agentpersistence.ConversationClaim, 0, count)
	for index := 0; index < count; index++ {
		claim, found, err := repository.Claim(t.Context(), conversationTestAuthority().RuntimeID, fmt.Sprintf("model-input-diagnostic-worker-%02d-%02d", round, index), time.Minute)
		if err != nil || !found {
			t.Fatalf("claim diagnostic Conversation %d/%d: found=%t err=%v", index+1, count, found, err)
		}
		if _, expected := runIDs[claim.Run.ID]; !expected {
			t.Fatalf("claimed unexpected diagnostic Run %q", claim.Run.ID)
		}
		delete(runIDs, claim.Run.ID)
		claims = append(claims, claim)
	}
	if len(runIDs) != 0 {
		t.Fatalf("diagnostic claims omitted %d Runs", len(runIDs))
	}
	return claims
}

func logDiagnosticModelInputPlans(t *testing.T, database *sql.DB, repository *ConversationStore, claim agentpersistence.ConversationClaim) {
	t.Helper()
	runStatement, runArgs, err := query.NewSelectBuilder(repository.store.Renderer(), agentRunTable).
		Columns("run_id").
		Where(query.And(conversationRunScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID))).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	inputStatement, inputArgs, err := query.NewSelectBuilder(repository.store.Renderer(), conversationStepInputTable).
		Columns("input_revision").
		Where(executionScope(claim, -1)).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("claimed Run lookup plan:\n%s", diagnosticExplainPlan(t, database, runStatement, runArgs...))
	t.Logf("missing ModelInput lookup plan:\n%s", diagnosticExplainPlan(t, database, inputStatement, inputArgs...))
}

func diagnosticExplainPlan(t *testing.T, database *sql.DB, statement string, args ...any) string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	lines := []string{}
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func runDiagnosticModelInputs(t *testing.T, repository *ConversationStore, claims []agentpersistence.ConversationClaim) []error {
	t.Helper()
	start := make(chan struct{})
	errorsByRun := make([]error, len(claims))
	var ready sync.WaitGroup
	var finished sync.WaitGroup
	ready.Add(len(claims))
	finished.Add(len(claims))
	for index := range claims {
		index := index
		go func() {
			defer finished.Done()
			ready.Done()
			<-start
			input := agentsdk.ConversationModelRequest{
				Purpose:  "reply",
				Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: claims[index].Run.ID}},
			}
			_, found, err := repository.ModelInput(t.Context(), claims[index], &input)
			if err == nil && !found {
				err = fmt.Errorf("ModelInput returned found=false")
			}
			errorsByRun[index] = err
		}()
	}
	ready.Wait()
	close(start)
	finished.Wait()
	return errorsByRun
}

func runDiagnosticInputAdmissions(t *testing.T, repository *ConversationStore, claims []agentpersistence.ConversationClaim) []error {
	t.Helper()
	start := make(chan struct{})
	errorsByRun := make([]error, len(claims))
	var ready sync.WaitGroup
	var finished sync.WaitGroup
	ready.Add(len(claims))
	finished.Add(len(claims))
	for index := range claims {
		index := index
		go func() {
			defer finished.Done()
			ready.Done()
			<-start
			_, errorsByRun[index] = repository.AdmitConversationInput(t.Context(), claims[index], -1, conversationContextInputRevision, strings.Repeat("a", 64))
		}()
	}
	ready.Wait()
	close(start)
	finished.Wait()
	return errorsByRun
}
