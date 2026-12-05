package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type countingHarnessSupervisionQueryer struct {
	tx         *sql.Tx
	rowCalls   int
	queryCalls int
	execCalls  int
}

type conflictingHarnessSupervisionQueryer struct {
	*countingHarnessSupervisionQueryer
	parentScope string
	parentRun   string
}

func (queryer *countingHarnessSupervisionQueryer) QueryRowContext(ctx context.Context, statement string, args ...any) *sql.Row {
	queryer.rowCalls++
	return queryer.tx.QueryRowContext(ctx, statement, args...)
}

func (queryer *countingHarnessSupervisionQueryer) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	queryer.queryCalls++
	return queryer.tx.QueryContext(ctx, statement, args...)
}

func (queryer *countingHarnessSupervisionQueryer) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	queryer.execCalls++
	return queryer.tx.ExecContext(ctx, statement, args...)
}

func (queryer *conflictingHarnessSupervisionQueryer) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	queryer.execCalls++
	if _, err := queryer.tx.ExecContext(ctx, `UPDATE _agent_runs SET harness_child_admission_revision=harness_child_admission_revision+1 WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, queryer.parentScope, queryer.parentRun); err != nil {
		return nil, fmt.Errorf("inject concurrent child admission: %w", err)
	}
	return queryer.tx.ExecContext(ctx, statement, args...)
}

func TestHarnessChildAdmissionUsesFixedSetQueriesForOneTenAndHundredSiblings(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("siblings_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			const tenant = "tenant-supervision"
			const parentScope = "parent-scope"
			const parentRun = "parent-run"
			now := time.Now().UTC().UnixMilli()
			parentStatement, parentArgs, buildErr := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
				"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "kernel_status", "harness_lineage_depth", "harness_child_admission_revision", "harness_admitted_child_count", "harness_delegated_cost_reserved", "payload_json", "created_at", "updated_at",
			).Values(agentRunKindConversation, parentScope, tenant, parentRun, "parent-command", "running", string(harness.RunStateRunning), int64(2), int64(size), int64(size), int64(size), []byte(`{}`), now, now).Build()
			if buildErr != nil {
				t.Fatal(buildErr)
			}
			if _, err := database.ExecContext(t.Context(), parentStatement, parentArgs...); err != nil {
				t.Fatal(err)
			}
			var parentRowID int64
			if err := database.QueryRowContext(t.Context(), `SELECT id FROM `+store.Renderer().Table(agentRunTable)+` WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3`, agentRunKindConversation, parentScope, parentRun).Scan(&parentRowID); err != nil {
				t.Fatal(err)
			}
			builder := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
				"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "kernel_status",
				"harness_relation_kind",
				"harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "harness_parent_effect_id", "harness_parent_row_id",
				"harness_join_policy", "harness_max_depth", "harness_max_fan_out", "harness_max_parallel_children", "harness_max_delegated_cost_units", "harness_delegated_cost_units", "harness_lineage_depth",
				"payload_json", "created_at", "updated_at",
			)
			for index := 0; index < size; index++ {
				builder.Values(
					agentRunKindConversation, fmt.Sprintf("child-scope-%d", index), tenant, fmt.Sprintf("child-%d", index), fmt.Sprintf("child-command-%d", index), "completed", string(harness.RunStateCompleted),
					string(harness.RunRelationSupervised),
					agentRunKindConversation, parentScope, parentRun, fmt.Sprintf("effect-%d", index), parentRowID, string(harness.JoinPolicyCollectAll), int64(8), int64(128), int64(128), int64(128), int64(1), int64(3),
					`{}`, now+int64(index+1), now+int64(index+1),
				)
			}
			statement, args, err := builder.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			tx, err := database.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackSupervisionTestTx(t, tx)
			queryer := &countingHarnessSupervisionQueryer{tx: tx}
			record := harnessAdmissionRecord{
				relationKind:    string(harness.RunRelationSupervised),
				parentNamespace: agentRunKindConversation, parentScopeKey: parentScope, parentRunID: parentRun, parentEffectID: "new-effect",
				joinPolicy: string(harness.JoinPolicyCollectAll), maxDepth: 8, maxFanOut: 128, maxParallelChildren: 128, maxDelegatedCost: 128, delegatedCost: 1, lineageDepth: 1,
			}
			fixture.postgresql.ResetStatementCount()
			if err = store.prepareHarnessChildAdmission(t.Context(), queryer, agentRunKindConversation, "new-child-scope", tenant, "new-child", &record); err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); queryer.rowCalls != 1 || queryer.queryCalls != 1 || queryer.execCalls != 1 || record.lineageDepth != 3 || statements != 3 {
				t.Fatalf("siblings=%d row_queries=%d set_queries=%d cas_updates=%d PostgreSQL statements=%d depth=%d", size, queryer.rowCalls, queryer.queryCalls, queryer.execCalls, statements, record.lineageDepth)
			}
		})
	}
}

func TestHarnessChildAdmissionRejectsEffectReplayAndParallelOverflow(t *testing.T) {
	store, database := openAgentStore(t)
	const tenant = "tenant-supervision-reject"
	const parentScope = "parent-scope"
	now := time.Now().UTC().UnixMilli()
	if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_runs(run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,harness_lineage_depth,harness_child_admission_revision,harness_admitted_child_count,harness_delegated_cost_reserved,payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, agentRunKindConversation, parentScope, tenant, "parent", "parent-command", "running", string(harness.RunStateRunning), int64(0), int64(1), int64(1), int64(10), `{}`, now, now); err != nil {
		t.Fatal(err)
	}
	var parentRowID int64
	if err := database.QueryRowContext(t.Context(), `SELECT id FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, parentScope, "parent").Scan(&parentRowID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_runs(run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,harness_relation_kind,harness_parent_namespace,harness_parent_scope_key,harness_parent_run_id,harness_parent_effect_id,harness_parent_row_id,harness_join_policy,harness_max_depth,harness_max_fan_out,harness_max_parallel_children,harness_max_delegated_cost_units,harness_delegated_cost_units,harness_lineage_depth,payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, agentRunKindConversation, "child-scope", tenant, "child", "child-command", "running", string(harness.RunStateRunning), string(harness.RunRelationSupervised), agentRunKindConversation, parentScope, "parent", "effect-existing", parentRowID, string(harness.JoinPolicyFailFast), int64(4), int64(4), int64(1), int64(40), int64(10), int64(1), `{}`, now+1, now+1); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		effect string
		code   string
	}{
		{name: "effect replay", effect: "effect-existing", code: "agent.run.parent_effect_replayed"},
		{name: "parallel overflow", effect: "effect-new", code: "agent.run.delegation_parallel_limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := database.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackSupervisionTestTx(t, tx)
			record := harnessAdmissionRecord{
				relationKind:    string(harness.RunRelationSupervised),
				parentNamespace: agentRunKindConversation, parentScopeKey: parentScope, parentRunID: "parent", parentEffectID: test.effect,
				joinPolicy: string(harness.JoinPolicyFailFast), maxDepth: 4, maxFanOut: 4, maxParallelChildren: 1, maxDelegatedCost: 40, delegatedCost: 10, lineageDepth: 1,
			}
			err = store.prepareHarnessChildAdmission(t.Context(), tx, agentRunKindConversation, "new-child-scope", tenant, "new-child", &record)
			if agentErrorCode(err) != test.code {
				t.Fatalf("error=%v code=%q", err, agentErrorCode(err))
			}
		})
	}
}

func TestHarnessChildAdmissionReservesDelegatedBudgetWithParentCAS(t *testing.T) {
	store, database := openAgentStore(t)
	const tenant = "tenant-supervision-budget"
	const parentScope = "parent-scope"
	const parentRun = "parent"
	now := time.Now().UTC().UnixMilli()
	if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_runs(run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		agentRunKindConversation, parentScope, tenant, parentRun, "parent-command", "running", string(harness.RunStateRunning), `{}`, now, now); err != nil {
		t.Fatal(err)
	}
	first := harnessAdmissionRecord{
		relationKind: string(harness.RunRelationSupervised), parentNamespace: agentRunKindConversation, parentScopeKey: parentScope, parentRunID: parentRun, parentEffectID: "effect-first",
		joinPolicy: string(harness.JoinPolicyCollectAll), maxDepth: 4, maxFanOut: 4, maxParallelChildren: 4, maxDelegatedCost: 10, delegatedCost: 6,
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.prepareHarnessChildAdmission(t.Context(), tx, agentRunKindConversation, "child-first-scope", tenant, "child-first", &first); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			t.Errorf("rollback first budget admission: %v", rollbackErr)
		}
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(t.Context(), `INSERT INTO _agent_runs(
		run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,
		harness_relation_kind,harness_parent_namespace,harness_parent_scope_key,harness_parent_run_id,harness_parent_effect_id,harness_parent_row_id,
		harness_join_policy,harness_max_depth,harness_max_fan_out,harness_max_parallel_children,harness_max_delegated_cost_units,harness_delegated_cost_units,harness_lineage_depth,
		payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		agentRunKindConversation, "child-first-scope", tenant, "child-first", "child-first-command", "completed", string(harness.RunStateCompleted),
		string(harness.RunRelationSupervised), agentRunKindConversation, parentScope, parentRun, "effect-first", first.parentRowID,
		string(harness.JoinPolicyCollectAll), int64(4), int64(4), int64(4), int64(10), int64(6), first.lineageDepth,
		`{}`, now+1, now+1); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			t.Errorf("rollback first child insert: %v", rollbackErr)
		}
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	second := harnessAdmissionRecord{
		relationKind: string(harness.RunRelationSupervised), parentNamespace: agentRunKindConversation, parentScopeKey: parentScope, parentRunID: parentRun, parentEffectID: "effect-second",
		joinPolicy: string(harness.JoinPolicyCollectAll), maxDepth: 4, maxFanOut: 4, maxParallelChildren: 4, maxDelegatedCost: 10, delegatedCost: 5,
	}
	tx, err = database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = store.prepareHarnessChildAdmission(t.Context(), tx, agentRunKindConversation, "child-second-scope", tenant, "child-second", &second)
	if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		t.Fatal(rollbackErr)
	}
	if agentErrorCode(err) != "agent.run.delegation_budget_exhausted" {
		t.Fatalf("second delegated budget admission error=%v code=%q", err, agentErrorCode(err))
	}
	var revision, admitted, reserved int64
	if err = database.QueryRowContext(t.Context(), `SELECT harness_child_admission_revision,harness_admitted_child_count,harness_delegated_cost_reserved FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, parentScope, parentRun).Scan(&revision, &admitted, &reserved); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || admitted != 1 || reserved != 6 {
		t.Fatalf("delegated budget counters revision=%d admitted=%d reserved=%d", revision, admitted, reserved)
	}
}

func TestHarnessChildAdmissionCASRejectsStaleConcurrentReservation(t *testing.T) {
	store, database := openAgentStore(t)
	const tenant = "tenant-supervision-cas"
	const parentScope = "parent-scope"
	const parentRun = "parent"
	now := time.Now().UTC().UnixMilli()
	if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_runs(run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,payload_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		agentRunKindConversation, parentScope, tenant, parentRun, "parent-command", "running", string(harness.RunStateRunning), `{}`, now, now); err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	queryer := &conflictingHarnessSupervisionQueryer{
		countingHarnessSupervisionQueryer: &countingHarnessSupervisionQueryer{tx: tx},
		parentScope:                       parentScope,
		parentRun:                         parentRun,
	}
	record := harnessAdmissionRecord{
		relationKind: string(harness.RunRelationSupervised), parentNamespace: agentRunKindConversation, parentScopeKey: parentScope, parentRunID: parentRun, parentEffectID: "effect",
		joinPolicy: string(harness.JoinPolicyCollectAll), maxDepth: 4, maxFanOut: 4, maxParallelChildren: 4, maxDelegatedCost: 10, delegatedCost: 5,
	}
	err = store.prepareHarnessChildAdmission(t.Context(), queryer, agentRunKindConversation, "child-scope", tenant, "child", &record)
	if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		t.Fatal(rollbackErr)
	}
	if agentErrorCode(err) != "agent.run.child_admission_conflict" || queryer.rowCalls != 1 || queryer.queryCalls != 1 || queryer.execCalls != 1 {
		t.Fatalf("stale CAS err=%v code=%q row=%d query=%d exec=%d", err, agentErrorCode(err), queryer.rowCalls, queryer.queryCalls, queryer.execCalls)
	}
}

func TestHarnessSourceRelationSkipsChildAdmissionControlQueries(t *testing.T) {
	store, _ := openAgentStore(t)
	queryer := &countingHarnessSupervisionQueryer{}
	record := harnessAdmissionRecord{
		relationKind:    string(harness.RunRelationSource),
		parentNamespace: agentRunKindConversation,
		parentScopeKey:  "source-scope",
		parentRunID:     "source-run",
		parentEffectID:  "source-effect",
	}
	if err := store.prepareHarnessChildAdmission(t.Context(), queryer, agentRunKindConversation, "child-scope", "tenant", "child-run", &record); err != nil {
		t.Fatal(err)
	}
	if queryer.rowCalls != 0 || queryer.queryCalls != 0 || queryer.execCalls != 0 {
		t.Fatalf("source relation performed supervision queries row=%d set=%d cas=%d", queryer.rowCalls, queryer.queryCalls, queryer.execCalls)
	}
}

func TestHarnessSupervisionRecoveryRejectsNonMonotonicWaitingEdge(t *testing.T) {
	store, database := openAgentStore(t)
	const tenant = "tenant-waiting-dag"
	const parentScope = "waiting-parent-scope"
	const parentRun = "waiting-parent"
	now := time.Now().UTC().UnixMilli()
	if _, err := database.ExecContext(t.Context(), `INSERT INTO _agent_runs(
		run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,
		harness_admitted_child_count,harness_delegated_cost_reserved,payload_json,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		agentRunKindConversation, parentScope, tenant, parentRun, "waiting-parent-command", "running", string(harness.RunStateWaiting), int64(1), int64(1), `{}`, now, now,
	); err != nil {
		t.Fatal(err)
	}
	var parentRowID int64
	if err := database.QueryRowContext(t.Context(), `SELECT id FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, parentScope, parentRun).Scan(&parentRowID); err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 4, 4, 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `INSERT INTO _agent_runs(
		run_kind,scope_key,tenant_id,run_id,idempotency_key,status,kernel_status,
		harness_relation_kind,harness_parent_namespace,harness_parent_scope_key,harness_parent_run_id,harness_parent_effect_id,harness_parent_row_id,
		harness_join_policy,harness_max_depth,harness_max_fan_out,harness_max_parallel_children,harness_max_delegated_cost_units,harness_delegated_cost_units,harness_lineage_depth,
		payload_json,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		agentRunKindConversation, "waiting-child-scope", tenant, "waiting-child", "waiting-child-command", "running", string(harness.RunStateRunning),
		string(harness.RunRelationSupervised), agentRunKindConversation, parentScope, parentRun, "waiting-effect", parentRowID,
		string(policy.JoinPolicy()), int64(policy.MaxDepth()), int64(policy.MaxFanOut()), int64(policy.MaxParallelChildren()), policy.MaxDelegatedCostUnits(), int64(1), int64(1),
		`{}`, now+1, now+1,
	); err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackSupervisionTestTx(t, tx)
	parent := harnessParentJoinIdentity{
		rowID: parentRowID, namespace: agentRunKindConversation, scopeKey: parentScope, runID: parentRun, policy: policy,
		admittedChildCount: 1, delegatedCostReserved: 1,
	}
	progress, children, err := (&HarnessCommitStore{store: store}).loadHarnessChildJoinProgress(t.Context(), tx, parent)
	if err != nil || progress.Expected != 1 || len(children) != 1 {
		t.Fatalf("valid waiting DAG progress=%+v children=%d err=%v", progress, len(children), err)
	}
	var childRowID int64
	if err = tx.QueryRowContext(t.Context(), `SELECT id FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, "waiting-child-scope", "waiting-child").Scan(&childRowID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(t.Context(), `UPDATE _agent_runs SET harness_parent_row_id=? WHERE id=?`, childRowID, childRowID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = (&HarnessCommitStore{store: store}).loadHarnessChildJoinProgress(t.Context(), tx, parent); !errors.Is(err, harness.ErrCommitInvalid) {
		t.Fatalf("non-monotonic waiting edge was accepted: %v", err)
	}
}

func agentErrorCode(err error) string {
	if err == nil {
		return ""
	}
	type coded interface{ ErrorCode() string }
	var value coded
	if errors.As(err, &value) {
		return value.ErrorCode()
	}
	return ""
}

func rollbackSupervisionTestTx(t *testing.T, tx *sql.Tx) func() {
	t.Helper()
	return func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback supervision test transaction: %v", err)
		}
	}
}
