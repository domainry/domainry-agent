package postgres

import (
	"context"
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	"github.com/domainry/domainry-orm/sqlhost"
)

// CommitConversationInputAdmission advances the authorization epoch, Run
// sequence and immutable audit event in one PostgreSQL statement. The claimed
// Run row is the serialization point, so two authorizations for one Run cannot
// interleave their sequence allocation or expose a partially admitted input.
func (Engine) CommitConversationInputAdmission(
	ctx context.Context,
	database sqlhost.Database,
	renderer query.Renderer,
	plan agentdriver.ConversationInputAdmissionPlan,
) (agentdriver.ConversationInputAdmissionResult, error) {
	result := agentdriver.ConversationInputAdmissionResult{Supported: true}
	if database == nil || renderer == nil {
		return result, fmt.Errorf("PostgreSQL Conversation input admission dependencies are invalid")
	}
	if err := plan.Validate(); err != nil {
		return result, err
	}

	build := &harnessAtomicSQL{renderer: renderer}
	column := renderer.Identifier
	runTable, inputTable, itemTable := renderer.Table(plan.RunTable), renderer.Table(plan.InputTable), renderer.Table(plan.ItemTable)
	runAlias := column("admission_run")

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

	inputState := "input_state AS MATERIALIZED (SELECT " + column("input_status") + "," + column("authorization_epoch") + "," + column("invalidated_code") +
		" FROM " + inputTable + " WHERE " + inputIdentity + ")"
	eligibleRun := "eligible_run AS MATERIALIZED (SELECT " + column("id") + "," + column("event_seq") + "," + column("conversation_attempt") +
		" FROM " + runTable + " WHERE " + runEligibility + " FOR UPDATE)"
	inputWrite := "input_write AS (UPDATE " + inputTable + " SET " + column("authorization_epoch") + "=" + build.value(plan.AuthorizationEpoch) +
		" WHERE " + inputIdentity + " AND " + column("input_status") + "=" + build.value(plan.InputFrozenStatus) +
		" AND " + column("invalidated_code") + "='' AND " + column("authorization_epoch") + "<>" + build.value(plan.AuthorizationEpoch) +
		" AND EXISTS (SELECT 1 FROM eligible_run) RETURNING 1 AS applied)"
	runWrite := "run_write AS (UPDATE " + runTable + " AS " + runAlias + " SET " + column("event_seq") + "=" + runAlias + "." + column("event_seq") + "+1," +
		column("updated_at") + "=" + build.value(plan.OccurredAt) + " FROM eligible_run,input_write WHERE " + runAlias + "." + column("id") + "=eligible_run." + column("id") +
		" RETURNING " + runAlias + "." + column("event_seq") + ",eligible_run." + column("conversation_attempt") + ")"
	eventPayload := "jsonb_set(" + build.value(plan.EventPayloadJSON) + "::jsonb,'{seq}',to_jsonb(run_write." + column("event_seq") + "),false)::text"
	eventKey := build.value(plan.RunID) + "||':'||run_write." + column("event_seq") + "::text"
	eventWrite := "event_write AS (INSERT INTO " + itemTable + " (" + harnessAtomicColumns(renderer, []string{
		"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json",
	}) + ") SELECT " + strings.Join([]string{
		build.value(plan.OwnerKey), build.value(plan.ConversationID), build.value(plan.EventItemKind), eventKey, eventKey,
		build.value(plan.RunID), "run_write." + column("event_seq"), build.value(plan.OccurredAt), eventPayload,
	}, ",") + " FROM run_write RETURNING 1 AS applied)"

	statement := "WITH " + strings.Join([]string{inputState, eligibleRun, inputWrite, runWrite, eventWrite}, ",") +
		" SELECT CASE" +
		" WHEN (SELECT count(*) FROM eligible_run)=0 THEN '" + agentdriver.ConversationInputAdmissionLeaseLost + "'" +
		" WHEN (SELECT count(*) FROM input_state)=0 THEN '" + agentdriver.ConversationInputAdmissionMissing + "'" +
		" WHEN (SELECT " + column("input_status") + " FROM input_state)='invalidated' THEN '" + agentdriver.ConversationInputAdmissionInvalidated + "'" +
		" WHEN (SELECT " + column("input_status") + " FROM input_state)<>" + build.value(plan.InputFrozenStatus) +
		" OR (SELECT " + column("invalidated_code") + " FROM input_state)<>'' THEN '" + agentdriver.ConversationInputAdmissionDrift + "'" +
		" WHEN (SELECT " + column("authorization_epoch") + " FROM input_state)=" + build.value(plan.AuthorizationEpoch) + " THEN '" + agentdriver.ConversationInputAdmissionReplayed + "'" +
		" WHEN (SELECT count(*) FROM input_write)=1 AND (SELECT count(*) FROM run_write)=1 AND (SELECT count(*) FROM event_write)=1 THEN '" + agentdriver.ConversationInputAdmissionApplied + "'" +
		" ELSE '" + agentdriver.ConversationInputAdmissionConflict + "' END"
	if err := database.QueryRowContext(ctx, statement, build.args...).Scan(&result.Outcome); err != nil {
		return result, fmt.Errorf("execute PostgreSQL Conversation input admission: %w", err)
	}
	switch result.Outcome {
	case agentdriver.ConversationInputAdmissionApplied,
		agentdriver.ConversationInputAdmissionReplayed,
		agentdriver.ConversationInputAdmissionLeaseLost,
		agentdriver.ConversationInputAdmissionMissing,
		agentdriver.ConversationInputAdmissionInvalidated,
		agentdriver.ConversationInputAdmissionDrift,
		agentdriver.ConversationInputAdmissionConflict:
		return result, nil
	default:
		return result, fmt.Errorf("PostgreSQL Conversation input admission returned unknown outcome %q", result.Outcome)
	}
}
