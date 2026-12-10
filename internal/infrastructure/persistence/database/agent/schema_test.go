package agent

import (
	"strings"
	"testing"
)

func TestSchemaMigrationsExcludeSharedDefinitionsAndOwnRuntimeStateForAllDialects(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(driver, func(t *testing.T) {
			migrations, err := schemaMigrationsForTest(driver, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(migrations) != 17 || migrations[0].Version != SchemaVersion || migrations[len(migrations)-1].Version != 38 {
				t.Fatalf("unexpected migration versions/count: %d", len(migrations))
			}
			byVersion := map[uint]string{}
			for _, migration := range migrations {
				byVersion[migration.Version] = strings.Join(migration.Statements, "\n")
			}
			if _, found := byVersion[7]; found {
				t.Fatal("retired attachment indexing migration v7 remains")
			}
			if _, found := byVersion[8]; found {
				t.Fatal("retired private attachment cleanup migration v8 remains")
			}
			if memories := byVersion[36]; !strings.Contains(memories, conversationMemoryChangeTable) || !strings.Contains(memories, "operation") || strings.Contains(memories, "_schema_migrations") {
				t.Fatal("invalid scoped memory migration", memories)
			}
			if candidates := byVersion[37]; strings.Contains(candidates, "ADD COLUMN") || !strings.Contains(candidates, "memory_candidate_state") || !strings.Contains(candidates, "idx_agent_run_memory_candidates_v37") {
				t.Fatal("invalid governed memory candidate migration", candidates)
			}
			lineage := byVersion[38]
			for _, fragment := range []string{conversationContextFragmentTable, conversationContextParentTable, "source_revision", "scope_digest", "expires_at", "fragment_digest", "idx_agent_context_source_v38", "idx_agent_context_parent_v38"} {
				if !strings.Contains(lineage, fragment) {
					t.Fatalf("missing context-lineage field/index %s", fragment)
				}
			}
			if forks := byVersion[34]; !strings.Contains(forks, conversationForkTable) || !strings.Contains(forks, "source_event_seq") || !strings.Contains(forks, "snapshot_version") || !strings.Contains(forks, "source_sha256") || !strings.Contains(forks, "message_count") || !strings.Contains(forks, "created_at") || strings.Contains(forks, "_schema_migrations") {
				t.Fatal("invalid conversation fork migration", forks)
			}
			for _, folded := range []uint{16, 17, 21, 22, 23, 24, 25, 26, 31, 32, 33} {
				if _, found := byVersion[folded]; found {
					t.Fatalf("folded Agent migration v%d remains", folded)
				}
			}
			for _, retired := range []uint{12, 13} {
				if _, found := byVersion[retired]; found {
					t.Fatalf("retired document parse migration v%d remains", retired)
				}
			}
			contract := byVersion[29]
			if !strings.Contains(contract, conversationContractPublicationTable) || strings.Contains(contract, "_schema_migrations") {
				t.Fatal("invalid contract publication migration", contract)
			}
			releases := byVersion[28]
			for _, fragment := range []string{conversationSourceReleaseTable, "idx_agent_source_release_v28", "idx_agent_source_producer_v28", "before_step", "producer_key", "purpose", "producer_runtime_id", "producer_tenant_id", "producer_user_id", "producer_role_key", "publisher_present", "publisher_runtime_id", "publisher_tenant_id", "publisher_user_id", "publisher_role_key"} {
				if !strings.Contains(releases, fragment) {
					t.Fatalf("missing release migration field %s", fragment)
				}
			}
			if strings.Contains(releases, "payload_json") {
				t.Fatal("Conversation Source release authorization facts remain hidden in payload JSON", releases)
			}
			subjects := byVersion[27]
			if !strings.Contains(subjects, conversationDelegationSubjectTable) || !strings.Contains(subjects, "revision") || !strings.Contains(subjects, "idx_agent_delegation_subject_v27") || strings.Contains(subjects, "_schema_migrations") {
				t.Fatal("invalid delegation subject migration", subjects)
			}
			for _, fragment := range []string{"runtime_id", "tenant_id", "source_user_id", "source_role_key", "execution_user_id", "execution_role_key"} {
				if !strings.Contains(subjects, fragment) {
					t.Fatalf("missing physical delegation subject field %s", fragment)
				}
			}
			if strings.Contains(subjects, "authority_json") {
				t.Fatal("Delegation subject authorization facts remain hidden in authority JSON", subjects)
			}
			peerLinks := byVersion[20]
			for _, fragment := range []string{conversationPeerLinkTable, conversationAgentMessageTable, "link_kind", "link_id", "peer_key", "scope_key", "agent_enabled", "agent_max_concurrent", "agent_model_key", "agent_reasoning_effort", "agent_delegation_execution", "agent_delegation_role_key", "agent_definition_key", "agent_definition_version", "agent_definition_digest", "agent_external", "grantee_user_id", "authority_tenant_id", "user_id", "role_key", "delivery_status", "terminal_code", "question_match_key", "answered_by_id", "payload_version", "idx_agent_peer_link_delegation_source_v20", "idx_agent_peer_link_participant_v20", "idx_agent_peer_link_use_grant_v20", "idx_agent_peer_inbox_claim_v20", "idx_agent_peer_question_match_v20", "idx_agent_peer_disagreement_v20", "idx_agent_peer_consumed_v20"} {
				if !strings.Contains(peerLinks, fragment) {
					t.Fatalf("missing peer-link migration field/index %s", fragment)
				}
			}
			if strings.Contains(peerLinks, "_schema_migrations") {
				t.Fatal("peer-link migration owns a private ledger")
			}
			if strings.Contains(peerLinks, "authority_json") {
				t.Fatal("Peer message recovery authority remains hidden in JSON", peerLinks)
			}
			artifacts := byVersion[6]
			for _, fragment := range []string{"_agent_artifacts", "title", "search_title", "kind", "sha256", "byte_count", "source_conversation_id", "source_run_id", "created_at", "updated_at", "idx_agent_artifacts_owner_v6"} {
				if !strings.Contains(artifacts, fragment) {
					t.Fatalf("missing physical Artifact field/index %s", fragment)
				}
			}
			joined := strings.Join(migrations[0].Statements, "\n")
			for _, table := range []string{"_agent_runtime_states", agentRunTable} {
				if !strings.Contains(joined, table) {
					t.Errorf("%s migration does not own %s", driver, table)
				}
			}
			for _, table := range []string{"_definitions", "_definition_versions", "_agent_skill_definitions", "_agent_definitions", "_agent_task_definitions", "_agent_entrypoint_definitions", "_agent_service_principal_definitions"} {
				if strings.Contains(joined, table) {
					t.Errorf("%s Agent migration still owns Definition table %s", driver, table)
				}
			}
			if strings.Contains(joined, "_schema_migrations") {
				t.Fatal("Agent migration attempted to create a private ledger")
			}
			if strings.Contains(joined, "_worker_scopes") {
				t.Fatal("Agent migration still owns the shared Worker Scope table")
			}
			conversationItems := byVersion[2]
			conversationRoot := ""
			for _, statement := range migrations[1].Statements {
				if strings.Contains(statement, "_agent_conversations") && strings.Contains(statement, "CREATE TABLE") {
					conversationRoot = statement
					break
				}
			}
			for _, fragment := range []string{"runtime_id", "authority_tenant_id", "user_id", "delegation_id", "agent_id", "fork_conversation_id", "fork_run_id", "fork_boundary_event_seq", "title", "search_title", "title_origin", "title_status", "memory_enabled", "memory_preference_mode", "memory_retrieval_mode", "memory_project_only", "memory_project_id", "created_at", "updated_at", "archived", "revision", "last_seq", "active_run_id", "summary_id"} {
				if !strings.Contains(conversationRoot, fragment) {
					t.Fatalf("missing physical Conversation root field %s", fragment)
				}
			}
			if strings.Contains(conversationRoot, "payload_json") {
				t.Fatal("Conversation root retains a payload_json dual truth source")
			}
			for _, fragment := range []string{conversationItemTable, "item_kind", "subject_id", "message_role", "message_has_content", "created_at", "search_text", "compaction_kind", "compaction_attempt", "compaction_step", "compaction_version", "compaction_from_seq", "compaction_through_seq", "compaction_messages", "compaction_results", "compaction_intervals", "compaction_before_bytes", "compaction_after_bytes", "compaction_rebuild", "idx_agent_conversation_item_sequence_v2", "idx_agent_conversation_item_run_v2", "idx_agent_conversation_item_subject_v2", "idx_agent_conversation_message_history_v2", "idx_agent_conversation_compaction_sli_v2"} {
				if !strings.Contains(conversationItems, fragment) {
					t.Fatalf("missing typed conversation item field/index %s", fragment)
				}
			}
			for _, fragment := range []string{"_agent_user_memories", "kind", "enabled", "status", "scope_kind", "scope_key", "do_not_mention", "importance", "confidence", "supersedes_id", "valid_from", "valid_until", "last_verified_at", "source_kind", "source_provider_key", "source_id", "source_revision", "source_uri", "source_conversation_id", "source_message_id", "source_run_id", "source_task_id", "source_artifact_id", "source_artifact_version", "source_feedback_id", "source_captured_at", "created_at", "updated_at", "idx_agent_memory_recall_v2", "idx_agent_memory_supersession_v2", "idx_agent_memory_source_run_v2", "idx_agent_memory_source_locator_v2"} {
				if !strings.Contains(conversationItems, fragment) {
					t.Fatalf("missing physical Memory field/index %s", fragment)
				}
			}
			for _, retired := range []string{"_agent_conversation_messages", "_agent_conversation_inputs", "_agent_conversation_summaries", "_agent_conversation_events", "_agent_conversation_task_agreement_updates", "_agent_conversation_task_completions"} {
				if strings.Contains(conversationItems, retired) {
					t.Fatalf("private conversation item table remains: %s", retired)
				}
			}
			for _, retired := range []string{"_agent_peer_instances", "_agent_delegations", "_agent_delegation_agreements", "_agent_delegation_assignments", "_agent_delegation_deliveries", "_agent_delegation_disagreements", "_agent_delegation_participants", "_agent_peer_use_grants"} {
				if strings.Contains(peerLinks+"\n"+conversationItems, retired) {
					t.Fatalf("retired Agent peer table remains: %s", retired)
				}
			}
			tasks := byVersion[15]
			for _, fragment := range []string{conversationTaskTable, "record_kind", "tenant_key", "authority_tenant_id", "user_id", "role_key", "goal", "search_goal", "max_input_bytes", "agreement_revision", "completion_mode", "goal_progress_revision", "goal_progress_status", "goal_progress_phase", "goal_progress_updated_at", "result_message_id", "completion_event_id", "completion_event_seq", "error_code", "completed_at", "agent_id", "agent_external", "external_execution_present", "external_execution_protocol", "external_execution_version", "external_execution_status", "external_execution_session_id", "external_execution_claim_client_id", "external_execution_attempt", "external_execution_last_event_seq", "external_execution_events_complete", "external_execution_details_available", "external_execution_stop_requested", "external_execution_stop_acknowledged", "external_execution_effect_state", "external_execution_claimed_at", "external_execution_updated_at", "scheduled_plan_id", "observation_hash", "fencing_token", "idx_agent_task_claim_v15", "idx_agent_task_follow_up_claim_v15", "idx_agent_task_external_agent_v15"} {
				if !strings.Contains(tasks, fragment) {
					t.Fatalf("missing unified Agent task field/index %s", fragment)
				}
			}
			if strings.Contains(tasks, "authority_json") {
				t.Fatal("Conversation Task recovery authority remains hidden in JSON", tasks)
			}
			interactions := byVersion[4]
			for _, fragment := range []string{"conversation_id", "run_id", "step_no", "call_id", "kind", "interaction_id", "runtime_id", "status", "revision", "tool_key", "tool_version", "action_key", "arguments_hash", "definition_hash", "responded_by", "responded_at", "response_present", "response_client_id", "response_decision", "response_scope", "response_expected_revision", "expires_at", "created_at"} {
				if !strings.Contains(interactions, fragment) {
					t.Fatalf("missing physical Interaction field %s", fragment)
				}
			}
			for _, retired := range []string{"_agent_conversation_tasks", "_agent_conversation_task_plans", "_agent_conversation_follow_up_states", "_agent_conversation_follow_up_events", " plan_id ", " event_id ", " fence "} {
				if strings.Contains(tasks, retired) {
					t.Fatalf("retired Agent task schema remains: %s", retired)
				}
			}
			allRunDDL := strings.Join(append([]string{}, migrations[0].Statements...), "\n") + "\n" + conversationItems + "\n" + byVersion[19] + "\n" + byVersion[37]
			for _, fragment := range []string{"run_kind", "scope_key", "idempotency_key", "authority_tenant_id", "conversation_agent_id", "conversation_attempt", "conversation_user_seq", "conversation_assistant_message_id", "conversation_last_input_seq", "conversation_error_code", "conversation_draft_text", "conversation_draft_bytes", "conversation_draft_message_id", "conversation_draft_message_seq", "conversation_model", "conversation_eligible_at", "ready_at", "kernel_retry_at", "fencing_token", "memory_candidate_state", "task_memory_present", "task_memory_frozen_at", "task_memory_candidate_count", "task_memory_selected_count", "task_memory_selected_bytes", "task_memory_degraded", "interactive_payload_version", "interactive_revision", "interactive_authorization_revision", "interactive_external_run_id", "interactive_route_type", "interactive_tool_call_count", "interactive_completed_at", "harness_spec_digest", "harness_kernel_digest", "harness_handler_digest", "harness_relation_kind", "harness_parent_row_id", "harness_max_delegated_cost_units", "harness_delegated_cost_units", "harness_child_admission_closed", "harness_child_admission_revision", "harness_admitted_child_count", "harness_delegated_cost_reserved", "kernel_cancellation_kind", "kernel_cancellation_requested_at", agentRunSchedulerClockTable, agentRunSchedulerScopeTable, "queue_key", "next_sequence", "last_recovery_at", "scope_kind", "tenant_key", "subject_key", "last_sequence", harnessChildResultTable, harnessChildControlTable, "parent_namespace", "parent_effect_id", "parent_commit_digest", "control_kind", "cause_class", "cause_code", "requested_child_status", "max_delegated_cost_units", "delegated_cost_units", "child_terminal_state", "child_commit_digest", "delivery_status", "delivery_attempts", "next_attempt_at", "claim_owner", "claim_token", "claim_expires_at", "last_error_code", "delivered_parent_revision", "delivered_child_revision", agentTaskToolCallTable, agentTaskOperatorActionTable, agentTaskMemoryReceiptTable, agentConversationMemoryAdoptionTable, "attempt_number", "operation_present", "operation_scope", "operation_kind", "operation_run_attempt", "operation_step", "operation_attempt", "resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes", "cpu_time_limit_ms", "memory_limit_bytes", "filesystem_policy", "network_policy", "input_bytes", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "plan_bytes", "result_bytes", "candidate_ordinal", "candidate_id", "disposition", "memory_revision", "reason_code", "memory_context_present", "memory_selected_tokens_known", "memory_selected_tokens", "memory_adoption_known", "memory_adopted_count", "result_digest", "call_number", "action_revision", "action_class", "audit_ref", "before_output_json", "after_output_json", "tool_key", "input_hash", "output_hash", "authorization_json", "knowledge_json", "prepared_at", "started_at", "uncertain_at", "settled_at", "finished_at", "cost_units", "idx_agent_run_effect_attempt_v1", "idx_agent_run_effect_operation_v1", "idx_agent_run_effect_resource_v1", "idx_agent_run_effect_sli_v1", "idx_agent_run_effect_memory_evidence_v1", "idx_agent_run_effect_recovery_v1", "idx_agent_run_outbox_delivery_v1", "idx_agent_run_outbox_claim_v1", "idx_agent_run_outbox_takeover_v1", "idx_agent_run_runtime_gate_v1", "idx_agent_child_result_delivery_v1", "idx_agent_child_result_parent_v1", "idx_agent_child_control_delivery_v1", "idx_agent_task_tool_attempt_v1", "idx_agent_run_task_claim_v1", "idx_agent_run_task_global_claim_v1", "idx_agent_run_task_takeover_v1", "idx_agent_run_interactive_claim_v1", "idx_agent_run_interactive_list_v1", "idx_agent_run_memory_candidates_v37", "idx_agent_run_task_memory_sli_v1", "idx_agent_run_conversation_capacity_v19", "idx_agent_run_conversation_agent_v19"} {
				if fragment == "idx_agent_run_task_global_claim_v1" {
					continue // normal Task claims moved to the narrow ready queue projection
				}
				if !strings.Contains(allRunDDL, fragment) {
					t.Fatalf("missing unified Agent run field/index %s", fragment)
				}
			}
			for _, fragment := range []string{agentTaskReadyQueueTable, "idx_agent_task_ready_claim_v1", agentConversationReadyQueueTable, "idx_agent_conversation_ready_claim_v1"} {
				if !strings.Contains(allRunDDL, fragment) {
					t.Fatalf("missing Agent Task ready queue field/index %s", fragment)
				}
			}
			if !strings.Contains(allRunDDL, "harness_release_digest") {
				t.Fatal("missing unified Agent Run release manifest digest")
			}
			if strings.Contains(strings.Join(migrations[0].Statements, "\n"), "authority_json") {
				t.Fatal("Agent Run recovery authority remains hidden in JSON")
			}
			for _, retired := range []string{"_agent_task_runs", "_agent_interactive_runs", "_agent_conversation_runs", "client_message_id", "tenant_key IS NULL"} {
				if strings.Contains(allRunDDL, retired) {
					t.Fatalf("retired Agent run schema remains: %s", retired)
				}
			}
			runSteps := byVersion[3]
			for _, fragment := range []string{conversationRunStepTable, conversationStepInputTable, conversationToolCallTable, conversationToolCatalogTable, conversationStepSourceTable, "source_context_json", "input_hash", "tools_hash", "memory_snapshot_id", "memory_content_hash", "memory_present", "memory_frozen_at", "memory_candidate_count", "memory_selected_count", "memory_selected_bytes", "memory_degraded", "idx_agent_step_input_memory_sli_v3", "result_present", "finish_reason", "tool_call_count", "interactive_terminal", "max_output_bytes", "max_argument_bytes", "max_tool_calls", "max_parallel_tools", "source_run_id", "step_no", "call_key", "call_id", "parent_call_id", "dispatch_index", "tool_key", "tool_version", "action_key", "effect_kind", "idempotency_key", "state", "authorization_status", "authorization_revision", "result_status", "error_code", "lease_owner", "fencing_token", "created_at", "updated_at"} {
				if !strings.Contains(runSteps, fragment) {
					t.Fatalf("missing unified Agent run-step field %s", fragment)
				}
			}
			if strings.Contains(runSteps, "record_kind") {
				t.Fatal("execution still mixes steps, calls and sources in one physical table")
			}
			for _, retired := range []string{"_agent_conversation_steps", "_agent_conversation_tool_calls", "_agent_conversation_step_sources"} {
				if strings.Contains(runSteps+"\n"+byVersion[24], retired) {
					t.Fatalf("retired Agent run-step table remains: %s", retired)
				}
			}
			all := make([]string, 0, len(migrations))
			for _, migration := range migrations {
				all = append(all, migration.Statements...)
			}
			joinedAll := strings.Join(all, "\n")
			if strings.Contains(joinedAll, "_agent_document_parses") {
				t.Fatal("retired document parse table remains in fresh Agent schema")
			}
			for _, retired := range []string{"_agent_artifact_exports", "_agent_conversation_attachments", "_agent_attachment_cleanup", "_agent_subject_erasure_receipts"} {
				if strings.Contains(joinedAll, retired) {
					t.Fatalf("Agent migration still owns retired table %s", retired)
				}
			}
			for _, sharedOrRetired := range []string{"_operations", "_operation_controls", "_operation_break_glass_grants", "_agent_owner_operation_receipts", "_agent_collaboration_mutations"} {
				if strings.Contains(joinedAll, sharedOrRetired) {
					t.Fatalf("Agent migration owns shared or retired Operations table %s", sharedOrRetired)
				}
			}
		})
	}
}

func TestMySQLAgentRunIndexesUseBoundedKeys(t *testing.T) {
	migrations, err := schemaMigrationsForTest("mysql", "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(migrations[0].Statements, "\n")
	for _, column := range []string{"tenant_id", "runtime_id", "task_key", "process_id", "user_id", "role_key"} {
		fragment := "`" + column + "` VARCHAR(96)"
		if !strings.Contains(joined, fragment) {
			t.Fatalf("MySQL Agent run schema is missing bounded key %q", fragment)
		}
	}
	if !strings.Contains(joined, "`status` VARCHAR(64)") {
		t.Fatal("MySQL Agent run status is not bounded for composite indexes")
	}
}
