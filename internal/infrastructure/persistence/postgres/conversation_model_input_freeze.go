package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	"github.com/domainry/domainry-orm/sqlhost"
)

func postgresAtomicTypedValues(build *harnessAtomicSQL, columns []string, values []any) string {
	typed := make([]string, len(values))
	for index, value := range values {
		placeholder := build.value(value)
		switch value.(type) {
		case bool:
			typed[index] = placeholder + "::boolean"
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			typed[index] = placeholder + "::bigint"
		case float32, float64:
			typed[index] = placeholder + "::double precision"
		case []byte, json.RawMessage:
			typed[index] = placeholder + "::text"
		default:
			// The only nil values in these physical plans are nullable textual
			// memory identities. All remaining scalar strings target text columns.
			typed[index] = placeholder + "::text"
		}
		_ = columns[index]
	}
	return strings.Join(typed, ",")
}

func postgresConditionalRowsInsert(build *harnessAtomicSQL, name, source string, insert agentdriver.AtomicRowsInsert) (string, int) {
	if len(insert.Rows) == 0 {
		return "", 0
	}
	rows := make([]string, len(insert.Rows))
	for index, row := range insert.Rows {
		// Keep every parameter inside the INSERT target's SELECT context so
		// PostgreSQL can infer bigint/boolean/json column types. A standalone
		// VALUES relation would resolve unknown parameters to text first.
		rows[index] = "SELECT " + postgresAtomicTypedValues(build, insert.Columns, row) + " FROM " + source
	}
	columns := harnessAtomicColumns(build.renderer, insert.Columns)
	statement := name + " AS (INSERT INTO " + build.renderer.Table(insert.Table) + " (" + columns + ")" +
		" " + strings.Join(rows, " UNION ALL ") + " RETURNING 1 AS applied)"
	return statement, len(insert.Rows)
}

// CommitConversationModelInputFreeze persists the immutable provider input,
// lineage graph, context event and Run projection as one PostgreSQL statement.
// The Run row lock is the only serialization point; no partial lineage can be
// observed and a stale worker cannot publish a frozen input.
func (Engine) CommitConversationModelInputFreeze(
	ctx context.Context,
	database sqlhost.Database,
	renderer query.Renderer,
	plan agentdriver.ConversationModelInputFreezePlan,
) (agentdriver.ConversationModelInputFreezeResult, error) {
	result := agentdriver.ConversationModelInputFreezeResult{Supported: true}
	if database == nil || renderer == nil {
		return result, fmt.Errorf("PostgreSQL Conversation model input freeze dependencies are invalid")
	}
	if err := plan.Validate(); err != nil {
		return result, err
	}

	build := &harnessAtomicSQL{renderer: renderer}
	column := renderer.Identifier
	runTable, inputTable := renderer.Table(plan.RunTable), renderer.Table(plan.Input.Table)
	runAlias := column("freeze_run")

	inputIdentity := strings.Join([]string{
		column("owner_key") + "=" + build.value(plan.OwnerKey),
		column("conversation_id") + "=" + build.value(plan.ConversationID),
		column("run_id") + "=" + build.value(plan.RunID),
		column("step_no") + "=" + build.value(plan.Step),
		column("input_revision") + "=" + build.value(plan.InputRevision),
	}, " AND ")
	runEligibility := strings.Join([]string{
		column("run_kind") + "=" + build.value(plan.RunKind),
		column("scope_key") + "=" + build.value(plan.ScopeKey),
		column("owner_key") + "=" + build.value(plan.OwnerKey),
		column("conversation_id") + "=" + build.value(plan.ConversationID),
		column("run_id") + "=" + build.value(plan.RunID),
		column("status") + "=" + build.value(plan.RunStatus),
		column("lease_owner") + "=" + build.value(plan.LeaseOwner),
		column("fencing_token") + "=" + build.value(plan.Fence),
		column("lease_expires_at") + ">" + build.value(plan.LeaseValidAfter),
		column("conversation_attempt") + "=" + build.value(plan.ExpectedAttempt),
	}, " AND ")

	inputState := "input_state AS MATERIALIZED (SELECT 1 AS present FROM " + inputTable + " WHERE " + inputIdentity + ")"
	eligibleRun := "eligible_run AS MATERIALIZED (SELECT " + column("id") + "," + column("event_seq") + "," + column("conversation_attempt") +
		" FROM " + runTable + " WHERE " + runEligibility + " FOR UPDATE)"
	inputWrite := "input_write AS (INSERT INTO " + inputTable + " (" + harnessAtomicColumns(renderer, plan.Input.Columns) + ")" +
		" SELECT " + postgresAtomicTypedValues(build, plan.Input.Columns, plan.Input.Rows[0]) + " FROM eligible_run WHERE NOT EXISTS (SELECT 1 FROM input_state)" +
		" ON CONFLICT DO NOTHING RETURNING 1 AS applied)"

	ctes := []string{inputState, eligibleRun, inputWrite}
	expectations := []string{"(SELECT count(*) FROM input_write)=1"}
	additional := []agentdriver.AtomicRowsInsert{plan.Sources, plan.Fragments}
	additional = append(additional, plan.Parents...)
	for index, insert := range additional {
		name := "projection_write_" + strconv.Itoa(index)
		statement, expected := postgresConditionalRowsInsert(build, name, "input_write", insert)
		if statement == "" {
			continue
		}
		ctes = append(ctes, statement)
		expectations = append(expectations, "(SELECT count(*) FROM "+name+")="+strconv.Itoa(expected))
	}

	if plan.ContextJSON != "" {
		runWrite := "run_write AS (UPDATE " + runTable + " AS " + runAlias + " SET " +
			column("event_seq") + "=" + runAlias + "." + column("event_seq") + "+1," +
			column("updated_at") + "=" + build.value(plan.OccurredAt) + "," +
			column("payload_json") + "=jsonb_set(" + runAlias + "." + column("payload_json") + "::jsonb,'{context}'," + build.value(plan.ContextJSON) + "::jsonb,true)::text" +
			" FROM eligible_run,input_write WHERE " + runAlias + "." + column("id") + "=eligible_run." + column("id") +
			" RETURNING " + runAlias + "." + column("event_seq") + ",eligible_run." + column("conversation_attempt") + ")"
		eventPayload := "jsonb_set(" + build.value(plan.EventPayloadJSON) + "::jsonb,'{seq}',to_jsonb(run_write." + column("event_seq") + "),false)::text"
		eventKey := build.value(plan.RunID) + "||':'||run_write." + column("event_seq") + "::text"
		eventWrite := "event_write AS (INSERT INTO " + renderer.Table(plan.ItemTable) + " (" + harnessAtomicColumns(renderer, []string{
			"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json",
		}) + ") SELECT " + strings.Join([]string{
			build.value(plan.OwnerKey), build.value(plan.ConversationID), build.value(plan.EventItemKind), eventKey, eventKey,
			build.value(plan.RunID), "run_write." + column("event_seq"), build.value(plan.OccurredAt), eventPayload,
		}, ",") + " FROM run_write RETURNING 1 AS applied)"
		ctes = append(ctes, runWrite, eventWrite)
		expectations = append(expectations, "(SELECT count(*) FROM run_write)=1", "(SELECT count(*) FROM event_write)=1")
	}

	statement := "WITH " + strings.Join(ctes, ",") + " SELECT CASE" +
		" WHEN (SELECT count(*) FROM eligible_run)=0 THEN '" + agentdriver.ConversationModelInputFreezeLeaseLost + "'" +
		" WHEN (SELECT count(*) FROM input_state)>0 THEN '" + agentdriver.ConversationModelInputFreezeReplayed + "'" +
		" WHEN " + strings.Join(expectations, " AND ") + " THEN '" + agentdriver.ConversationModelInputFreezeApplied + "'" +
		" ELSE '" + agentdriver.ConversationModelInputFreezeConflict + "' END"
	if err := database.QueryRowContext(ctx, statement, build.args...).Scan(&result.Outcome); err != nil {
		return result, fmt.Errorf("execute PostgreSQL Conversation model input freeze: %w", err)
	}
	switch result.Outcome {
	case agentdriver.ConversationModelInputFreezeApplied,
		agentdriver.ConversationModelInputFreezeReplayed,
		agentdriver.ConversationModelInputFreezeLeaseLost,
		agentdriver.ConversationModelInputFreezeConflict:
		return result, nil
	default:
		return result, fmt.Errorf("PostgreSQL Conversation model input freeze returned unknown outcome %q", result.Outcome)
	}
}
