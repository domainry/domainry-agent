package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	agentRunWideTableEvidenceEnvironment = "DOMAINRY_AGENT_RUN_WIDE_TABLE_EVIDENCE"
	agentRunWideTableRowsPerKind         = 4000
	// updateRunStateBatch owns this projection. Keep the measurement explicit:
	// SQL target columns and values that actually changed are different facts.
	harnessDecisionUpdateTargetColumns = 35
)

type agentRunWideTableEvidence struct {
	SchemaVersion        int                             `json:"schema_version"`
	Status               string                          `json:"status"`
	MeasuredAt           time.Time                       `json:"measured_at"`
	PostgreSQLVersion    string                          `json:"postgresql_version"`
	RowsPerKind          int                             `json:"rows_per_kind"`
	ColumnCount          int                             `json:"column_count"`
	IndexCount           int                             `json:"index_count"`
	HeapBytes            int64                           `json:"heap_bytes"`
	IndexBytes           int64                           `json:"index_bytes"`
	TotalBytes           int64                           `json:"total_bytes"`
	HeapBufferHitRatio   *float64                        `json:"heap_buffer_hit_ratio"`
	IndexBufferHitRatio  *float64                        `json:"index_buffer_hit_ratio"`
	Kinds                []agentRunKindStorageEvidence   `json:"kinds"`
	Indexes              []agentRunIndexEvidence         `json:"indexes"`
	Plans                []agentRunPlanEvidence          `json:"plans"`
	ReadyQueueIndexAB    agentRunReadyQueueIndexEvidence `json:"ready_queue_index_ab"`
	DecisionWrites       []agentRunDecisionWriteEvidence `json:"decision_writes"`
	ExistingSoakEvidence agentRunExistingSoakEvidence    `json:"existing_soak_evidence"`
	Recommendation       agentRunSplitRecommendation     `json:"recommendation"`
}

type agentRunKindStorageEvidence struct {
	RunKind              string  `json:"run_kind"`
	Rows                 int64   `json:"rows"`
	AverageRowBytes      float64 `json:"average_row_bytes"`
	P95RowBytes          int64   `json:"p95_row_bytes"`
	MaximumRowBytes      int64   `json:"maximum_row_bytes"`
	NullCellRatio        float64 `json:"null_cell_ratio"`
	DefaultLikeCellRatio float64 `json:"default_like_cell_ratio"`
}

type agentRunIndexEvidence struct {
	Name        string `json:"name"`
	Bytes       int64  `json:"bytes"`
	Scans       int64  `json:"scans"`
	TuplesRead  int64  `json:"tuples_read"`
	TuplesFetch int64  `json:"tuples_fetch"`
}

type agentRunPlanEvidence struct {
	Name                   string   `json:"name"`
	NodeTypes              []string `json:"node_types"`
	Indexes                []string `json:"indexes"`
	RootEstimatedRows      float64  `json:"root_estimated_rows"`
	RootActualRows         float64  `json:"root_actual_rows"`
	PlanningMilliseconds   float64  `json:"planning_milliseconds"`
	ExecutionMilliseconds  float64  `json:"execution_milliseconds"`
	SharedHitBlocks        int64    `json:"shared_hit_blocks"`
	SharedReadBlocks       int64    `json:"shared_read_blocks"`
	AgentRunSequentialScan bool     `json:"agent_run_sequential_scan"`
}

type agentRunDecisionWriteEvidence struct {
	BatchSize               int     `json:"batch_size"`
	SQLStatements           int64   `json:"sql_statements"`
	UpdateTargetColumns     int     `json:"update_target_columns"`
	ChangedValueColumns     int     `json:"changed_value_columns"`
	WALBytes                int64   `json:"wal_bytes"`
	WALBytesPerDecision     float64 `json:"wal_bytes_per_decision"`
	ElapsedMilliseconds     float64 `json:"elapsed_milliseconds"`
	MillisecondsPerDecision float64 `json:"milliseconds_per_decision"`
}

type agentRunReadyQueueIndexEvidence struct {
	Legacy               agentRunPlanEvidence `json:"legacy"`
	Optimized            agentRunPlanEvidence `json:"optimized"`
	SharedBlockReduction float64              `json:"shared_block_reduction_factor"`
	ExecutionSpeedup     float64              `json:"execution_speedup_factor"`
}

type agentRunExistingSoakEvidence struct {
	Path                        string  `json:"path"`
	QualifiedMinutes            int     `json:"qualified_minutes"`
	WALBytesPerTransition       float64 `json:"wal_bytes_per_transition"`
	SchemaBufferHitRatio        float64 `json:"schema_buffer_hit_ratio"`
	LockWaiterObservations      int64   `json:"lock_waiter_observations"`
	LongestLockWaitMilliseconds int64   `json:"longest_lock_wait_milliseconds"`
}

type agentRunSplitRecommendation struct {
	SplitNow bool     `json:"split_now"`
	Decision string   `json:"decision"`
	Reasons  []string `json:"reasons"`
}

type postgresAgentRunWideTableAnalyzer struct {
	fixture     *postgresHarnessFixture
	rowsPerKind int
}

type postgresExplainEnvelope struct {
	Plan          postgresExplainNode `json:"Plan"`
	PlanningTime  float64             `json:"Planning Time"`
	ExecutionTime float64             `json:"Execution Time"`
}

type postgresExplainNode struct {
	NodeType         string                `json:"Node Type"`
	RelationName     string                `json:"Relation Name"`
	IndexName        string                `json:"Index Name"`
	PlanRows         float64               `json:"Plan Rows"`
	ActualRows       float64               `json:"Actual Rows"`
	SharedHitBlocks  int64                 `json:"Shared Hit Blocks"`
	SharedReadBlocks int64                 `json:"Shared Read Blocks"`
	Plans            []postgresExplainNode `json:"Plans"`
}

func newPostgresAgentRunWideTableAnalyzer(fixture *postgresHarnessFixture, rowsPerKind int) (*postgresAgentRunWideTableAnalyzer, error) {
	if fixture == nil || fixture.store == nil || fixture.commits == nil || fixture.postgresql == nil || rowsPerKind < 1 {
		return nil, errors.New("PostgreSQL Agent Run wide-table analyzer is invalid")
	}
	return &postgresAgentRunWideTableAnalyzer{fixture: fixture, rowsPerKind: rowsPerKind}, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) Run(ctx context.Context) (agentRunWideTableEvidence, error) {
	if analyzer == nil || analyzer.fixture == nil || ctx == nil {
		return agentRunWideTableEvidence{}, errors.New("PostgreSQL Agent Run wide-table analysis is invalid")
	}
	if err := analyzer.seedRepresentativeRows(ctx); err != nil {
		return agentRunWideTableEvidence{}, err
	}
	if _, err := analyzer.fixture.store.Database().ExecContext(ctx, "ANALYZE "+analyzer.fixture.store.Renderer().Table(agentRunTable)); err != nil {
		return agentRunWideTableEvidence{}, fmt.Errorf("analyze representative Agent Run rows: %w", err)
	}
	evidence := agentRunWideTableEvidence{
		SchemaVersion: 1,
		Status:        "passed",
		MeasuredAt:    time.Now().UTC(),
		RowsPerKind:   analyzer.rowsPerKind,
		ExistingSoakEvidence: agentRunExistingSoakEvidence{
			Path:                        "docs/benchmarks/agent-harness-postgres-soak-qualified-2026-12-05.json",
			QualifiedMinutes:            30,
			WALBytesPerTransition:       6492.8364093959735,
			SchemaBufferHitRatio:        0.9975627979059941,
			LockWaiterObservations:      2928,
			LongestLockWaitMilliseconds: 4778,
		},
	}
	if err := analyzer.measureTable(ctx, &evidence); err != nil {
		return agentRunWideTableEvidence{}, err
	}
	readyQueueIndexAB, err := analyzer.measureReadyQueueIndexAB(ctx)
	if err != nil {
		return agentRunWideTableEvidence{}, err
	}
	evidence.ReadyQueueIndexAB = readyQueueIndexAB
	plans, err := analyzer.measurePlans(ctx)
	if err != nil {
		return agentRunWideTableEvidence{}, err
	}
	evidence.Plans = plans
	decisionWrites, err := analyzer.measureDecisionWrites(ctx)
	if err != nil {
		return agentRunWideTableEvidence{}, err
	}
	evidence.DecisionWrites = decisionWrites
	if _, err = analyzer.fixture.store.Database().ExecContext(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
		return agentRunWideTableEvidence{}, fmt.Errorf("flush PostgreSQL Agent Run statistics: %w", err)
	}
	if err = analyzer.measureIndexes(ctx, &evidence); err != nil {
		return agentRunWideTableEvidence{}, err
	}
	evidence.Recommendation = analyzer.recommend(evidence)
	return evidence, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) seedRepresentativeRows(ctx context.Context) error {
	table := analyzer.fixture.store.Renderer().Table(agentRunTable)
	statement := `INSERT INTO ` + table + ` (
		run_kind,scope_key,tenant_id,run_id,idempotency_key,owner_key,conversation_id,runtime_id,user_id,role_key,
		task_key,process_id,task_version,task_node_instance_id,interactive_route_key,interactive_agent_key,interactive_model,
		status,priority,priority_aged_at,ready_at,lease_owner,fencing_token,lease_expires_at,
		harness_envelope_json,harness_envelope_digest,harness_mode,harness_input_contract,harness_input_version,harness_input_digest,
		harness_spec_digest,harness_kernel_digest,harness_handler_digest,harness_release_digest,harness_policy_revision,harness_policy_digest,
		kernel_revision,kernel_state_json,kernel_commit_digest,kernel_status,kernel_step_state,kernel_attempt_state,kernel_updated_at,
		kernel_lease_owner,kernel_fencing_token,payload_json,created_at,updated_at
	) SELECT
		kind,
		kind || '-scope-' || lpad(series::text, 6, '0'),
		'tenant-' || lpad((series % 128)::text, 3, '0'),
		kind || '-run-' || lpad(series::text, 6, '0'),
		kind || '-command-' || lpad(series::text, 6, '0'),
		CASE WHEN kind='conversation' THEN 'user-' || lpad((series % 512)::text, 3, '0') END,
		CASE WHEN kind='conversation' THEN 'conversation-' || lpad(series::text, 6, '0') END,
		CASE WHEN kind='conversation' THEN 'runtime-enterprise' END,
		CASE WHEN kind<>'task' THEN 'user-' || lpad((series % 512)::text, 3, '0') END,
		CASE WHEN kind<>'task' THEN 'operator' END,
		CASE WHEN kind='task' THEN 'task-' || lpad((series % 64)::text, 3, '0') END,
		CASE WHEN kind='task' THEN 'process-' || lpad((series % 32)::text, 3, '0') END,
		CASE WHEN kind='task' THEN 'v1' END,
		CASE WHEN kind='task' THEN 'node-' || lpad(series::text, 6, '0') END,
		CASE WHEN kind='interactive' THEN 'enterprise-route' END,
		CASE WHEN kind='interactive' THEN 'enterprise-agent' END,
		CASE WHEN kind='interactive' THEN 'enterprise-model' END,
		CASE WHEN kind='task' THEN CASE WHEN series % 4=0 THEN 'running' ELSE 'pending' END
		     WHEN kind='interactive' THEN 'running'
		     ELSE CASE WHEN series % 4=0 THEN 'running' ELSE 'queued' END END,
		(series % 10)::bigint,
		$2::bigint - (series % 120000),
		$2::bigint - (series % 30000),
		CASE WHEN series % 4=0 THEN 'worker-' || (series % 16)::text ELSE '' END,
		CASE WHEN series % 4=0 THEN 1 ELSE 0 END,
		CASE WHEN series % 4=0 THEN $2::bigint - 1000 ELSE 0 END,
		jsonb_build_object('contract','enterprise.run','version',1,'series',series)::text,
		repeat('a',64),
		'kernel','enterprise.run',1,repeat('b',64),repeat('c',64),repeat('d',64),repeat('e',64),repeat('f',64),'policy-v1',repeat('0',64),
		1,
		jsonb_build_object('run_id',kind || '-run-' || lpad(series::text,6,'0'),'status','queued','sequence',1)::text,
		repeat('1',64),
		CASE WHEN series % 4=0 THEN 'running' ELSE 'queued' END,
		'pending','pending',$2::bigint,
		CASE WHEN series % 4=0 THEN 'worker-' || (series % 16)::text ELSE '' END,
		CASE WHEN series % 4=0 THEN 1 ELSE 0 END,
		jsonb_build_object('kind',kind,'series',series,'prompt',repeat('x',128),'metadata',jsonb_build_object('tenant','enterprise'))::text,
		$2::bigint - series,$2::bigint
	FROM (VALUES ('task'),('interactive'),('conversation')) AS kinds(kind)
	CROSS JOIN generate_series(1,$1) AS series`
	if _, err := analyzer.fixture.store.Database().ExecContext(ctx, statement, analyzer.rowsPerKind, time.Now().UTC().UnixMilli()); err != nil {
		return fmt.Errorf("seed representative Agent Run rows in one set statement: %w", err)
	}
	scopeTable := analyzer.fixture.store.Renderer().Table(agentRunSchedulerScopeTable)
	scopeStatement := `INSERT INTO ` + scopeTable + ` (queue_key,scope_kind,tenant_key,subject_key,last_sequence,updated_at)
		SELECT CASE run_kind WHEN 'conversation' THEN 'conversation:runtime-enterprise' ELSE run_kind END,
			'tenant',tenant_id,'',MIN(substring(run_id from '([0-9]+)$')::bigint),$1::bigint
		FROM ` + analyzer.fixture.store.Renderer().Table(agentRunTable) + `
		GROUP BY run_kind,tenant_id
		UNION ALL
		SELECT CASE run_kind WHEN 'conversation' THEN 'conversation:runtime-enterprise' ELSE run_kind END,
			'subject',tenant_id,CASE WHEN run_kind='conversation' THEN owner_key ELSE user_id END,
			MIN(substring(run_id from '([0-9]+)$')::bigint),$1::bigint
		FROM ` + analyzer.fixture.store.Renderer().Table(agentRunTable) + `
		WHERE run_kind IN ('conversation','interactive')
		GROUP BY run_kind,tenant_id,CASE WHEN run_kind='conversation' THEN owner_key ELSE user_id END`
	if _, err := analyzer.fixture.store.Database().ExecContext(ctx, scopeStatement, time.Now().UTC().UnixMilli()); err != nil {
		return fmt.Errorf("seed representative Ready Queue fairness scopes: %w", err)
	}
	if _, err := analyzer.fixture.store.Database().ExecContext(ctx, "ANALYZE "+scopeTable); err != nil {
		return fmt.Errorf("analyze representative Ready Queue fairness scopes: %w", err)
	}
	return nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measureTable(ctx context.Context, evidence *agentRunWideTableEvidence) (returnErr error) {
	if evidence == nil {
		return errors.New("Agent Run table evidence target is required")
	}
	table := analyzer.fixture.store.Renderer().Table(agentRunTable)
	if err := analyzer.fixture.store.Database().QueryRowContext(ctx, `SELECT current_setting('server_version'),
		(SELECT count(*) FROM pg_attribute WHERE attrelid=$1::regclass AND attnum>0 AND NOT attisdropped),
		pg_relation_size($1::regclass),pg_indexes_size($1::regclass),pg_total_relation_size($1::regclass)`, table).
		Scan(&evidence.PostgreSQLVersion, &evidence.ColumnCount, &evidence.HeapBytes, &evidence.IndexBytes, &evidence.TotalBytes); err != nil {
		return fmt.Errorf("measure Agent Run physical table: %w", err)
	}
	statement := `WITH expanded AS (
		SELECT run_kind,pg_column_size(r) AS row_bytes,entry.value
		FROM ` + table + ` AS r
		CROSS JOIN LATERAL jsonb_each(to_jsonb(r)) AS entry
	), widths AS (
		SELECT run_kind,count(*) AS cells,
			count(*) FILTER (WHERE value='null'::jsonb) AS null_cells,
			count(*) FILTER (WHERE value IN ('null'::jsonb,'false'::jsonb,'0'::jsonb,'-1'::jsonb,'""'::jsonb,'{}'::jsonb,'[]'::jsonb)) AS default_cells
		FROM expanded GROUP BY run_kind
	), rows AS (
		SELECT run_kind,count(*) AS rows,avg(pg_column_size(r))::double precision AS average_bytes,
			percentile_disc(0.95) WITHIN GROUP (ORDER BY pg_column_size(r))::bigint AS p95_bytes,
			max(pg_column_size(r))::bigint AS maximum_bytes
		FROM ` + table + ` AS r GROUP BY run_kind
	)
	SELECT rows.run_kind,rows.rows,rows.average_bytes,rows.p95_bytes,rows.maximum_bytes,
		widths.null_cells::double precision/widths.cells,widths.default_cells::double precision/widths.cells
	FROM rows JOIN widths USING (run_kind) ORDER BY rows.run_kind`
	result, err := analyzer.fixture.store.Database().QueryContext(ctx, statement)
	if err != nil {
		return fmt.Errorf("measure Agent Run row width and sparsity: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, result.Close()) }()
	for result.Next() {
		var kind agentRunKindStorageEvidence
		if err = result.Scan(&kind.RunKind, &kind.Rows, &kind.AverageRowBytes, &kind.P95RowBytes, &kind.MaximumRowBytes, &kind.NullCellRatio, &kind.DefaultLikeCellRatio); err != nil {
			return fmt.Errorf("scan Agent Run row measurement: %w", err)
		}
		evidence.Kinds = append(evidence.Kinds, kind)
	}
	if err = result.Err(); err != nil {
		return fmt.Errorf("iterate Agent Run row measurements: %w", err)
	}
	return nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measurePlans(ctx context.Context) ([]agentRunPlanEvidence, error) {
	table := analyzer.fixture.store.Renderer().Table(agentRunTable)
	now := time.Now().UTC().UnixMilli()
	admission, err := analyzer.explain(ctx, "admission_identity", `SELECT id,run_id,status,kernel_status FROM `+table+` WHERE run_kind=$1 AND scope_key=$2 AND idempotency_key=$3 LIMIT 1`, agentRunKindTask, "task-scope-000001", "task-command-000001")
	if err != nil {
		return nil, err
	}
	scopeTable := analyzer.fixture.store.Renderer().Table(agentRunSchedulerScopeTable)
	scheduler, err := analyzer.explain(ctx, "scheduler_task", `SELECT scope_key,run_id,fencing_token,user_id FROM `+table+` AS ready_run LEFT JOIN `+scopeTable+` AS ready_tenant_turn ON ready_tenant_turn.queue_key='task' AND ready_tenant_turn.scope_kind='tenant' AND ready_tenant_turn.tenant_key=ready_run.tenant_id AND ready_tenant_turn.subject_key='' WHERE tenant_id=$1 AND ((run_kind='task' AND status IN ('pending','retry_scheduled') AND ready_at<=$2) OR (run_kind='task' AND status='running' AND lease_expires_at<=$2)) ORDER BY priority DESC,COALESCE(ready_tenant_turn.last_sequence,0) ASC,ready_at ASC,created_at ASC,run_id ASC LIMIT 1`, "tenant-001", now)
	if err != nil {
		return nil, err
	}
	lease, err := analyzer.explain(ctx, "lease_takeover", `SELECT scope_key,run_id,fencing_token,user_id FROM `+table+` WHERE run_kind='interactive' AND tenant_id=$1 AND run_id=$2 AND status='running' AND ready_at<=$3 AND lease_expires_at<=$3 LIMIT 1`, "tenant-001", "interactive-run-000001", now)
	if err != nil {
		return nil, err
	}
	ready, err := analyzer.explain(ctx, "ready_queue_conversation", conversationReadyQueuePlanSQL(table, scopeTable), "runtime-enterprise", now)
	if err != nil {
		return nil, err
	}
	// Recovery reloads one durable Kernel projection after the product-specific
	// Ready Queue has claimed a Run; there is no global full-table recovery scan.
	recovery, err := analyzer.explain(ctx, "recovery_committed_state", `SELECT run_kind,scope_key,run_id,kernel_state_json,kernel_revision,kernel_commit_digest,kernel_lease_owner,kernel_fencing_token,kernel_status,kernel_step_state,kernel_attempt_state,kernel_wait_state,kernel_attempt_number,kernel_retry_at FROM `+table+` WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3 LIMIT 1`, agentRunKindConversation, "conversation-scope-000001", "conversation-run-000001")
	if err != nil {
		return nil, err
	}
	conversation, err := analyzer.explain(ctx, "conversation_projection_read", `SELECT owner_key,conversation_id,run_id,status,conversation_attempt,conversation_user_seq,conversation_draft_text,conversation_model,kernel_status,payload_json FROM `+table+` WHERE run_kind='conversation' AND owner_key=$1 AND conversation_id=$2 AND run_id=$3 LIMIT 1`, "user-001", "conversation-000001", "conversation-run-000001")
	if err != nil {
		return nil, err
	}
	return []agentRunPlanEvidence{admission, scheduler, lease, ready, recovery, conversation}, nil
}

func conversationReadyQueuePlanSQL(table, scopeTable string) string {
	return `SELECT owner_key,conversation_id,run_id,tenant_id,fencing_token FROM ` + table + ` AS ready_run ` +
		`LEFT JOIN ` + scopeTable + ` AS ready_tenant_turn ON ready_tenant_turn.queue_key='conversation:' || $1 AND ready_tenant_turn.scope_kind='tenant' AND ready_tenant_turn.tenant_key=ready_run.tenant_id AND ready_tenant_turn.subject_key='' ` +
		`LEFT JOIN ` + scopeTable + ` AS ready_subject_turn ON ready_subject_turn.queue_key='conversation:' || $1 AND ready_subject_turn.scope_kind='subject' AND ready_subject_turn.tenant_key=ready_run.tenant_id AND ready_subject_turn.subject_key=ready_run.owner_key ` +
		`WHERE run_kind='conversation' AND runtime_id=$1 AND ready_at<=$2 AND (status='queued' OR (status='running' AND lease_expires_at<=$2)) ORDER BY priority DESC,` +
		`COALESCE(ready_tenant_turn.last_sequence,0) ASC,` +
		`COALESCE(ready_subject_turn.last_sequence,0) ASC,` +
		`ready_at ASC,created_at ASC,run_id ASC LIMIT 1`
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measureReadyQueueIndexAB(ctx context.Context) (comparison agentRunReadyQueueIndexEvidence, returnErr error) {
	renderer := analyzer.fixture.store.Renderer()
	index := renderer.Table("idx_agent_run_conversation_claim_v2")
	if _, err := analyzer.fixture.store.Database().ExecContext(ctx, "DROP INDEX "+index); err != nil {
		return comparison, fmt.Errorf("drop optimized Conversation Ready Queue index for A/B measurement: %w", err)
	}
	restored := false
	defer func() {
		if restored {
			return
		}
		_, dropErr := analyzer.fixture.store.Database().ExecContext(ctx, "DROP INDEX IF EXISTS "+index)
		_, createErr := analyzer.fixture.store.Database().ExecContext(ctx, conversationReadyQueueIndexSQL(renderer))
		if dropErr != nil {
			dropErr = fmt.Errorf("drop temporary Conversation Ready Queue index during restore: %w", dropErr)
		}
		if createErr != nil {
			createErr = fmt.Errorf("restore optimized Conversation Ready Queue index: %w", createErr)
		}
		returnErr = errors.Join(returnErr, dropErr, createErr)
	}()
	legacy, _, err := ormschema.NewIndex(renderer, "idx_agent_run_conversation_claim_v2", agentRunTable).
		Columns("run_kind", "runtime_id", "status", "priority", "ready_at", "lease_expires_at", "created_at", "run_id").Build()
	if err != nil {
		return comparison, fmt.Errorf("build legacy Conversation Ready Queue index: %w", err)
	}
	if _, err = analyzer.fixture.store.Database().ExecContext(ctx, legacy); err != nil {
		return comparison, fmt.Errorf("create legacy Conversation Ready Queue index for A/B measurement: %w", err)
	}
	table := renderer.Table(agentRunTable)
	scopeTable := renderer.Table(agentRunSchedulerScopeTable)
	now := time.Now().UTC().UnixMilli()
	comparison.Legacy, err = analyzer.explain(ctx, "ready_queue_conversation_legacy_index", conversationReadyQueuePlanSQL(table, scopeTable), "runtime-enterprise", now)
	if err != nil {
		return comparison, err
	}
	if _, err = analyzer.fixture.store.Database().ExecContext(ctx, "DROP INDEX "+index); err != nil {
		return comparison, fmt.Errorf("drop legacy Conversation Ready Queue index after A/B measurement: %w", err)
	}
	if _, err = analyzer.fixture.store.Database().ExecContext(ctx, conversationReadyQueueIndexSQL(renderer)); err != nil {
		return comparison, fmt.Errorf("create optimized Conversation Ready Queue index after A/B measurement: %w", err)
	}
	restored = true
	comparison.Optimized, err = analyzer.explain(ctx, "ready_queue_conversation_optimized_index", conversationReadyQueuePlanSQL(table, scopeTable), "runtime-enterprise", now)
	if err != nil {
		return comparison, err
	}
	if comparison.Optimized.SharedHitBlocks > 0 {
		comparison.SharedBlockReduction = float64(comparison.Legacy.SharedHitBlocks+comparison.Legacy.SharedReadBlocks) / float64(comparison.Optimized.SharedHitBlocks+comparison.Optimized.SharedReadBlocks)
	}
	if comparison.Optimized.ExecutionMilliseconds > 0 {
		comparison.ExecutionSpeedup = comparison.Legacy.ExecutionMilliseconds / comparison.Optimized.ExecutionMilliseconds
	}
	return comparison, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) explain(ctx context.Context, name, statement string, arguments ...any) (agentRunPlanEvidence, error) {
	var raw []byte
	if err := analyzer.fixture.store.Database().QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement, arguments...).Scan(&raw); err != nil {
		return agentRunPlanEvidence{}, fmt.Errorf("explain Agent Run %s query: %w", name, err)
	}
	var envelopes []postgresExplainEnvelope
	if err := json.Unmarshal(raw, &envelopes); err != nil {
		return agentRunPlanEvidence{}, fmt.Errorf("decode Agent Run %s query plan: %w", name, err)
	}
	if len(envelopes) != 1 {
		return agentRunPlanEvidence{}, fmt.Errorf("Agent Run %s query returned %d plans", name, len(envelopes))
	}
	evidence := agentRunPlanEvidence{
		Name: name, RootEstimatedRows: envelopes[0].Plan.PlanRows, RootActualRows: envelopes[0].Plan.ActualRows,
		PlanningMilliseconds: envelopes[0].PlanningTime, ExecutionMilliseconds: envelopes[0].ExecutionTime,
		SharedHitBlocks: envelopes[0].Plan.SharedHitBlocks, SharedReadBlocks: envelopes[0].Plan.SharedReadBlocks,
	}
	nodeTypes, indexes := map[string]bool{}, map[string]bool{}
	var visit func(postgresExplainNode)
	visit = func(node postgresExplainNode) {
		nodeTypes[node.NodeType] = true
		if node.IndexName != "" {
			indexes[node.IndexName] = true
		}
		if node.NodeType == "Seq Scan" && node.RelationName == agentRunTable {
			evidence.AgentRunSequentialScan = true
		}
		for _, child := range node.Plans {
			visit(child)
		}
	}
	visit(envelopes[0].Plan)
	for value := range nodeTypes {
		evidence.NodeTypes = append(evidence.NodeTypes, value)
	}
	for value := range indexes {
		evidence.Indexes = append(evidence.Indexes, value)
	}
	sort.Strings(evidence.NodeTypes)
	sort.Strings(evidence.Indexes)
	return evidence, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measureDecisionWrites(ctx context.Context) ([]agentRunDecisionWriteEvidence, error) {
	one, err := analyzer.measureDecisionWriteBatch(ctx, 1, "wide-decision-001")
	if err != nil {
		return nil, err
	}
	ten, err := analyzer.measureDecisionWriteBatch(ctx, 10, "wide-decision-010")
	if err != nil {
		return nil, err
	}
	hundred, err := analyzer.measureDecisionWriteBatch(ctx, 100, "wide-decision-100")
	if err != nil {
		return nil, err
	}
	return []agentRunDecisionWriteEvidence{one, ten, hundred}, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measureDecisionWriteBatch(ctx context.Context, size int, prefix string) (agentRunDecisionWriteEvidence, error) {
	requests, representativeScope, representativeRun, err := analyzer.prepareDecisionBatch(ctx, size, prefix)
	if err != nil {
		return agentRunDecisionWriteEvidence{}, err
	}
	before, err := analyzer.runJSON(ctx, representativeScope, representativeRun)
	if err != nil {
		return agentRunDecisionWriteEvidence{}, err
	}
	var beforeLSN string
	if err = analyzer.fixture.store.Database().QueryRowContext(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&beforeLSN); err != nil {
		return agentRunDecisionWriteEvidence{}, fmt.Errorf("read WAL position before %d-decision batch: %w", size, err)
	}
	analyzer.fixture.postgresql.ResetStatementCount()
	startedAt := time.Now()
	receipts, err := analyzer.fixture.commits.CommitDecisionBatch(ctx, requests)
	elapsed := time.Since(startedAt)
	statements := analyzer.fixture.postgresql.StatementCount()
	if err != nil {
		return agentRunDecisionWriteEvidence{}, fmt.Errorf("commit %d-decision measurement batch: %w", size, err)
	}
	if len(receipts) != size {
		return agentRunDecisionWriteEvidence{}, fmt.Errorf("commit %d-decision measurement batch returned %d receipts", size, len(receipts))
	}
	var walBytes int64
	if err = analyzer.fixture.store.Database().QueryRowContext(ctx, "SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(), $1::pg_lsn)::bigint", beforeLSN).Scan(&walBytes); err != nil {
		return agentRunDecisionWriteEvidence{}, fmt.Errorf("measure WAL for %d-decision batch: %w", size, err)
	}
	after, err := analyzer.runJSON(ctx, representativeScope, representativeRun)
	if err != nil {
		return agentRunDecisionWriteEvidence{}, err
	}
	changed := changedJSONValues(before, after)
	return agentRunDecisionWriteEvidence{
		BatchSize: size, SQLStatements: statements, UpdateTargetColumns: harnessDecisionUpdateTargetColumns, ChangedValueColumns: changed,
		WALBytes: walBytes, WALBytesPerDecision: float64(walBytes) / float64(size), ElapsedMilliseconds: durationMilliseconds(elapsed),
		MillisecondsPerDecision: durationMilliseconds(elapsed) / float64(size),
	}, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) prepareDecisionBatch(ctx context.Context, size int, prefix string) ([]harness.CommitRequest, string, harness.RunID, error) {
	if size < 1 || strings.TrimSpace(prefix) == "" {
		return nil, "", "", errors.New("Agent Run decision measurement batch is invalid")
	}
	fence := harness.LeaseFence{Owner: prefix + "-worker", Token: 1}
	builder := query.NewInsertBuilder(analyzer.fixture.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "lease_owner", "fencing_token",
		"harness_envelope_json", "harness_release_digest", "kernel_revision", "kernel_state_json", "kernel_commit_digest",
		"kernel_lease_owner", "kernel_fencing_token", "payload_json", "created_at", "updated_at",
	)
	requests := make([]harness.CommitRequest, size)
	var representativeScope string
	var representativeRun harness.RunID
	for index := 0; index < size; index++ {
		runID := harness.RunID(fmt.Sprintf("%s-run-%03d", prefix, index))
		scope := fmt.Sprintf("%s-scope-%03d", prefix, index)
		state, err := harness.NewState(runID)
		if err != nil {
			return nil, "", "", fmt.Errorf("create decision measurement state %d: %w", index, err)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return nil, "", "", fmt.Errorf("encode decision measurement state %d: %w", index, err)
		}
		decision, err := analyzer.fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: int64(index + 1)})
		if err != nil {
			return nil, "", "", fmt.Errorf("advance decision measurement state %d: %w", index, err)
		}
		builder.Values(
			agentRunKindConversation, scope, scope, string(runID), string(runID), "running", fence.Owner, fence.Token,
			[]byte(`{}`), string(harness.DevelopmentReleaseDigest()), int64(0), raw, string(harness.NewDigest(raw)), fence.Owner, fence.Token,
			[]byte(`{"kind":"decision_measurement"}`), int64(1), int64(1),
		)
		requests[index] = harnessCommitTestRequest(scope, fence, decision)
		if index == 0 {
			representativeScope, representativeRun = scope, runID
		}
	}
	statement, arguments, err := builder.Build()
	if err != nil {
		return nil, "", "", fmt.Errorf("build %d-row decision measurement seed: %w", size, err)
	}
	if _, err = analyzer.fixture.store.Database().ExecContext(ctx, statement, arguments...); err != nil {
		return nil, "", "", fmt.Errorf("seed %d decision measurement rows in one statement: %w", size, err)
	}
	return requests, representativeScope, representativeRun, nil
}

func (analyzer *postgresAgentRunWideTableAnalyzer) runJSON(ctx context.Context, scope string, runID harness.RunID) (map[string]json.RawMessage, error) {
	table := analyzer.fixture.store.Renderer().Table(agentRunTable)
	var raw []byte
	if err := analyzer.fixture.store.Database().QueryRowContext(ctx, "SELECT to_jsonb(r) FROM "+table+" AS r WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3", agentRunKindConversation, scope, string(runID)).Scan(&raw); err != nil {
		return nil, fmt.Errorf("read Agent Run decision measurement row %q: %w", runID, err)
	}
	values := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode Agent Run decision measurement row %q: %w", runID, err)
	}
	return values, nil
}

func changedJSONValues(before, after map[string]json.RawMessage) int {
	changed := 0
	for key, beforeValue := range before {
		if afterValue, found := after[key]; !found || string(beforeValue) != string(afterValue) {
			changed++
		}
	}
	for key := range after {
		if _, found := before[key]; !found {
			changed++
		}
	}
	return changed
}

func (analyzer *postgresAgentRunWideTableAnalyzer) measureIndexes(ctx context.Context, evidence *agentRunWideTableEvidence) (returnErr error) {
	if evidence == nil {
		return errors.New("Agent Run index evidence target is required")
	}
	schema := analyzer.fixture.postgresql.Schema()
	statement := `SELECT s.indexrelname,pg_relation_size(s.indexrelid),s.idx_scan,s.idx_tup_read,s.idx_tup_fetch
		FROM pg_stat_user_indexes AS s WHERE s.schemaname=$1 AND s.relname=$2 ORDER BY s.indexrelname`
	rows, err := analyzer.fixture.store.Database().QueryContext(ctx, statement, schema, agentRunTable)
	if err != nil {
		return fmt.Errorf("measure Agent Run indexes: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	for rows.Next() {
		var index agentRunIndexEvidence
		if err = rows.Scan(&index.Name, &index.Bytes, &index.Scans, &index.TuplesRead, &index.TuplesFetch); err != nil {
			return fmt.Errorf("scan Agent Run index measurement: %w", err)
		}
		evidence.Indexes = append(evidence.Indexes, index)
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Agent Run index measurements: %w", err)
	}
	evidence.IndexCount = len(evidence.Indexes)
	if err = analyzer.fixture.store.Database().QueryRowContext(ctx, `SELECT
		CASE WHEN heap_blks_hit+heap_blks_read=0 THEN NULL ELSE heap_blks_hit::double precision/(heap_blks_hit+heap_blks_read) END,
		CASE WHEN idx_blks_hit+idx_blks_read=0 THEN NULL ELSE idx_blks_hit::double precision/(idx_blks_hit+idx_blks_read) END
		FROM pg_statio_user_tables WHERE schemaname=$1 AND relname=$2`, schema, agentRunTable).
		Scan(&evidence.HeapBufferHitRatio, &evidence.IndexBufferHitRatio); err != nil {
		return fmt.Errorf("measure Agent Run buffer hit ratios: %w", err)
	}
	return nil
}

func (*postgresAgentRunWideTableAnalyzer) recommend(evidence agentRunWideTableEvidence) agentRunSplitRecommendation {
	sequential := make([]string, 0)
	for _, plan := range evidence.Plans {
		if plan.AgentRunSequentialScan {
			sequential = append(sequential, plan.Name)
		}
	}
	reasons := []string{
		fmt.Sprintf("baseline has %d columns and %d indexes; default-like cells are measured separately from SQL NULLs", evidence.ColumnCount, evidence.IndexCount),
		fmt.Sprintf("the measured Ready Queue index correction reduced shared blocks by %.1fx before any table split", evidence.ReadyQueueIndexAB.SharedBlockReduction),
		"all production readers already project explicit columns, so splitting would add joins and transaction surfaces without reducing result payload by itself",
		"the current run measured only the existing layout; it contains no equivalent split-schema A/B proving lower end-to-end latency or WAL",
		"retain the current table until a split prototype beats this baseline while preserving the same CAS, lease/fence and Journal transaction",
	}
	if len(sequential) > 0 {
		reasons = append(reasons, "sequential scans require query/index correction before attributing their cost to row width: "+strings.Join(sequential, ","))
	}
	return agentRunSplitRecommendation{SplitNow: false, Decision: "retain_measured_baseline_no_split_without_ab_benefit", Reasons: reasons}
}

func durationMilliseconds(value time.Duration) float64 {
	return math.Round(float64(value.Microseconds())) / 1000
}

func TestPostgreSQLAgentRunWideTableMeasurement(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	analyzer, err := newPostgresAgentRunWideTableAnalyzer(fixture, agentRunWideTableRowsPerKind)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := analyzer.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ColumnCount < 160 || evidence.IndexCount < 15 || len(evidence.Kinds) != 3 || len(evidence.Plans) != 6 || len(evidence.DecisionWrites) != 3 {
		t.Fatalf("incomplete Agent Run wide-table evidence: %+v", evidence)
	}
	if evidence.ReadyQueueIndexAB.Legacy.SharedHitBlocks <= evidence.ReadyQueueIndexAB.Optimized.SharedHitBlocks || evidence.ReadyQueueIndexAB.SharedBlockReduction < 2 || !containsString(evidence.ReadyQueueIndexAB.Optimized.Indexes, "idx_agent_run_conversation_claim_v2") {
		t.Fatalf("Conversation Ready Queue index A/B evidence is invalid: %+v", evidence.ReadyQueueIndexAB)
	}
	for _, kind := range evidence.Kinds {
		if kind.Rows != agentRunWideTableRowsPerKind || kind.AverageRowBytes <= 0 || kind.P95RowBytes <= 0 || kind.NullCellRatio < 0 || kind.NullCellRatio > 1 || kind.DefaultLikeCellRatio < kind.NullCellRatio || kind.DefaultLikeCellRatio > 1 {
			t.Fatalf("invalid Agent Run kind storage evidence: %+v", kind)
		}
	}
	for _, plan := range evidence.Plans {
		if plan.AgentRunSequentialScan {
			t.Fatalf("Agent Run hot path %q used a sequential scan: %+v", plan.Name, plan)
		}
		if plan.Name == "ready_queue_conversation" && (!containsString(plan.Indexes, "idx_agent_run_conversation_claim_v2") || plan.SharedHitBlocks > 2048) {
			t.Fatalf("Conversation Ready Queue plan regressed: %+v", plan)
		}
	}
	for _, write := range evidence.DecisionWrites {
		if write.SQLStatements != 5 || write.UpdateTargetColumns != harnessDecisionUpdateTargetColumns || write.ChangedValueColumns < 1 || write.WALBytes <= 0 || write.WALBytesPerDecision <= 0 {
			t.Fatalf("invalid Agent Run decision write evidence: %+v", write)
		}
	}
	if evidence.Recommendation.SplitNow {
		t.Fatalf("wide-table analyzer recommended an unproven split: %+v", evidence.Recommendation)
	}
	if err = emitAgentRunWideTableEvidence(t, evidence); err != nil {
		t.Fatal(err)
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func emitAgentRunWideTableEvidence(t testing.TB, evidence agentRunWideTableEvidence) error {
	t.Helper()
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Agent Run wide-table evidence: %w", err)
	}
	t.Logf("PostgreSQL Agent Run wide-table evidence:\n%s", raw)
	path := strings.TrimSpace(os.Getenv(agentRunWideTableEvidenceEnvironment))
	if path == "" {
		return nil
	}
	if err = os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write Agent Run wide-table evidence %q: %w", path, err)
	}
	return nil
}
