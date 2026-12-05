package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	conversationTaskTable           = "_agent_tasks"
	conversationTaskKindTask        = "task"
	conversationTaskKindFollowState = "follow_up_state"
	conversationTaskKindFollowEvent = "follow_up_event"
)

func conversationTaskKindPredicate(kind string) query.Predicate {
	return query.Equal("record_kind", kind)
}

func conversationTaskRecordPredicate(kind, owner, id string) query.Predicate {
	return query.And(conversationTaskKindPredicate(kind), query.Equal("owner_key", owner), query.Equal("task_id", id))
}

func conversationTaskPredicate(owner, taskID string) query.Predicate {
	return conversationTaskRecordPredicate(conversationTaskKindTask, owner, taskID)
}

func conversationTaskMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	table := ormschema.NewTableWithRequiredColumns(d, conversationTaskTable, physicalID()).IfNotExists().Columns(
		required("record_kind", ormschema.TextKey(32)),
		required("owner_key", ormschema.TextKey(64)),
		// task_id is the kind-local identity: task ID, follow-up plan ID or
		// follow-up event ID. record_kind makes those namespaces independent.
		required("task_id", ormschema.TextKey(96)),
		required("runtime_id", ormschema.TextKey(255)),
		required("authority_tenant_id", ormschema.TextKey(255)).DefaultValue(""),
		required("user_id", ormschema.TextKey(255)).DefaultValue(""),
		required("role_key", ormschema.TextKey(255)).DefaultValue(""),
		optional("tenant_key", ormschema.TextKey(64)),
		optional("source_conversation_id", ormschema.TextKey(96)),
		optional("source_run_id", ormschema.TextKey(96)),
		required("execution_conversation_id", ormschema.TextKey(96)).DefaultValue(""),
		required("execution_run_id", ormschema.TextKey(96)).DefaultValue(""),
		required("delegation_id", ormschema.TextKey(96)).DefaultValue(""),
		required("status", ormschema.TextKey(32)),
		required("goal", ormschema.LongText()).DefaultValue(""),
		required("search_goal", ormschema.LongText()).DefaultValue(""),
		required("max_input_bytes", ormschema.BigInt()).DefaultValue(0),
		required("agreement_revision", ormschema.BigInt()).DefaultValue(0),
		required("completion_mode", ormschema.TextKey(32)).DefaultValue(""),
		required("goal_progress_revision", ormschema.BigInt()).DefaultValue(0),
		required("goal_progress_status", ormschema.TextKey(32)).DefaultValue(""),
		required("goal_progress_phase", ormschema.TextKey(64)).DefaultValue(""),
		required("goal_progress_updated_at", ormschema.BigInt()).DefaultValue(0),
		required("result_message_id", ormschema.TextKey(96)).DefaultValue(""),
		required("completion_event_id", ormschema.TextKey(96)).DefaultValue(""),
		required("completion_event_seq", ormschema.BigInt()).DefaultValue(0),
		required("error_code", ormschema.TextKey(128)).DefaultValue(""),
		required("completed_at", ormschema.BigInt()).DefaultValue(0),
		required("agent_id", ormschema.TextKey(96)).DefaultValue(""),
		required("agent_external", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_present", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_protocol", ormschema.TextKey(64)).DefaultValue(""),
		required("external_execution_version", ormschema.TextKey(32)).DefaultValue(""),
		required("external_execution_status", ormschema.TextKey(32)).DefaultValue(""),
		required("external_execution_session_id", ormschema.TextKey(96)).DefaultValue(""),
		required("external_execution_claim_client_id", ormschema.TextKey(191)).DefaultValue(""),
		required("external_execution_attempt", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_last_event_seq", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_events_complete", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_details_available", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_stop_requested", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_stop_acknowledged", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_effect_state", ormschema.TextKey(32)).DefaultValue(""),
		required("external_execution_claimed_at", ormschema.BigInt()).DefaultValue(0),
		required("external_execution_updated_at", ormschema.BigInt()).DefaultValue(0),
		optional("request_hash", ormschema.TextKey(64)),
		optional("scheduled_plan_id", ormschema.TextKey(191)),
		optional("scheduler_run_id", ormschema.TextKey(191)),
		optional("scheduled_for", ormschema.BigInt()),
		optional("observation_hash", ormschema.TextKey(64)),
		required("occurrence", ormschema.BigInt()).DefaultValue(0),
		optional("last_task_id", ormschema.TextKey(96)),
		required("lease_owner", ormschema.TextKey(96)).DefaultValue(""),
		required("fencing_token", ormschema.BigInt()).DefaultValue(0),
		required("lease_expires_at", ormschema.BigInt()).DefaultValue(0),
		required("attempt", ormschema.BigInt()).DefaultValue(0),
		required("next_attempt_at", ormschema.BigInt()).DefaultValue(0),
		required("created_at", ormschema.BigInt()),
		required("updated_at", ormschema.BigInt()),
		required("payload_json", ormschema.LongText()),
	).PrimaryKey("id").Unique("record_kind", "owner_key", "task_id").Unique("record_kind", "owner_key", "source_conversation_id", "source_run_id", "request_hash")
	statement, _, err := table.Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	taskIndex, _, err := ormschema.NewIndex(d, "idx_agent_task_claim_v15", conversationTaskTable).Columns("record_kind", "runtime_id", "status", "created_at", "id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	followUpIndex, _, err := ormschema.NewIndex(d, "idx_agent_task_follow_up_claim_v15", conversationTaskTable).
		Columns("record_kind", "runtime_id", "status", "next_attempt_at", "lease_expires_at", "created_at", "id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	externalAgentIndex, _, err := ormschema.NewIndex(d, "idx_agent_task_external_agent_v15", conversationTaskTable).
		Columns("record_kind", "owner_key", "agent_id", "agent_external", "external_execution_present", "status", "external_execution_status", "created_at", "task_id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	return modulehost.SchemaMigration{Version: 15, Name: "agent_tasks", Statements: []string{statement, taskIndex, followUpIndex, externalAgentIndex}}, nil
}
