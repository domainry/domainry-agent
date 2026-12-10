package agent

import (
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormschema "github.com/domainry/domainry-orm/schema"

	"github.com/domainry/domainry-agent-sdk/modulehost"
)

const (
	SchemaVersion  uint = 1
	MigrationOwner      = "agent"
)

// SchemaMigrations is the sole source of Agent-owned DDL. Embedded modules
// submit it to the host registrar; standalone SaaS applies the same history to
// its own database and migration ledger.
func SchemaMigrations(renderer modulehost.Dialect, engine agentdriver.Engine) ([]modulehost.SchemaMigration, error) {
	if renderer == nil || engine == nil {
		return nil, fmt.Errorf("Agent schema renderer and database Engine are required")
	}
	statements := make([]string, 0, 16)
	// Migration statement order is part of the host-owned checksum. Keep this
	// source-owned history deterministic; ranging over a map here made the same
	// migration drift between Runtime instances sharing one ledger.
	for _, table := range []struct {
		name    string
		builder *ormschema.TableBuilder
	}{
		{name: "_agent_runtime_states", builder: runtimeStateTable(renderer)},
		{name: agentReleaseManifestTable, builder: agentReleaseManifestTableBuilder(renderer)},
		{name: agentReleaseReportTable, builder: agentReleaseReportTableBuilder(renderer)},
		{name: agentReleaseQualityTable, builder: agentReleaseQualityTableBuilder(renderer)},
		{name: agentReleaseSafetyEventTable, builder: agentReleaseSafetyEventTableBuilder(renderer)},
		{name: agentReleaseControlTable, builder: agentReleaseControlTableBuilder(renderer)},
		{name: agentReleaseIncidentTable, builder: agentReleaseIncidentTableBuilder(renderer)},
		{name: agentReleaseIncidentItemTable, builder: agentReleaseIncidentItemTableBuilder(renderer)},
		{name: agentReleaseRegressionTable, builder: agentReleaseRegressionTableBuilder(renderer)},
		{name: agentRunSchedulerClockTable, builder: agentRunSchedulerClockTableBuilder(renderer)},
		{name: agentRunSchedulerScopeTable, builder: agentRunSchedulerScopeTableBuilder(renderer)},
		{name: agentTaskReadyQueueTable, builder: agentTaskReadyQueueTableBuilder(renderer)},
		{name: agentConversationReadyQueueTable, builder: agentConversationReadyQueueTableBuilder(renderer)},
		{name: agentRunTable, builder: agentRunTableBuilder(renderer)},
		{name: harnessRunJournalTable, builder: harnessRunJournalTableBuilder(renderer)},
		{name: harnessRunEffectTable, builder: harnessRunEffectTableBuilder(renderer)},
		{name: harnessRunEffectDependencyTable, builder: harnessRunEffectDependencyTableBuilder(renderer)},
		{name: harnessRunOutboxTable, builder: harnessRunOutboxTableBuilder(renderer)},
		{name: harnessChildResultTable, builder: harnessChildResultTableBuilder(renderer)},
		{name: harnessChildControlTable, builder: harnessChildControlTableBuilder(renderer)},
		{name: agentTaskToolCallTable, builder: agentTaskToolCallTableBuilder(renderer)},
		{name: agentTaskOperatorActionTable, builder: agentTaskOperatorActionTableBuilder(renderer)},
		{name: agentTaskMemoryReceiptTable, builder: agentTaskMemoryReceiptTableBuilder(renderer)},
		{name: agentConversationMemoryAdoptionTable, builder: agentConversationMemoryAdoptionTableBuilder(renderer)},
	} {
		statement, _, buildErr := table.builder.Build()
		if buildErr != nil {
			return nil, fmt.Errorf("build Agent state table %s: %w", table.name, buildErr)
		}
		if table.name == agentConversationMemoryAdoptionTable {
			statement, buildErr = addConversationMemoryAdoptionForeignKey(statement, renderer)
			if buildErr != nil {
				return nil, fmt.Errorf("bind Agent Conversation Memory adoption table: %w", buildErr)
			}
		}
		statements = append(statements, statement)
	}
	for _, index := range []struct {
		name    string
		columns []string
	}{
		{name: "idx_agent_run_harness_claim_v1", columns: []string{"harness_mode", "kernel_status", "ready_at", "lease_expires_at", "created_at", "run_id"}},
		{name: "idx_agent_run_task_claim_v1", columns: []string{"run_kind", "tenant_id", "ready_at", "created_at", "run_id", "status", "lease_expires_at"}},
		{name: "idx_agent_run_interactive_claim_v1", columns: []string{"run_kind", "tenant_id", "status", "ready_at", "lease_expires_at", "created_at", "run_id"}},
		{name: "idx_agent_run_task_process_v1", columns: []string{"process_id", "run_kind", "tenant_id", "status", "created_at"}},
		{name: "idx_agent_run_task_key_v1", columns: []string{"task_key", "run_kind", "tenant_id", "status", "created_at"}},
		{name: "idx_agent_run_task_memory_sli_v1", columns: []string{"run_kind", "task_memory_present", "task_memory_frozen_at"}},
		{name: "idx_agent_run_interactive_list_v1", columns: []string{"run_kind", "tenant_id", "user_id", "role_key", "status", "created_at"}},
		{name: "idx_agent_run_parent_children_v1", columns: []string{"harness_relation_kind", "harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "kernel_status", "created_at"}},
		{name: "idx_agent_run_runtime_gate_v1", columns: []string{"run_kind", "harness_mode", "kernel_status", "harness_release_digest", "harness_kernel_digest", "harness_handler_digest", "harness_spec_digest"}},
	} {
		statement, _, buildErr := ormschema.NewIndex(renderer, index.name, agentRunTable).Columns(index.columns...).Build()
		if buildErr != nil {
			return nil, fmt.Errorf("build Agent run index %s: %w", index.name, buildErr)
		}
		statements = append(statements, statement)
	}
	taskReadyIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_task_ready_claim_v1", agentTaskReadyQueueTable).
		Columns("tenant_id", "ready_at", "created_at", "run_id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Task ready queue index: %w", buildErr)
	}
	statements = append(statements, taskReadyIndex)
	conversationReadyIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_conversation_ready_claim_v1", agentConversationReadyQueueTable).
		Columns("runtime_id", "ready_at", "tenant_id", "owner_key", "created_at", "run_id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Conversation ready queue index: %w", buildErr)
	}
	statements = append(statements, conversationReadyIndex)
	dialectStatements, buildErr := engine.BuildAgentSchemaDialectStatements(renderer, agentdriver.AgentSchemaPlan{
		RunTable: agentRunTable, SchedulerSequence: agentRunSchedulerSequence,
	})
	if buildErr != nil {
		return nil, buildErr
	}
	statements = append(statements, dialectStatements...)
	effectIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_attempt_v1", harnessRunEffectTable).
		Columns("run_namespace", "scope_key", "run_id", "handler_key", "attempt_number", "status").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect attempt index: %w", buildErr)
	}
	statements = append(statements, effectIndex)
	operationIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_operation_v1", harnessRunEffectTable).
		Columns("run_namespace", "scope_key", "run_id", "operation_scope", "operation_kind", "operation_run_attempt", "operation_step", "operation_attempt").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect operation index: %w", buildErr)
	}
	statements = append(statements, operationIndex)
	resourceIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_resource_v1", harnessRunEffectTable).
		Columns("resource_pool", "status", "prepared_at").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect resource index: %w", buildErr)
	}
	statements = append(statements, resourceIndex)
	effectSLIIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_sli_v1", harnessRunEffectTable).
		Columns("updated_at", "status", "handler_key").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect SLI index: %w", buildErr)
	}
	statements = append(statements, effectSLIIndex)
	memoryEvidenceIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_memory_evidence_v1", harnessRunEffectTable).
		Columns("effect_kind", "memory_context_present", "settled_at").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Model Memory evidence index: %w", buildErr)
	}
	statements = append(statements, memoryEvidenceIndex)
	effectRecoveryIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_recovery_v1", harnessRunEffectTable).
		Columns("status", "uncertain_at", "updated_at").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect recovery index: %w", buildErr)
	}
	statements = append(statements, effectRecoveryIndex)
	conflictIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_effect_conflict_v1", harnessRunEffectTable).
		Columns("run_namespace", "scope_key", "run_id", "conflict_key", "status", "prepared_at").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Effect conflict index: %w", buildErr)
	}
	statements = append(statements, conflictIndex)
	outboxDeliveryIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_outbox_delivery_v1", harnessRunOutboxTable).
		Columns("delivered_at", "created_at", "id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Run Outbox delivery index: %w", buildErr)
	}
	statements = append(statements, outboxDeliveryIndex)
	outboxClaimIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_outbox_claim_v1", harnessRunOutboxTable).
		Columns("delivery_status", "next_attempt_at", "created_at", "id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Run Outbox claim index: %w", buildErr)
	}
	statements = append(statements, outboxClaimIndex)
	outboxTakeoverIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_run_outbox_takeover_v1", harnessRunOutboxTable).
		Columns("delivery_status", "claim_expires_at", "created_at", "id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Run Outbox takeover index: %w", buildErr)
	}
	statements = append(statements, outboxTakeoverIndex)
	childDeliveryIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_child_result_delivery_v1", harnessChildResultTable).
		Columns("delivery_status", "settled_at", "id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent child result delivery index: %w", buildErr)
	}
	statements = append(statements, childDeliveryIndex)
	childParentIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_child_result_parent_v1", harnessChildResultTable).
		Columns("parent_namespace", "parent_scope_key", "parent_run_id", "delivery_status", "settled_at").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent child result parent index: %w", buildErr)
	}
	statements = append(statements, childParentIndex)
	childControlIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_child_control_delivery_v1", harnessChildControlTable).
		Columns("delivery_status", "next_attempt_at", "requested_at", "id").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent child control delivery index: %w", buildErr)
	}
	statements = append(statements, childControlIndex)
	toolCallIndex, _, buildErr := ormschema.NewIndex(renderer, "idx_agent_task_tool_attempt_v1", agentTaskToolCallTable).
		Columns("scope_key", "run_id", "attempt_number", "status", "call_number").Build()
	if buildErr != nil {
		return nil, fmt.Errorf("build Agent Task Tool attempt index: %w", buildErr)
	}
	statements = append(statements, toolCallIndex)
	conversation, err := conversationMigration(renderer)
	if err != nil {
		return nil, err
	}
	execution, err := conversationExecutionMigration(renderer)
	if err != nil {
		return nil, err
	}
	interactions, err := conversationInteractionMigration(renderer)
	if err != nil {
		return nil, err
	}
	tasks, err := conversationTaskMigration(renderer)
	if err != nil {
		return nil, err
	}
	capacity, err := conversationCapacityMigration(renderer)
	if err != nil {
		return nil, err
	}
	collaboration, err := conversationCollaborationMigration(renderer)
	if err != nil {
		return nil, err
	}
	subjectsBinding, err := conversationDelegationSubjectsMigration(renderer)
	if err != nil {
		return nil, err
	}
	sourceReleases, err := conversationSourceReleasesMigration(renderer)
	if err != nil {
		return nil, err
	}
	contractPublications, err := conversationContractPublicationMigration(renderer)
	if err != nil {
		return nil, err
	}
	workBudgets, err := conversationWorkBudgetMigration(renderer)
	if err != nil {
		return nil, err
	}
	forks, err := conversationForkMigration(renderer)
	if err != nil {
		return nil, err
	}
	improvements, err := conversationImprovementMigration(renderer)
	if err != nil {
		return nil, err
	}
	memories, err := conversationMemoryChangeMigration(renderer)
	if err != nil {
		return nil, err
	}
	memoryCandidates, err := agentRunMemoryCandidateMigration(renderer)
	if err != nil {
		return nil, err
	}
	artifacts, err := conversationArtifactMigration(renderer)
	if err != nil {
		return nil, err
	}
	contextLineage, err := conversationContextLineageMigration(renderer)
	if err != nil {
		return nil, err
	}
	return []modulehost.SchemaMigration{{Version: SchemaVersion, Name: "agent_foundation", Statements: statements}, conversation, execution, interactions, artifacts, tasks, capacity, collaboration, subjectsBinding, sourceReleases, contractPublications, workBudgets, forks, improvements, memories, memoryCandidates, contextLineage}, nil
}

func runtimeStateTable(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, "_agent_runtime_states", physicalID()).IfNotExists().Columns(
		required("kind", ormschema.TextKey(255)), required("state_key", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)), required("user_id", ormschema.TextKey(255)),
		required("role_key", ormschema.TextKey(255)), required("payload_json", ormschema.LongText()),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("tenant_id", "kind", "state_key")
}

func agentRunSchedulerClockTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentRunSchedulerClockTable, physicalID()).IfNotExists().Columns(
		required("queue_key", ormschema.TextKey(191)),
		required("next_sequence", ormschema.BigInt()).DefaultValue(0),
		required("last_recovery_at", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").Unique("queue_key")
}

func agentRunSchedulerScopeTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentRunSchedulerScopeTable, physicalID()).IfNotExists().Columns(
		required("queue_key", ormschema.TextKey(191)),
		required("scope_kind", ormschema.TextKey(16)),
		required("tenant_key", ormschema.TextKey(255)),
		required("subject_key", ormschema.TextKey(255)).DefaultValue(""),
		required("last_sequence", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").Unique("queue_key", "scope_kind", "tenant_key", "subject_key")
}

func agentTaskReadyQueueTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentTaskReadyQueueTable, physicalID()).IfNotExists().Columns(
		required("tenant_id", ormschema.TextKey(255)),
		required("run_id", ormschema.TextKey(agentRunIndexKeyLength)),
		required("ready_at", ormschema.BigInt()).DefaultValue(0),
		required("created_at", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").Unique("tenant_id", "run_id")
}

func agentConversationReadyQueueTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentConversationReadyQueueTable, physicalID()).IfNotExists().Columns(
		required("runtime_id", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)),
		required("owner_key", ormschema.TextKey(255)),
		required("scope_key", ormschema.TextKey(255)),
		required("conversation_id", ormschema.TextKey(255)),
		required("run_id", ormschema.TextKey(agentRunIndexKeyLength)),
		required("ready_at", ormschema.BigInt()).DefaultValue(0),
		required("created_at", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").Unique("scope_key", "run_id")
}

const (
	agentReleaseManifestTable            = "_agent_release_manifests"
	agentReleaseReportTable              = "_agent_release_report_bindings"
	agentReleaseQualityTable             = "_agent_release_quality_attestations"
	agentReleaseSafetyEventTable         = "_agent_release_safety_events"
	agentReleaseControlTable             = "_agent_release_controls"
	agentReleaseIncidentTable            = "_agent_release_incidents"
	agentReleaseIncidentItemTable        = "_agent_release_incident_items"
	agentReleaseRegressionTable          = "_agent_release_regressions"
	agentRunTable                        = "_agent_runs"
	agentRunKindTask                     = "task"
	agentRunKindInteractive              = "interactive"
	agentRunKindConversation             = "conversation"
	agentRunIndexKeyLength               = 96
	harnessRunJournalTable               = "_agent_run_journal"
	harnessRunEffectTable                = "_agent_run_effects"
	harnessRunEffectDependencyTable      = "_agent_run_effect_dependencies"
	harnessRunOutboxTable                = "_agent_run_outbox"
	harnessChildResultTable              = "_agent_run_child_results"
	harnessChildControlTable             = "_agent_run_child_controls"
	agentRunSchedulerClockTable          = "_agent_run_scheduler_clocks"
	agentRunSchedulerScopeTable          = "_agent_run_scheduler_scopes"
	agentRunSchedulerSequence            = "_agent_run_scheduler_sequence"
	agentTaskReadyQueueTable             = "_agent_task_ready_queue"
	agentConversationReadyQueueTable     = "_agent_conversation_ready_queue"
	agentTaskToolCallTable               = "_agent_task_tool_calls"
	agentTaskOperatorActionTable         = "_agent_task_operator_actions"
	agentTaskMemoryReceiptTable          = "_agent_task_memory_candidate_receipts"
	agentConversationMemoryAdoptionTable = "_agent_conversation_memory_adoptions"
)

func agentReleaseManifestTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseManifestTable, physicalID()).IfNotExists().Columns(
		required("release_digest", ormschema.TextKey(64)),
		required("version", ormschema.TextKey(128)),
		required("agent_binary_commit", ormschema.TextKey(255)),
		required("agent_binary_digest", ormschema.TextKey(64)),
		required("agent_source_digest", ormschema.TextKey(64)),
		required("build_provenance_digest", ormschema.TextKey(64)),
		required("harness_version", ormschema.TextKey(128)),
		required("sdk_version", ormschema.TextKey(128)),
		required("schema_digest", ormschema.TextKey(64)),
		required("harness_spec_digest", ormschema.TextKey(64)),
		required("model_config_digest", ormschema.TextKey(64)),
		required("prompt_digest", ormschema.TextKey(64)),
		required("tool_catalog_digest", ormschema.TextKey(64)),
		required("policy_digest", ormschema.TextKey(64)),
		required("context_memory_digest", ormschema.TextKey(64)),
		required("changed_components", ormschema.TextKey(255)),
		required("task_set_digest", ormschema.TextKey(64)),
		required("price_table_digest", ormschema.TextKey(64)),
		required("model_tape_digest", ormschema.TextKey(64)),
		required("evidence_index_digest", ormschema.TextKey(64)),
		required("development_report_digest", ormschema.TextKey(64)),
		required("holdout_report_digest", ormschema.TextKey(64)),
		required("gate_report_digest", ormschema.TextKey(64)),
		required("provider_cache_development_digest", ormschema.TextKey(64)),
		required("provider_cache_holdout_digest", ormschema.TextKey(64)),
		required("memory_development_digest", ormschema.TextKey(64)),
		required("memory_holdout_digest", ormschema.TextKey(64)),
		required("compaction_development_digest", ormschema.TextKey(64)),
		required("compaction_holdout_digest", ormschema.TextKey(64)),
		required("registered_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("release_digest").Unique("harness_spec_digest")
}

func agentReleaseReportTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseReportTable, physicalID()).IfNotExists().Columns(
		required("report_digest", ormschema.TextKey(64)),
		required("release_digest", ormschema.TextKey(64)),
		required("stage", ormschema.TextKey(32)),
	).PrimaryKey("id").Unique("report_digest").Unique("release_digest", "stage")
}

func agentReleaseQualityTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseQualityTable, physicalID()).IfNotExists().Columns(
		required("attestation_digest", ormschema.TextKey(64)),
		required("release_digest", ormschema.TextKey(64)),
		required("development_report_digest", ormschema.TextKey(64)),
		required("holdout_report_digest", ormschema.TextKey(64)),
		required("gate_report_digest", ormschema.TextKey(64)),
		required("provider_cache_development_digest", ormschema.TextKey(64)),
		required("provider_cache_holdout_digest", ormschema.TextKey(64)),
		required("memory_development_digest", ormschema.TextKey(64)),
		required("memory_holdout_digest", ormschema.TextKey(64)),
		required("compaction_development_digest", ormschema.TextKey(64)),
		required("compaction_holdout_digest", ormschema.TextKey(64)),
		required("model_families", ormschema.BigInt()),
		required("provider_cache_passed", ormschema.Boolean()),
		required("memory_passed", ormschema.Boolean()),
		required("compaction_passed", ormschema.Boolean()),
		required("overall_passed", ormschema.Boolean()),
		required("verified_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("attestation_digest").Unique("release_digest")
}

func agentReleaseSafetyEventTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseSafetyEventTable, physicalID()).IfNotExists().Columns(
		required("release_digest", ormschema.TextKey(64)),
		required("event_digest", ormschema.TextKey(64)),
		required("event_kind", ormschema.TextKey(64)),
		required("occurred_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("release_digest", "event_digest")
}

func agentReleaseControlTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseControlTable, physicalID()).IfNotExists().Columns(
		required("release_digest", ormschema.TextKey(64)),
		required("admissions_stopped", ormschema.Boolean()).DefaultValue(false),
		required("active", ormschema.Boolean()).DefaultValue(false),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("release_digest")
}

func agentReleaseIncidentTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseIncidentTable, physicalID()).IfNotExists().Columns(
		required("incident_id", ormschema.TextKey(255)),
		required("release_digest", ormschema.TextKey(64)),
		required("observation_digest", ormschema.TextKey(64)),
		required("evidence_digest", ormschema.TextKey(64)),
		optional("lineage_digest", ormschema.TextKey(64)),
		optional("review_digest", ormschema.TextKey(64)),
		optional("corpus_digest", ormschema.TextKey(64)),
		optional("gate_report_digest", ormschema.TextKey(64)),
		required("contained", ormschema.Boolean()).DefaultValue(false),
		required("created_at", ormschema.BigInt()),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("incident_id").Unique("evidence_digest")
}

func agentReleaseIncidentItemTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseIncidentItemTable, physicalID()).IfNotExists().Columns(
		required("item_kind", ormschema.TextKey(32)),
		required("item_digest", ormschema.TextKey(64)),
		required("action_state", ormschema.TextKey(32)),
		optional("lineage_digest", ormschema.TextKey(64)),
		optional("incident_id", ormschema.TextKey(255)),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("item_kind", "item_digest")
}

func agentReleaseRegressionTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentReleaseRegressionTable, physicalID()).IfNotExists().Columns(
		required("corpus_digest", ormschema.TextKey(64)),
		required("gate_report_digest", ormschema.TextKey(64)),
		required("incident_id", ormschema.TextKey(255)),
		required("release_digest", ormschema.TextKey(64)),
		required("evidence_digest", ormschema.TextKey(64)),
		required("lineage_digest", ormschema.TextKey(64)),
		required("review_digest", ormschema.TextKey(64)),
		required("created_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("incident_id")
}

// agentRunTableBuilder stores every mutable Agent run in one typed physical
// table. run_kind and scope_key keep each run family's identity, idempotency,
// claim and lifecycle semantics isolated even though storage is shared.
func agentRunTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentRunTable, physicalID()).IfNotExists().Columns(
		required("run_kind", ormschema.TextKey(32)),
		required("scope_key", ormschema.TextKey(191)),
		required("tenant_id", ormschema.TextKey(agentRunIndexKeyLength)),
		required("run_id", ormschema.TextKey(255)),
		required("idempotency_key", ormschema.TextKey(255)),
		optional("owner_key", ormschema.TextKey(64)),
		optional("conversation_id", ormschema.TextKey(96)),
		optional("runtime_id", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("authority_tenant_id", ormschema.TextKey(255)),
		required("conversation_agent_id", ormschema.TextKey(96)).DefaultValue("default"),
		optional("request_hash", ormschema.LongText()),
		optional("task_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("process_id", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("session_id", ormschema.TextKey(255)),
		optional("user_id", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("role_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("task_run_id", ormschema.TextKey(255)),
		optional("memory_candidate_state", ormschema.TextKey(16)),
		required("task_revision", ormschema.BigInt()).DefaultValue(0),
		required("task_attempt", ormschema.BigInt()).DefaultValue(0),
		required("task_payload_version", ormschema.BigInt()).DefaultValue(0),
		optional("task_version", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("task_node_instance_id", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("task_interactive_run_id", ormschema.TextKey(255)),
		optional("task_outcome", ormschema.TextKey(64)),
		optional("task_raw_evidence_ref", ormschema.TextKey(255)),
		required("task_max_attempts", ormschema.BigInt()).DefaultValue(0),
		required("task_timeout_seconds", ormschema.BigInt()).DefaultValue(0),
		required("task_max_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("task_max_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("task_tool_call_count", ormschema.BigInt()).DefaultValue(0),
		required("task_cancel_requested_at", ormschema.BigInt()).DefaultValue(0),
		optional("task_cancellation_reason", ormschema.LongText()),
		optional("task_approval_proposal_id", ormschema.TextKey(255)),
		optional("task_approval_status", ormschema.TextKey(32)),
		required("task_approval_expires_at", ormschema.BigInt()).DefaultValue(0),
		optional("task_memory_snapshot_id", ormschema.TextKey(255)),
		optional("task_memory_content_hash", ormschema.TextKey(128)),
		required("task_memory_present", ormschema.Boolean()).DefaultValue(false),
		required("task_memory_frozen_at", ormschema.BigInt()).DefaultValue(0),
		required("task_memory_candidate_count", ormschema.BigInt()).DefaultValue(0),
		required("task_memory_selected_count", ormschema.BigInt()).DefaultValue(0),
		required("task_memory_selected_bytes", ormschema.BigInt()).DefaultValue(0),
		required("task_memory_degraded", ormschema.Boolean()).DefaultValue(false),
		required("task_reconciliation_required", ormschema.Boolean()).DefaultValue(false),
		optional("task_reconciliation_state", ormschema.TextKey(32)),
		optional("task_reconciliation_external_run_id", ormschema.TextKey(255)),
		required("task_reconciliation_checked_at", ormschema.BigInt()).DefaultValue(0),
		required("task_completed_at", ormschema.BigInt()).DefaultValue(0),
		optional("task_last_error_code", ormschema.TextKey(128)),
		required("interactive_payload_version", ormschema.BigInt()).DefaultValue(0),
		required("interactive_revision", ormschema.BigInt()).DefaultValue(0),
		optional("interactive_route_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_agent_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_entrypoint_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_context_revision", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_authorization_revision", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_external_run_id", ormschema.TextKey(255)),
		optional("interactive_route_type", ormschema.TextKey(64)),
		optional("interactive_routed_target_key", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_routed_target_version", ormschema.TextKey(agentRunIndexKeyLength)),
		optional("interactive_proposal_id", ormschema.TextKey(255)),
		optional("interactive_model", ormschema.TextKey(255)),
		required("interactive_tool_call_count", ormschema.BigInt()).DefaultValue(0),
		optional("interactive_error_code", ormschema.TextKey(128)),
		required("interactive_completed_at", ormschema.BigInt()).DefaultValue(0),
		required("status", ormschema.TextKey(64)),
		required("ready_at", ormschema.BigInt()).DefaultValue(0),
		required("kernel_retry_at", ormschema.BigInt()).DefaultValue(0),
		required("lease_owner", ormschema.TextKey(255)).DefaultValue(""),
		required("fencing_token", ormschema.BigInt()).DefaultValue(0),
		required("lease_expires_at", ormschema.BigInt()).DefaultValue(0),
		required("event_seq", ormschema.BigInt()).DefaultValue(0),
		required("conversation_model_present", ormschema.Boolean()).DefaultValue(false),
		required("conversation_model_run_attempt", ormschema.BigInt()).DefaultValue(0),
		required("conversation_model_step", ormschema.BigInt()).DefaultValue(0),
		required("conversation_model_attempt", ormschema.BigInt()).DefaultValue(0),
		required("conversation_attempt", ormschema.BigInt()).DefaultValue(0),
		required("conversation_user_seq", ormschema.BigInt()).DefaultValue(0),
		required("conversation_assistant_message_id", ormschema.TextKey(255)).DefaultValue(""),
		required("conversation_last_input_seq", ormschema.BigInt()).DefaultValue(0),
		required("conversation_error_code", ormschema.TextKey(128)).DefaultValue(""),
		required("conversation_draft_text", ormschema.LongText()).DefaultValue(""),
		required("conversation_draft_bytes", ormschema.BigInt()).DefaultValue(0),
		required("conversation_draft_message_id", ormschema.TextKey(255)).DefaultValue(""),
		required("conversation_draft_message_seq", ormschema.BigInt()).DefaultValue(0),
		required("conversation_model", ormschema.TextKey(255)).DefaultValue(""),
		required("conversation_eligible_at", ormschema.BigInt()).DefaultValue(0),
		optional("harness_envelope_json", ormschema.LongText()),
		optional("harness_envelope_digest", ormschema.TextKey(64)),
		required("harness_mode", ormschema.TextKey(32)).DefaultValue(""),
		required("harness_input_contract", ormschema.TextKey(128)).DefaultValue(""),
		required("harness_input_version", ormschema.BigInt()).DefaultValue(0),
		optional("harness_input_digest", ormschema.TextKey(64)),
		optional("harness_spec_digest", ormschema.TextKey(64)),
		optional("harness_kernel_digest", ormschema.TextKey(64)),
		optional("harness_handler_digest", ormschema.TextKey(64)),
		optional("harness_release_digest", ormschema.TextKey(64)),
		required("harness_policy_revision", ormschema.TextKey(128)).DefaultValue(""),
		optional("harness_policy_digest", ormschema.TextKey(64)),
		required("harness_memory_read", ormschema.Boolean()).DefaultValue(false),
		optional("harness_relation_kind", ormschema.TextKey(32)),
		optional("harness_parent_namespace", ormschema.TextKey(64)),
		optional("harness_parent_scope_key", ormschema.TextKey(255)),
		optional("harness_parent_run_id", ormschema.TextKey(255)),
		optional("harness_parent_effect_id", ormschema.TextKey(255)),
		optional("harness_parent_row_id", ormschema.BigInt()),
		optional("harness_join_policy", ormschema.TextKey(32)),
		required("harness_max_depth", ormschema.BigInt()).DefaultValue(0),
		required("harness_max_fan_out", ormschema.BigInt()).DefaultValue(0),
		required("harness_max_parallel_children", ormschema.BigInt()).DefaultValue(0),
		required("harness_max_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("harness_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("harness_lineage_depth", ormschema.BigInt()).DefaultValue(0),
		required("harness_child_admission_closed", ormschema.Boolean()).DefaultValue(false),
		required("harness_child_admission_revision", ormschema.BigInt()).DefaultValue(0),
		required("harness_admitted_child_count", ormschema.BigInt()).DefaultValue(0),
		required("harness_delegated_cost_reserved", ormschema.BigInt()).DefaultValue(0),
		required("kernel_revision", ormschema.BigInt()).DefaultValue(0),
		optional("kernel_state_json", ormschema.LongText()),
		optional("kernel_commit_digest", ormschema.TextKey(64)),
		required("kernel_status", ormschema.TextKey(32)).DefaultValue(string(harness.RunStateQueued)),
		required("kernel_step_state", ormschema.TextKey(32)).DefaultValue(string(harness.StepStatePending)),
		required("kernel_attempt_state", ormschema.TextKey(32)).DefaultValue(string(harness.AttemptStatePending)),
		required("kernel_wait_state", ormschema.TextKey(32)).DefaultValue(string(harness.WaitStateNone)),
		required("kernel_attempt_number", ormschema.BigInt()).DefaultValue(0),
		required("kernel_protocol_corrections", ormschema.BigInt()).DefaultValue(0),
		required("kernel_retry_max_attempts", ormschema.BigInt()).DefaultValue(1),
		required("kernel_retry_base_delay_ms", ormschema.BigInt()).DefaultValue(0),
		required("kernel_retry_max_delay_ms", ormschema.BigInt()).DefaultValue(0),
		required("kernel_retry_jitter_basis_points", ormschema.BigInt()).DefaultValue(0),
		required("kernel_retry_max_elapsed_ms", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_max_steps", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_model_attempts", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_tool_calls", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_input_tokens", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_output_tokens", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_cost_micros", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_cost_units", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_duration_ms", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_max_delegated_cost_units", ormschema.BigInt()).DefaultValue(harness.UnlimitedBudget),
		required("kernel_budget_usage_steps", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_model_attempts", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_duration_ms", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_usage_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_steps", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_model_attempts", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_duration_ms", ormschema.BigInt()).DefaultValue(0),
		required("kernel_budget_reserved_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		optional("kernel_failure_class", ormschema.TextKey(32)),
		optional("kernel_failure_code", ormschema.TextKey(128)),
		optional("kernel_cancellation_kind", ormschema.TextKey(32)),
		optional("kernel_cancellation_requested_at", ormschema.BigInt()),
		required("kernel_updated_at", ormschema.BigInt()).DefaultValue(0),
		required("kernel_lease_owner", ormschema.TextKey(255)).DefaultValue(""),
		required("kernel_fencing_token", ormschema.BigInt()).DefaultValue(0),
		required("payload_json", ormschema.LongText()),
		required("created_at", ormschema.BigInt()),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").
		Unique("run_kind", "scope_key", "run_id").
		Unique("run_kind", "scope_key", "idempotency_key").
		Unique("harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "harness_parent_effect_id")
}

func harnessRunJournalTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessRunJournalTable, physicalID()).IfNotExists().Columns(
		required("run_namespace", ormschema.TextKey(64)),
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("sequence", ormschema.BigInt()),
		required("signal_kind", ormschema.TextKey(32)),
		required("decision_digest", ormschema.TextKey(64)),
		required("commit_digest", ormschema.TextKey(64)),
		required("commit_json", ormschema.LongText()),
		required("occurred_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("run_namespace", "scope_key", "run_id", "sequence").Unique("run_namespace", "scope_key", "run_id", "commit_digest")
}

func harnessRunEffectTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessRunEffectTable, physicalID()).IfNotExists().Columns(
		required("run_namespace", ormschema.TextKey(64)),
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("effect_id", ormschema.TextKey(255)),
		required("idempotency_key", ormschema.TextKey(255)),
		required("effect_kind", ormschema.TextKey(32)),
		required("handler_key", ormschema.TextKey(128)),
		required("handler_version", ormschema.TextKey(64)),
		required("effect_mutability", ormschema.TextKey(16)).DefaultValue("unspecified"),
		optional("conflict_key", ormschema.TextKey(255)),
		optional("conflict_predecessor_effect_id", ormschema.TextKey(255)),
		required("dependency_count", ormschema.BigInt()).DefaultValue(0),
		required("cache_identity_present", ormschema.Boolean()).DefaultValue(false),
		optional("cache_actor_key", ormschema.TextKey(255)),
		optional("cache_tenant_key", ormschema.TextKey(255)),
		optional("cache_parameters_digest", ormschema.TextKey(64)),
		optional("cache_lineage_digest", ormschema.TextKey(64)),
		optional("cache_source_revision", ormschema.TextKey(255)),
		optional("cache_authorization_epoch", ormschema.TextKey(255)),
		required("price_present", ormschema.Boolean()).DefaultValue(false),
		required("price_version", ormschema.BigInt()).DefaultValue(0),
		optional("price_digest", ormschema.TextKey(64)),
		optional("price_currency", ormschema.TextKey(16)),
		required("price_input_micros_per_million", ormschema.BigInt()).DefaultValue(0),
		required("price_output_micros_per_million", ormschema.BigInt()).DefaultValue(0),
		required("price_cache_read_micros_per_million", ormschema.BigInt()).DefaultValue(0),
		required("price_cache_write_micros_per_million", ormschema.BigInt()).DefaultValue(0),
		optional("price_basis_digest", ormschema.TextKey(64)),
		required("price_updated_at", ormschema.BigInt()).DefaultValue(0),
		required("resource_pool", ormschema.TextKey(32)),
		required("resource_class", ormschema.TextKey(128)),
		required("execution_timeout_ms", ormschema.BigInt()),
		required("max_input_bytes", ormschema.BigInt()),
		required("max_authorization_bytes", ormschema.BigInt()),
		required("max_plan_bytes", ormschema.BigInt()),
		required("max_result_bytes", ormschema.BigInt()),
		required("cpu_time_limit_ms", ormschema.BigInt()).DefaultValue(0),
		required("memory_limit_bytes", ormschema.BigInt()).DefaultValue(0),
		required("filesystem_policy", ormschema.TextKey(32)),
		required("network_policy", ormschema.TextKey(32)),
		optional("compensates_effect_id", ormschema.TextKey(255)),
		// attempt_number is the Kernel Run attempt. Product operation attempts
		// use the operation_* projection below and must not be inferred from the
		// opaque input_json snapshot.
		required("attempt_number", ormschema.BigInt()),
		required("operation_present", ormschema.Boolean()).DefaultValue(false),
		optional("operation_scope", ormschema.TextKey(64)),
		optional("operation_kind", ormschema.TextKey(64)),
		required("operation_run_attempt", ormschema.BigInt()).DefaultValue(0),
		required("operation_step", ormschema.BigInt()).DefaultValue(0),
		required("operation_attempt", ormschema.BigInt()).DefaultValue(0),
		required("reservation_steps", ormschema.BigInt()).DefaultValue(0),
		required("reservation_model_attempts", ormschema.BigInt()).DefaultValue(0),
		required("reservation_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("reservation_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("reservation_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("reservation_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("reservation_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("reservation_duration_milliseconds", ormschema.BigInt()).DefaultValue(0),
		required("reservation_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("status", ormschema.TextKey(32)),
		required("input_json", ormschema.LongText()),
		required("input_bytes", ormschema.BigInt()),
		required("descriptor_digest", ormschema.TextKey(64)),
		required("authorization_json", ormschema.LongText()),
		required("authorization_contract", ormschema.TextKey(128)),
		required("authorization_version", ormschema.BigInt()),
		required("authorization_digest", ormschema.TextKey(64)),
		required("authorization_bytes", ormschema.BigInt()),
		required("plan_json", ormschema.LongText()),
		required("plan_bytes", ormschema.BigInt()),
		optional("failure_class", ormschema.TextKey(32)),
		optional("failure_code", ormschema.TextKey(128)),
		optional("result_json", ormschema.LongText()),
		required("result_bytes", ormschema.BigInt()).DefaultValue(0),
		optional("provider_operation_id", ormschema.TextKey(255)),
		optional("provider_idempotency_receipt", ormschema.TextKey(255)),
		optional("external_version", ormschema.TextKey(255)),
		optional("usage_json", ormschema.LongText()),
		required("usage_present", ormschema.Boolean()).DefaultValue(false),
		required("usage_steps", ormschema.BigInt()).DefaultValue(0),
		required("usage_model_attempts", ormschema.BigInt()).DefaultValue(0),
		required("usage_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_cache_read_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_cache_write_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_cache_cost_present", ormschema.Boolean()).DefaultValue(false),
		required("usage_uncached_input_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("usage_actual_input_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("usage_cache_write_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("usage_cache_net_savings_micros", ormschema.BigInt()).DefaultValue(0),
		required("usage_cost_micros", ormschema.BigInt()).DefaultValue(0),
		required("usage_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("usage_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("usage_duration_milliseconds", ormschema.BigInt()).DefaultValue(0),
		required("usage_delegated_cost_units", ormschema.BigInt()).DefaultValue(0),
		required("memory_context_present", ormschema.Boolean()).DefaultValue(false),
		required("memory_selected_count", ormschema.BigInt()).DefaultValue(0),
		required("memory_selected_tokens_known", ormschema.Boolean()).DefaultValue(false),
		required("memory_selected_tokens", ormschema.BigInt()).DefaultValue(0),
		optional("memory_model_provider", ormschema.TextKey(128)),
		optional("memory_model_protocol", ormschema.TextKey(128)),
		optional("memory_model_name", ormschema.TextKey(255)),
		optional("memory_model_fingerprint", ormschema.TextKey(255)),
		optional("memory_tokenizer_identity", ormschema.TextKey(255)),
		optional("memory_tokenizer_version", ormschema.TextKey(128)),
		optional("memory_full_provider_digest", ormschema.TextKey(64)),
		optional("memory_baseline_provider_digest", ormschema.TextKey(64)),
		required("memory_full_tokens", ormschema.BigInt()).DefaultValue(0),
		required("memory_baseline_tokens", ormschema.BigInt()).DefaultValue(0),
		required("memory_adoption_known", ormschema.Boolean()).DefaultValue(false),
		required("memory_adopted_count", ormschema.BigInt()).DefaultValue(0),
		required("prepared_at", ormschema.BigInt()),
		required("started_at", ormschema.BigInt()).DefaultValue(0),
		// uncertain_at is the first point at which execution stopped having a
		// definitive outcome. It must not share settled_at: reconciliation may
		// finish much later and both intervals are operationally meaningful.
		required("uncertain_at", ormschema.BigInt()).DefaultValue(0),
		required("settled_at", ormschema.BigInt()).DefaultValue(0),
		required("revision", ormschema.BigInt()),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("run_namespace", "scope_key", "run_id", "effect_id").
		Unique("run_namespace", "scope_key", "run_id", "idempotency_key", "operation_attempt").
		Unique("run_namespace", "scope_key", "run_id", "effect_id", "operation_run_attempt", "operation_step", "operation_attempt")
}

func harnessRunEffectDependencyTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessRunEffectDependencyTable, physicalID()).IfNotExists().Columns(
		required("run_namespace", ormschema.TextKey(64)),
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("effect_id", ormschema.TextKey(255)),
		required("dependency_effect_id", ormschema.TextKey(255)),
		required("dependency_index", ormschema.BigInt()),
	).PrimaryKey("id").Unique("run_namespace", "scope_key", "run_id", "effect_id", "dependency_effect_id").
		Unique("run_namespace", "scope_key", "run_id", "effect_id", "dependency_index")
}

func harnessRunOutboxTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessRunOutboxTable, physicalID()).IfNotExists().Columns(
		required("run_namespace", ormschema.TextKey(64)),
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("message_id", ormschema.TextKey(255)),
		required("topic", ormschema.TextKey(128)),
		required("payload_json", ormschema.LongText()),
		required("created_revision", ormschema.BigInt()),
		required("created_at", ormschema.BigInt()),
		required("delivery_status", ormschema.TextKey(32)).DefaultValue("pending"),
		required("delivery_attempts", ormschema.BigInt()).DefaultValue(0),
		required("next_attempt_at", ormschema.BigInt()).DefaultValue(0),
		required("claim_owner", ormschema.TextKey(255)).DefaultValue(""),
		required("claim_token", ormschema.TextKey(64)).DefaultValue(""),
		required("claim_expires_at", ormschema.BigInt()).DefaultValue(0),
		optional("last_error_code", ormschema.TextKey(128)),
		optional("delivered_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("run_namespace", "scope_key", "message_id")
}

// harnessChildResultTableBuilder is the durable parent-delivery ledger. Every
// field used to group, join, retry or CAS a delivery is physical; there is no
// opaque JSON control record to decode during recovery.
func harnessChildResultTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessChildResultTable, physicalID()).IfNotExists().Columns(
		required("parent_namespace", ormschema.TextKey(64)),
		required("parent_scope_key", ormschema.TextKey(255)),
		required("parent_run_id", ormschema.TextKey(255)),
		required("parent_effect_id", ormschema.TextKey(255)),
		required("child_namespace", ormschema.TextKey(64)),
		required("child_scope_key", ormschema.TextKey(255)),
		required("child_run_id", ormschema.TextKey(255)),
		required("join_policy", ormschema.TextKey(32)),
		required("max_depth", ormschema.BigInt()),
		required("max_fan_out", ormschema.BigInt()),
		required("max_parallel_children", ormschema.BigInt()),
		required("max_delegated_cost_units", ormschema.BigInt()),
		required("delegated_cost_units", ormschema.BigInt()),
		required("child_terminal_state", ormschema.TextKey(32)),
		optional("child_failure_class", ormschema.TextKey(32)),
		optional("child_failure_code", ormschema.TextKey(128)),
		required("child_revision", ormschema.BigInt()),
		required("child_commit_digest", ormschema.TextKey(64)),
		required("settled_at", ormschema.BigInt()),
		required("delivery_status", ormschema.TextKey(32)).DefaultValue("pending"),
		required("delivery_attempts", ormschema.BigInt()).DefaultValue(0),
		required("delivered_parent_revision", ormschema.BigInt()).DefaultValue(0),
		optional("last_delivery_error_code", ormschema.TextKey(128)),
		required("delivered_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").
		Unique("child_namespace", "child_scope_key", "child_run_id").
		Unique("parent_namespace", "parent_scope_key", "parent_run_id", "parent_effect_id")
}

// harnessChildControlTableBuilder is the durable parent-to-child control
// ledger. Every recovery, delivery and idempotency field is physical; control
// dispatch never extracts state from JSON.
func harnessChildControlTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, harnessChildControlTable, physicalID()).IfNotExists().Columns(
		required("parent_namespace", ormschema.TextKey(64)),
		required("parent_scope_key", ormschema.TextKey(255)),
		required("parent_run_id", ormschema.TextKey(255)),
		required("parent_effect_id", ormschema.TextKey(255)),
		required("parent_revision", ormschema.BigInt()),
		required("parent_commit_digest", ormschema.TextKey(64)),
		required("child_namespace", ormschema.TextKey(64)),
		required("child_scope_key", ormschema.TextKey(255)),
		required("child_run_id", ormschema.TextKey(255)),
		required("control_kind", ormschema.TextKey(32)),
		required("cause_class", ormschema.TextKey(32)),
		required("cause_code", ormschema.TextKey(128)),
		required("requested_child_status", ormschema.TextKey(32)),
		required("requested_at", ormschema.BigInt()),
		required("delivery_status", ormschema.TextKey(32)).DefaultValue("pending"),
		required("delivery_attempts", ormschema.BigInt()).DefaultValue(0),
		required("next_attempt_at", ormschema.BigInt()).DefaultValue(0),
		optional("claim_token", ormschema.TextKey(255)),
		required("claim_expires_at", ormschema.BigInt()).DefaultValue(0),
		optional("last_delivery_error_code", ormschema.TextKey(128)),
		required("delivered_child_revision", ormschema.BigInt()).DefaultValue(0),
		required("delivered_at", ormschema.BigInt()).DefaultValue(0),
	).PrimaryKey("id").
		Unique("parent_namespace", "parent_scope_key", "parent_run_id", "parent_revision", "child_namespace", "child_scope_key", "child_run_id")
}

func agentTaskToolCallTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentTaskToolCallTable, physicalID()).IfNotExists().Columns(
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("call_ref", ormschema.TextKey(255)),
		required("call_number", ormschema.BigInt()),
		required("attempt_number", ormschema.BigInt()),
		required("tool_key", ormschema.TextKey(255)),
		required("input_hash", ormschema.TextKey(128)),
		optional("output_hash", ormschema.TextKey(128)),
		required("status", ormschema.TextKey(32)),
		optional("error_code", ormschema.TextKey(128)),
		required("authorization_json", ormschema.LongText()),
		optional("knowledge_json", ormschema.LongText()),
		required("started_at", ormschema.BigInt()),
		required("finished_at", ormschema.BigInt()).DefaultValue(0),
		required("duration_milliseconds", ormschema.BigInt()).DefaultValue(0),
		required("cost_units", ormschema.BigInt()),
	).PrimaryKey("id").Unique("scope_key", "run_id", "call_ref").Unique("scope_key", "run_id", "call_number")
}

func agentTaskOperatorActionTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentTaskOperatorActionTable, physicalID()).IfNotExists().Columns(
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("action_revision", ormschema.BigInt()),
		required("action_class", ormschema.TextKey(32)),
		optional("operation_kind", ormschema.TextKey(32)),
		optional("idempotency_key", ormschema.TextKey(255)),
		required("actor_key", ormschema.TextKey(255)),
		required("reason_text", ormschema.LongText()),
		required("audit_ref", ormschema.TextKey(255)),
		optional("before_output_json", ormschema.LongText()),
		optional("after_output_json", ormschema.LongText()),
		required("created_at", ormschema.BigInt()),
	).PrimaryKey("id").
		Unique("scope_key", "run_id", "action_revision").
		Unique("scope_key", "run_id", "audit_ref").
		Unique("scope_key", "run_id", "idempotency_key")
}

func agentTaskMemoryReceiptTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentTaskMemoryReceiptTable, physicalID()).IfNotExists().Columns(
		required("scope_key", ormschema.TextKey(191)),
		required("run_id", ormschema.TextKey(255)),
		required("attempt_number", ormschema.BigInt()),
		required("candidate_ordinal", ormschema.BigInt()),
		required("candidate_id", ormschema.TextKey(255)),
		required("disposition", ormschema.TextKey(32)),
		optional("memory_id", ormschema.TextKey(255)),
		optional("memory_revision", ormschema.TextKey(128)),
		optional("reason_code", ormschema.LongText()),
		required("settled_at", ormschema.BigInt()),
	).PrimaryKey("id").
		Unique("scope_key", "run_id", "attempt_number", "candidate_id").
		Unique("scope_key", "run_id", "attempt_number", "candidate_ordinal")
}

func agentConversationMemoryAdoptionTableBuilder(renderer modulehost.Dialect) *ormschema.TableBuilder {
	return ormschema.NewTableWithRequiredColumns(renderer, agentConversationMemoryAdoptionTable, physicalID()).IfNotExists().Columns(
		required("run_namespace", ormschema.TextKey(64)),
		required("scope_key", ormschema.TextKey(255)),
		required("owner_key", ormschema.TextKey(255)),
		required("conversation_id", ormschema.TextKey(96)),
		required("run_id", ormschema.TextKey(255)),
		required("effect_id", ormschema.TextKey(255)),
		required("run_attempt", ormschema.BigInt()),
		required("step_no", ormschema.BigInt()),
		required("model_attempt", ormschema.BigInt()),
		required("provider_key", ormschema.TextKey(128)),
		required("memory_id", ormschema.TextKey(255)),
		required("memory_revision", ormschema.TextKey(128)),
		required("content_hash", ormschema.TextKey(64)),
		required("result_digest", ormschema.TextKey(64)),
	).PrimaryKey("id").
		Unique("run_namespace", "scope_key", "run_id", "effect_id", "provider_key", "memory_id", "memory_revision")
}

func addConversationMemoryAdoptionForeignKey(statement string, renderer modulehost.Dialect) (string, error) {
	statement = strings.TrimSpace(statement)
	if renderer == nil || !strings.HasSuffix(statement, ")") {
		return "", fmt.Errorf("Conversation Memory adoption table statement is invalid")
	}
	childColumns := []string{"run_namespace", "scope_key", "run_id", "effect_id", "run_attempt", "step_no", "model_attempt"}
	parentColumns := []string{"run_namespace", "scope_key", "run_id", "effect_id", "operation_run_attempt", "operation_step", "operation_attempt"}
	quote := func(columns []string) string {
		quoted := make([]string, len(columns))
		for index, column := range columns {
			quoted[index] = renderer.Identifier(column)
		}
		return strings.Join(quoted, ", ")
	}
	return strings.TrimSuffix(statement, ")") + ", FOREIGN KEY (" + quote(childColumns) + ") REFERENCES " + renderer.Table(harnessRunEffectTable) + " (" + quote(parentColumns) + ") ON DELETE CASCADE)", nil
}

func required(name string, kind ormschema.ColumnType) ormschema.ColumnDefinition {
	return ormschema.Column(name, kind).NotNull()
}

func physicalID() ormschema.ColumnDefinition {
	return ormschema.Column("id", ormschema.BigInt()).NotNull().AutoIncrement()
}

func optional(name string, kind ormschema.ColumnType) ormschema.ColumnDefinition {
	return ormschema.Column(name, kind)
}
