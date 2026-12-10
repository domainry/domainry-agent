package agent

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type conversationTaskRow struct {
	id          int64
	ownerKey    string
	task        agentsdk.ConversationTask
	authority   agentsdk.ConversationAuthority
	requestHash string
	schedule    *agentsdk.ConversationTaskScheduleRef
	createdAt   int64
}

type conversationTaskGoalProgressPayload struct {
	CompletedItems []string `json:"completed_items"`
	RemainingItems []string `json:"remaining_items"`
	Blocker        string   `json:"blocker,omitempty"`
}

type conversationTaskAgentPayload struct {
	External          *agentsdk.ConversationExternalAgentConfig `json:"external,omitempty"`
	DelegationRoleKey string                                    `json:"delegation_role_key,omitempty"`
	OwnerUserID       string                                    `json:"owner_user_id,omitempty"`
	ExecutionSubject  *agentsdk.ConversationExecutionSubject    `json:"execution_subject,omitempty"`
	Revision          int64                                     `json:"revision"`
	ModelKey          string                                    `json:"model_key"`
	ReasoningEffort   string                                    `json:"reasoning_effort,omitempty"`
	ModelIdentity     agentsdk.ConversationModelIdentity        `json:"model_identity"`
	ModelCapabilities agentsdk.ConversationModelCapabilities    `json:"model_capabilities"`
	Profile           agentsdk.AgentSchema                      `json:"profile"`
	Skills            []agentsdk.SkillSchema                    `json:"skills,omitempty"`
	Digest            string                                    `json:"digest"`
}

type conversationTaskExternalExecutionPayload struct {
	Capabilities agentsdk.ConversationExternalAgentCapabilities `json:"capabilities"`
	Events       []agentsdk.ConversationExternalAgentEvent      `json:"events"`
}

// conversationTaskPayload is the cold task value. Every top-level identity,
// lifecycle, CAS, recovery and timestamp fact is stored only in physical
// columns and is reconstructed by scanConversationTaskRow.
type conversationTaskPayload struct {
	ExternalExecution     *conversationTaskExternalExecutionPayload  `json:"external_execution,omitempty"`
	Handoff               *agentsdk.ConversationDelegationHandoff    `json:"handoff,omitempty"`
	StructuredInput       *agentsdk.ConversationStructuredInput      `json:"structured_input,omitempty"`
	InputSource           *agentsdk.ConversationRunReference         `json:"input_source,omitempty"`
	Dependencies          []agentsdk.ConversationTaskDependency      `json:"dependencies,omitempty"`
	Requirements          agentsdk.ConversationAgentRequirements     `json:"requirements,omitempty"`
	Brief                 *agentsdk.ConversationTaskBrief            `json:"brief,omitempty"`
	GoalProgress          conversationTaskGoalProgressPayload        `json:"goal_progress"`
	Plan                  *agentsdk.ConversationPlan                 `json:"plan,omitempty"`
	Completion            *agentsdk.ConversationTaskCompletionRecord `json:"completion,omitempty"`
	BusinessEvent         *agentsdk.ConversationTaskBusinessEvent    `json:"business_event,omitempty"`
	Agent                 *conversationTaskAgentPayload              `json:"agent,omitempty"`
	Model                 *agentsdk.ConversationModelSelection       `json:"model,omitempty"`
	Lifecycle             *agentsdk.ConversationLifecycleManifest    `json:"lifecycle,omitempty"`
	PreviousExecutionRuns []agentsdk.ConversationRunReference        `json:"previous_execution_runs,omitempty"`
	Input                 string                                     `json:"input"`
	InputContent          []agentsdk.ConversationContentBlock        `json:"input_content,omitempty"`
	ToolScope             []agentsdk.ConversationTaskToolScope       `json:"tool_scope"`
	Budget                agentsdk.ConversationTaskBudget            `json:"budget"`
	FollowUp              *agentsdk.ConversationFollowUpScope        `json:"follow_up,omitempty"`
}

func conversationTaskPayloadOf(task agentsdk.ConversationTask) conversationTaskPayload {
	payload := conversationTaskPayload{
		Handoff: task.Handoff, StructuredInput: task.StructuredInput, InputSource: task.InputSource, Dependencies: task.Dependencies,
		Requirements: task.Requirements, Brief: task.Brief,
		GoalProgress: conversationTaskGoalProgressPayload{CompletedItems: task.GoalProgress.CompletedItems, RemainingItems: task.GoalProgress.RemainingItems, Blocker: task.GoalProgress.Blocker},
		Plan:         task.Plan, Completion: task.Completion, BusinessEvent: task.BusinessEvent, Model: task.Model, Lifecycle: task.Lifecycle,
		PreviousExecutionRuns: task.PreviousExecutionRuns, Input: task.Input, InputContent: task.InputContent, ToolScope: task.ToolScope, Budget: task.Budget, FollowUp: task.FollowUp,
	}
	if task.Agent != nil {
		payload.Agent = &conversationTaskAgentPayload{
			External: task.Agent.External, DelegationRoleKey: task.Agent.DelegationRoleKey, OwnerUserID: task.Agent.OwnerUserID, ExecutionSubject: task.Agent.ExecutionSubject,
			Revision: task.Agent.Revision, ModelKey: task.Agent.ModelKey, ReasoningEffort: task.Agent.ReasoningEffort, ModelIdentity: task.Agent.ModelIdentity,
			ModelCapabilities: task.Agent.ModelCapabilities, Profile: task.Agent.Profile, Skills: task.Agent.Skills, Digest: task.Agent.Digest,
		}
	}
	if task.ExternalExecution != nil {
		value := task.ExternalExecution
		payload.ExternalExecution = &conversationTaskExternalExecutionPayload{
			Capabilities: value.Capabilities,
			Events:       value.Events,
		}
	}
	return payload
}

func conversationTaskPayloadParam(task agentsdk.ConversationTask) any {
	normalizeConversationTaskGoal(&task)
	return conversationJSONParam(conversationTaskPayloadOf(task))
}

var conversationTaskColumns = []string{
	"id", "payload_json", "request_hash", "scheduled_plan_id", "scheduler_run_id", "scheduled_for",
	"owner_key", "tenant_key", "task_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "source_conversation_id", "source_run_id", "execution_conversation_id", "execution_run_id", "status", "search_goal",
	"delegation_id", "goal", "max_input_bytes", "agreement_revision", "completion_mode", "goal_progress_revision", "goal_progress_status", "goal_progress_phase", "goal_progress_updated_at", "result_message_id", "completion_event_id", "completion_event_seq", "error_code", "completed_at",
	"agent_id", "agent_external", "external_execution_present", "external_execution_protocol", "external_execution_version", "external_execution_status",
	"external_execution_session_id", "external_execution_claim_client_id", "external_execution_attempt", "external_execution_last_event_seq",
	"external_execution_events_complete", "external_execution_details_available", "external_execution_stop_requested", "external_execution_stop_acknowledged",
	"external_execution_effect_state", "external_execution_claimed_at", "external_execution_updated_at", "created_at", "updated_at",
}

type conversationTaskPhysicalProjection struct {
	ownerKey, tenantKey, taskID, runtimeID, authorityTenantID, userID, roleKey    sql.NullString
	sourceConversationID, sourceRunID, executionConversationID, executionRunID    sql.NullString
	status, searchGoal, agentID                                                   sql.NullString
	delegationID, goal, completionMode, goalProgressStatus, goalProgressPhase     sql.NullString
	resultMessageID, completionEventID, errorCode                                 sql.NullString
	externalExecutionProtocol, externalExecutionVersion, externalExecutionStatus  sql.NullString
	externalExecutionSessionID, externalExecutionClaimClientID                    sql.NullString
	externalExecutionEffectState                                                  sql.NullString
	agentExternal, externalExecutionPresent                                       int64
	maxInputBytes, agreementRevision, goalProgressRevision, goalProgressUpdatedAt int64
	completionEventSeq, completedAt, createdAt, updatedAt                         int64
	externalExecutionAttempt, externalExecutionLastEventSeq                       int64
	externalExecutionEventsComplete, externalExecutionDetailsAvailable            int64
	externalExecutionStopRequested, externalExecutionStopAcknowledged             int64
	externalExecutionClaimedAt, externalExecutionUpdatedAt                        int64
}

func (physical *conversationTaskPhysicalProjection) destinations() []any {
	return []any{
		&physical.ownerKey, &physical.tenantKey, &physical.taskID, &physical.runtimeID, &physical.authorityTenantID, &physical.userID, &physical.roleKey,
		&physical.sourceConversationID, &physical.sourceRunID,
		&physical.executionConversationID, &physical.executionRunID,
		&physical.status, &physical.searchGoal,
		&physical.delegationID, &physical.goal, &physical.maxInputBytes, &physical.agreementRevision, &physical.completionMode,
		&physical.goalProgressRevision, &physical.goalProgressStatus, &physical.goalProgressPhase, &physical.goalProgressUpdatedAt,
		&physical.resultMessageID, &physical.completionEventID, &physical.completionEventSeq, &physical.errorCode, &physical.completedAt,
		&physical.agentID, &physical.agentExternal, &physical.externalExecutionPresent,
		&physical.externalExecutionProtocol, &physical.externalExecutionVersion, &physical.externalExecutionStatus,
		&physical.externalExecutionSessionID, &physical.externalExecutionClaimClientID,
		&physical.externalExecutionAttempt, &physical.externalExecutionLastEventSeq,
		&physical.externalExecutionEventsComplete, &physical.externalExecutionDetailsAvailable,
		&physical.externalExecutionStopRequested, &physical.externalExecutionStopAcknowledged,
		&physical.externalExecutionEffectState, &physical.externalExecutionClaimedAt, &physical.externalExecutionUpdatedAt,
		&physical.createdAt, &physical.updatedAt,
	}
}

func (physical conversationTaskPhysicalProjection) authority() (agentsdk.ConversationAuthority, error) {
	authority := agentsdk.ConversationAuthority{
		Known:     true,
		RuntimeID: physical.runtimeID.String,
		TenantID:  physical.authorityTenantID.String,
		UserID:    physical.userID.String,
		RoleKey:   physical.roleKey.String,
	}
	if !physical.runtimeID.Valid || !physical.authorityTenantID.Valid || !physical.userID.Valid || !physical.roleKey.Valid || conversationAuthority(authority) != nil {
		return agentsdk.ConversationAuthority{}, conversationError("conflict", "task_authority_projection_invalid")
	}
	return authority, nil
}

func (physical conversationTaskPhysicalProjection) validate(row *conversationTaskRow) error {
	wantTenantKey := conversationStringsHash(row.authority.RuntimeID, row.authority.TenantID)
	wantExternal := conversationTaskExternalProjection(row.task)
	if !conversationTaskPersistedStatus(row.task.Status) {
		return fmt.Errorf("conversation_task_projection_invalid: task %q has invalid status %q", row.task.ID, row.task.Status)
	}
	if err := physical.validateExternalExecution(row.task); err != nil {
		return err
	}
	strings := []struct {
		field  string
		stored sql.NullString
		want   string
	}{
		{"owner_key", physical.ownerKey, conversationOwner(row.authority)},
		{"tenant_key", physical.tenantKey, wantTenantKey},
		{"task_id", physical.taskID, row.task.ID},
		{"runtime_id", physical.runtimeID, row.authority.RuntimeID},
		{"authority_tenant_id", physical.authorityTenantID, row.authority.TenantID},
		{"user_id", physical.userID, row.authority.UserID},
		{"role_key", physical.roleKey, row.authority.RoleKey},
		{"source_conversation_id", physical.sourceConversationID, row.task.SourceConversationID},
		{"source_run_id", physical.sourceRunID, row.task.SourceRunID},
		{"execution_conversation_id", physical.executionConversationID, row.task.ExecutionConversationID},
		{"execution_run_id", physical.executionRunID, row.task.ExecutionRunID},
		{"status", physical.status, row.task.Status},
		{"search_goal", physical.searchGoal, conversationTaskSearchGoal(row.task)},
		{"delegation_id", physical.delegationID, row.task.DelegationID},
		{"goal", physical.goal, row.task.Goal},
		{"completion_mode", physical.completionMode, row.task.CompletionMode},
		{"goal_progress_status", physical.goalProgressStatus, row.task.GoalProgress.Status},
		{"goal_progress_phase", physical.goalProgressPhase, row.task.GoalProgress.Phase},
		{"result_message_id", physical.resultMessageID, row.task.ResultMessageID},
		{"completion_event_id", physical.completionEventID, row.task.CompletionEventID},
		{"error_code", physical.errorCode, row.task.ErrorCode},
		{"agent_id", physical.agentID, wantExternal.agentID},
		{"external_execution_protocol", physical.externalExecutionProtocol, wantExternal.protocol},
		{"external_execution_version", physical.externalExecutionVersion, wantExternal.version},
		{"external_execution_status", physical.externalExecutionStatus, wantExternal.status},
		{"external_execution_session_id", physical.externalExecutionSessionID, wantExternal.sessionID},
		{"external_execution_claim_client_id", physical.externalExecutionClaimClientID, wantExternal.claimClientID},
		{"external_execution_effect_state", physical.externalExecutionEffectState, wantExternal.effectState},
	}
	for _, candidate := range strings {
		if !candidate.stored.Valid || candidate.stored.String != candidate.want {
			return fmt.Errorf("conversation_task_projection_drift: task %q field %s stored=%q valid=%t reconstructed=%q", row.task.ID, candidate.field, candidate.stored.String, candidate.stored.Valid, candidate.want)
		}
	}
	integers := []struct {
		field        string
		stored, want int64
	}{
		{"agent_external", physical.agentExternal, wantExternal.agentExternal},
		{"external_execution_present", physical.externalExecutionPresent, wantExternal.present},
		{"external_execution_attempt", physical.externalExecutionAttempt, wantExternal.attempt},
		{"external_execution_last_event_seq", physical.externalExecutionLastEventSeq, wantExternal.lastEventSeq},
		{"external_execution_events_complete", physical.externalExecutionEventsComplete, wantExternal.eventsComplete},
		{"external_execution_details_available", physical.externalExecutionDetailsAvailable, wantExternal.detailsAvailable},
		{"external_execution_stop_requested", physical.externalExecutionStopRequested, wantExternal.stopRequested},
		{"external_execution_stop_acknowledged", physical.externalExecutionStopAcknowledged, wantExternal.stopAcknowledged},
		{"external_execution_claimed_at", physical.externalExecutionClaimedAt, wantExternal.claimedAt},
		{"external_execution_updated_at", physical.externalExecutionUpdatedAt, wantExternal.updatedAt},
		{"max_input_bytes", physical.maxInputBytes, int64(row.task.MaxInputBytes)},
		{"agreement_revision", physical.agreementRevision, row.task.AgreementRevision},
		{"goal_progress_revision", physical.goalProgressRevision, row.task.GoalProgress.Revision},
		{"goal_progress_updated_at", physical.goalProgressUpdatedAt, timeMillisValue(row.task.GoalProgress.UpdatedAt)},
		{"completion_event_seq", physical.completionEventSeq, row.task.CompletionEventSeq},
		{"completed_at", physical.completedAt, timeMillisPointerValue(row.task.CompletedAt)},
		{"created_at", physical.createdAt, timeMillisValue(row.task.CreatedAt)},
		{"updated_at", physical.updatedAt, timeMillisValue(row.task.UpdatedAt)},
	}
	for _, candidate := range integers {
		if candidate.stored != candidate.want {
			return fmt.Errorf("conversation_task_projection_drift: task %q field %s stored=%d reconstructed=%d", row.task.ID, candidate.field, candidate.stored, candidate.want)
		}
	}
	row.createdAt = physical.createdAt
	row.ownerKey = physical.ownerKey.String
	return nil
}

func (physical conversationTaskPhysicalProjection) validateExternalExecution(task agentsdk.ConversationTask) error {
	if physical.agentExternal != 0 && physical.agentExternal != 1 || physical.externalExecutionPresent != 0 && physical.externalExecutionPresent != 1 {
		return fmt.Errorf("conversation_task_projection_invalid: task %q has invalid presence flags", task.ID)
	}
	if task.ExternalExecution == nil {
		if physical.externalExecutionPresent != 0 {
			return fmt.Errorf("conversation_task_projection_invalid: task %q external execution cold value is missing", task.ID)
		}
		if physical.externalExecutionProtocol.String != "" || physical.externalExecutionVersion.String != "" || physical.externalExecutionStatus.String != "" ||
			physical.externalExecutionSessionID.String != "" || physical.externalExecutionClaimClientID.String != "" || physical.externalExecutionEffectState.String != "" ||
			physical.externalExecutionAttempt != 0 || physical.externalExecutionLastEventSeq != 0 || physical.externalExecutionEventsComplete != 0 ||
			physical.externalExecutionDetailsAvailable != 0 || physical.externalExecutionStopRequested != 0 || physical.externalExecutionStopAcknowledged != 0 ||
			physical.externalExecutionClaimedAt != 0 || physical.externalExecutionUpdatedAt != 0 {
			return fmt.Errorf("conversation_task_projection_invalid: task %q has external execution fields without an execution", task.ID)
		}
		return nil
	}
	if physical.externalExecutionPresent != 1 || !conversationExternalExecutionStatus(physical.externalExecutionStatus.String) {
		return fmt.Errorf("conversation_task_projection_invalid: task %q has invalid external execution status %q", task.ID, physical.externalExecutionStatus.String)
	}
	if physical.externalExecutionProtocol.String == "" || physical.externalExecutionVersion.String == "" || physical.externalExecutionAttempt < 1 || physical.externalExecutionLastEventSeq < 0 {
		return fmt.Errorf("conversation_task_projection_invalid: task %q has invalid external execution identity or cursor", task.ID)
	}
	flags := []struct {
		field string
		value int64
	}{
		{"events_complete", physical.externalExecutionEventsComplete},
		{"details_available", physical.externalExecutionDetailsAvailable},
		{"stop_requested", physical.externalExecutionStopRequested},
		{"stop_acknowledged", physical.externalExecutionStopAcknowledged},
	}
	for _, flag := range flags {
		if flag.value != 0 && flag.value != 1 {
			return fmt.Errorf("conversation_task_projection_invalid: task %q external execution field %s=%d", task.ID, flag.field, flag.value)
		}
	}
	if effect := physical.externalExecutionEffectState.String; effect != "" && effect != "none" && effect != "known" && effect != "unknown" {
		return fmt.Errorf("conversation_task_projection_invalid: task %q has invalid external effect state %q", task.ID, effect)
	}
	return nil
}

func conversationExternalExecutionStatus(status string) bool {
	switch status {
	case "waiting_claim", "running", "stop_requested", "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func timeMillisPointerValue(value *time.Time) int64 {
	if value == nil || value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}

type conversationTaskCursor struct {
	Owner, Query    string
	ID              int64
	Created, Cutoff int64
}

func scanConversationTask(row interface{ Scan(...any) error }) (conversationTaskRow, error) {
	return scanConversationTaskRow(row)
}

func scanConversationTaskWithOwner(row interface{ Scan(...any) error }) (string, conversationTaskRow, error) {
	out, err := scanConversationTaskRow(row)
	return out.ownerKey, out, err
}

func scanConversationTaskRow(row interface{ Scan(...any) error }) (conversationTaskRow, error) {
	var out conversationTaskRow
	var raw []byte
	var planID, schedulerRunID sql.NullString
	var scheduledFor sql.NullInt64
	var physical conversationTaskPhysicalProjection
	destinations := []any{&out.id, &raw, &out.requestHash, &planID, &schedulerRunID, &scheduledFor}
	destinations = append(destinations, physical.destinations()...)
	if err := row.Scan(destinations...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, conversationError("not_found", "task_not_found")
		}
		return out, err
	}
	authority, err := physical.authority()
	if err != nil {
		return conversationTaskRow{}, err
	}
	out.authority = authority
	decoded, err := decodeConversationTaskRow(out, physical, raw, planID, schedulerRunID, scheduledFor)
	if err != nil {
		return conversationTaskRow{}, err
	}
	if err = physical.validate(&decoded); err != nil {
		return conversationTaskRow{}, err
	}
	return decoded, nil
}

func decodeConversationTaskRow(out conversationTaskRow, physical conversationTaskPhysicalProjection, raw []byte, planID, schedulerRunID sql.NullString, scheduledFor sql.NullInt64) (conversationTaskRow, error) {
	var payload conversationTaskPayload
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return out, err
	}
	out.task = agentsdk.ConversationTask{
		Handoff: payload.Handoff, StructuredInput: payload.StructuredInput, InputSource: payload.InputSource, MaxInputBytes: int(physical.maxInputBytes),
		Dependencies: payload.Dependencies, AgreementRevision: physical.agreementRevision, Requirements: payload.Requirements, Brief: payload.Brief,
		GoalProgress: agentsdk.ConversationGoalProgress{Revision: physical.goalProgressRevision, Status: physical.goalProgressStatus.String, Phase: physical.goalProgressPhase.String, CompletedItems: payload.GoalProgress.CompletedItems, RemainingItems: payload.GoalProgress.RemainingItems, Blocker: payload.GoalProgress.Blocker},
		Plan:         payload.Plan, CompletionMode: physical.completionMode.String, Completion: payload.Completion, BusinessEvent: payload.BusinessEvent,
		Model: payload.Model, Lifecycle: payload.Lifecycle, DelegationID: physical.delegationID.String, ExecutionConversationID: physical.executionConversationID.String,
		PreviousExecutionRuns: payload.PreviousExecutionRuns, ID: physical.taskID.String, Status: physical.status.String, Goal: physical.goal.String, Input: payload.Input,
		InputContent: payload.InputContent, ToolScope: payload.ToolScope, Budget: payload.Budget, FollowUp: payload.FollowUp,
		SourceConversationID: physical.sourceConversationID.String, SourceRunID: physical.sourceRunID.String, ExecutionRunID: physical.executionRunID.String,
		ResultMessageID: physical.resultMessageID.String, CompletionEventID: physical.completionEventID.String, CompletionEventSeq: physical.completionEventSeq,
		ErrorCode: physical.errorCode.String, CreatedAt: time.UnixMilli(physical.createdAt).UTC(), UpdatedAt: time.UnixMilli(physical.updatedAt).UTC(),
	}
	if physical.goalProgressUpdatedAt > 0 {
		out.task.GoalProgress.UpdatedAt = time.UnixMilli(physical.goalProgressUpdatedAt).UTC()
	}
	if physical.completedAt > 0 {
		value := time.UnixMilli(physical.completedAt).UTC()
		out.task.CompletedAt = &value
	}
	if payload.Agent != nil {
		value := payload.Agent
		out.task.Agent = &agentsdk.ConversationAgentSnapshot{
			External: value.External, DelegationRoleKey: value.DelegationRoleKey, OwnerUserID: value.OwnerUserID, ExecutionSubject: value.ExecutionSubject,
			ID: physical.agentID.String, Revision: value.Revision, ModelKey: value.ModelKey, ReasoningEffort: value.ReasoningEffort,
			ModelIdentity: value.ModelIdentity, ModelCapabilities: value.ModelCapabilities, Profile: value.Profile, Skills: value.Skills, Digest: value.Digest,
		}
	}
	if (payload.ExternalExecution != nil) != (physical.externalExecutionPresent == 1) {
		return out, conversationError("conflict", "task_external_execution_projection_invalid")
	}
	if payload.ExternalExecution != nil {
		value := payload.ExternalExecution
		out.task.ExternalExecution = &agentsdk.ConversationExternalAgentExecution{
			Protocol: physical.externalExecutionProtocol.String, Version: physical.externalExecutionVersion.String, Status: physical.externalExecutionStatus.String,
			SessionID: physical.externalExecutionSessionID.String, ClaimClientID: physical.externalExecutionClaimClientID.String,
			Attempt: int(physical.externalExecutionAttempt), Capabilities: value.Capabilities, LastEventSeq: physical.externalExecutionLastEventSeq,
			Events: value.Events, EventsComplete: physical.externalExecutionEventsComplete == 1, DetailsAvailable: physical.externalExecutionDetailsAvailable == 1,
			StopRequested: physical.externalExecutionStopRequested == 1, StopAcknowledged: physical.externalExecutionStopAcknowledged == 1,
			EffectState: physical.externalExecutionEffectState.String, UpdatedAt: time.UnixMilli(physical.externalExecutionUpdatedAt).UTC(),
		}
		if physical.externalExecutionClaimedAt > 0 {
			claimedAt := time.UnixMilli(physical.externalExecutionClaimedAt).UTC()
			out.task.ExternalExecution.ClaimedAt = &claimedAt
		}
		if physical.externalExecutionUpdatedAt == 0 {
			out.task.ExternalExecution.UpdatedAt = time.Time{}
		}
	}
	if planID.Valid || schedulerRunID.Valid || scheduledFor.Valid {
		if !planID.Valid || !schedulerRunID.Valid || !scheduledFor.Valid {
			return out, conversationError("conflict", "scheduled_task_metadata_invalid")
		}
		out.schedule = &agentsdk.ConversationTaskScheduleRef{PlanID: planID.String, SchedulerRunID: schedulerRunID.String, ScheduledFor: time.UnixMilli(scheduledFor.Int64).UTC()}
	}
	return out, nil
}

func normalizeConversationTaskGoal(task *agentsdk.ConversationTask) {
	if task.CompletionMode == "" {
		task.CompletionMode = agentsdk.ConversationTaskCompletionModeLegacyResponse
	}
	if task.Brief == nil {
		brief := agentsdk.DefaultConversationTaskBrief(task.Goal)
		task.Brief = &brief
	}
	if task.AgreementRevision < 1 {
		task.AgreementRevision = 1
	}
	if task.GoalProgress.Revision < 1 {
		task.GoalProgress = agentsdk.ConversationGoalProgress{
			Revision: 1, Status: agentsdk.ConversationGoalStatusActive, Phase: "queued",
			CompletedItems: []string{}, RemainingItems: append([]string(nil), task.Brief.CompletionConditions...), UpdatedAt: task.UpdatedAt,
		}
		if task.GoalProgress.UpdatedAt.IsZero() {
			task.GoalProgress.UpdatedAt = task.CreatedAt
		}
		setConversationTaskGoalPhase(task, task.UpdatedAt)
	}
	if task.GoalProgress.CompletedItems == nil {
		task.GoalProgress.CompletedItems = []string{}
	}
	if task.GoalProgress.RemainingItems == nil {
		task.GoalProgress.RemainingItems = []string{}
	}
}

func conversationTaskSearchGoal(task agentsdk.ConversationTask) string {
	return strings.ToLower(strings.Join(strings.Fields(task.Goal), " "))
}

type conversationTaskExternalPhysical struct {
	agentID, protocol, version, status, sessionID, claimClientID, effectState string
	agentExternal, present, attempt, lastEventSeq                             int64
	eventsComplete, detailsAvailable, stopRequested, stopAcknowledged         int64
	claimedAt, updatedAt                                                      int64
}

func conversationTaskExternalProjection(task agentsdk.ConversationTask) conversationTaskExternalPhysical {
	var out conversationTaskExternalPhysical
	if task.Agent != nil {
		out.agentID = task.Agent.ID
		if task.Agent.External != nil {
			out.agentExternal = 1
		}
	}
	if task.ExternalExecution != nil {
		value := task.ExternalExecution
		out.present = 1
		out.protocol, out.version, out.status = value.Protocol, value.Version, value.Status
		out.sessionID, out.claimClientID, out.effectState = value.SessionID, value.ClaimClientID, value.EffectState
		out.attempt, out.lastEventSeq = int64(value.Attempt), value.LastEventSeq
		out.eventsComplete, out.detailsAvailable = int64(boolNumber(value.EventsComplete)), int64(boolNumber(value.DetailsAvailable))
		out.stopRequested, out.stopAcknowledged = int64(boolNumber(value.StopRequested)), int64(boolNumber(value.StopAcknowledged))
		out.claimedAt, out.updatedAt = timeMillisPointerValue(value.ClaimedAt), timeMillisValue(value.UpdatedAt)
	}
	return out
}

func setConversationTaskPhysical(builder *query.UpdateBuilder, task agentsdk.ConversationTask) *query.UpdateBuilder {
	normalizeConversationTaskGoal(&task)
	external := conversationTaskExternalProjection(task)
	return builder.Set("status", task.Status).
		Set("delegation_id", task.DelegationID).
		Set("execution_conversation_id", task.ExecutionConversationID).
		Set("execution_run_id", task.ExecutionRunID).
		Set("goal", task.Goal).
		Set("search_goal", conversationTaskSearchGoal(task)).
		Set("max_input_bytes", task.MaxInputBytes).
		Set("agreement_revision", task.AgreementRevision).
		Set("completion_mode", task.CompletionMode).
		Set("goal_progress_revision", task.GoalProgress.Revision).
		Set("goal_progress_status", task.GoalProgress.Status).
		Set("goal_progress_phase", task.GoalProgress.Phase).
		Set("goal_progress_updated_at", timeMillisValue(task.GoalProgress.UpdatedAt)).
		Set("result_message_id", task.ResultMessageID).
		Set("completion_event_id", task.CompletionEventID).
		Set("completion_event_seq", task.CompletionEventSeq).
		Set("error_code", task.ErrorCode).
		Set("completed_at", timeMillisPointerValue(task.CompletedAt)).
		Set("agent_id", external.agentID).
		Set("agent_external", external.agentExternal).
		Set("external_execution_present", external.present).
		Set("external_execution_protocol", external.protocol).
		Set("external_execution_version", external.version).
		Set("external_execution_status", external.status).
		Set("external_execution_session_id", external.sessionID).
		Set("external_execution_claim_client_id", external.claimClientID).
		Set("external_execution_attempt", external.attempt).
		Set("external_execution_last_event_seq", external.lastEventSeq).
		Set("external_execution_events_complete", external.eventsComplete).
		Set("external_execution_details_available", external.detailsAvailable).
		Set("external_execution_stop_requested", external.stopRequested).
		Set("external_execution_stop_acknowledged", external.stopAcknowledged).
		Set("external_execution_effect_state", external.effectState).
		Set("external_execution_claimed_at", external.claimedAt).
		Set("external_execution_updated_at", external.updatedAt)
}

var conversationTaskInsertColumns = []string{
	"record_kind", "owner_key", "tenant_key", "task_id", "runtime_id", "authority_tenant_id", "user_id", "role_key",
	"source_conversation_id", "source_run_id", "execution_conversation_id", "execution_run_id", "delegation_id", "status", "goal", "search_goal",
	"max_input_bytes", "agreement_revision", "completion_mode", "goal_progress_revision", "goal_progress_status", "goal_progress_phase", "goal_progress_updated_at",
	"result_message_id", "completion_event_id", "completion_event_seq", "error_code", "completed_at",
	"agent_id", "agent_external", "external_execution_present", "external_execution_protocol", "external_execution_version", "external_execution_status",
	"external_execution_session_id", "external_execution_claim_client_id", "external_execution_attempt", "external_execution_last_event_seq",
	"external_execution_events_complete", "external_execution_details_available", "external_execution_stop_requested", "external_execution_stop_acknowledged",
	"external_execution_effect_state", "external_execution_claimed_at", "external_execution_updated_at",
	"request_hash", "created_at", "updated_at", "payload_json",
}

func conversationTaskInsertProjection(authority agentsdk.ConversationAuthority, task agentsdk.ConversationTask, requestHash string) ([]string, []any) {
	normalizeConversationTaskGoal(&task)
	external := conversationTaskExternalProjection(task)
	values := []any{
		conversationTaskKindTask, conversationOwner(authority), conversationStringsHash(authority.RuntimeID, authority.TenantID), task.ID,
		authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey,
		task.SourceConversationID, task.SourceRunID, task.ExecutionConversationID, task.ExecutionRunID, task.DelegationID, task.Status, task.Goal, conversationTaskSearchGoal(task),
		task.MaxInputBytes, task.AgreementRevision, task.CompletionMode, task.GoalProgress.Revision, task.GoalProgress.Status, task.GoalProgress.Phase, timeMillisValue(task.GoalProgress.UpdatedAt),
		task.ResultMessageID, task.CompletionEventID, task.CompletionEventSeq, task.ErrorCode, timeMillisPointerValue(task.CompletedAt),
		external.agentID, external.agentExternal, external.present, external.protocol, external.version, external.status,
		external.sessionID, external.claimClientID, external.attempt, external.lastEventSeq,
		external.eventsComplete, external.detailsAvailable, external.stopRequested, external.stopAcknowledged,
		external.effectState, external.claimedAt, external.updatedAt,
		requestHash, task.CreatedAt.UnixMilli(), task.UpdatedAt.UnixMilli(), conversationTaskPayloadParam(task),
	}
	return append([]string(nil), conversationTaskInsertColumns...), values
}

func setConversationTaskAuthorityPhysical(builder *query.UpdateBuilder, authority agentsdk.ConversationAuthority) *query.UpdateBuilder {
	return builder.
		Set("tenant_key", conversationStringsHash(authority.RuntimeID, authority.TenantID)).
		Set("runtime_id", authority.RuntimeID).
		Set("authority_tenant_id", authority.TenantID).
		Set("user_id", authority.UserID).
		Set("role_key", authority.RoleKey)
}

func canonicalConversationTaskBrief(value agentsdk.ConversationTaskBrief) agentsdk.ConversationTaskBrief {
	value.ExplicitFields = append([]string{}, value.ExplicitFields...)
	sort.Strings(value.ExplicitFields)
	if value.DueAt != nil {
		due := value.DueAt.UTC().Truncate(time.Millisecond)
		value.DueAt = &due
	}
	return value
}

func conversationTaskBudgetExhausted(code string) bool {
	switch code {
	case "execution_limit", "work_budget_exhausted", "work_budget_provider_usage_exceeded", "agent.task.cost_budget_exceeded", "agent.task.tool_call_limit":
		return true
	default:
		return false
	}
}

func setConversationTaskGoalPhase(task *agentsdk.ConversationTask, now time.Time) {
	status, phase, blocker := agentsdk.ConversationGoalStatusActive, "queued", ""
	switch task.Status {
	case agentsdk.ConversationTaskStatusRunning:
		phase = "executing"
	case agentsdk.ConversationTaskStatusAwaitingReview:
		status, phase, blocker = agentsdk.ConversationGoalStatusBlocked, "awaiting_review", "completion_review_required"
	case agentsdk.ConversationTaskStatusCompleted:
		status, phase = agentsdk.ConversationGoalStatusCompleted, "completed"
	case agentsdk.ConversationTaskStatusCancelled:
		status, phase = agentsdk.ConversationGoalStatusPaused, "paused"
	case agentsdk.ConversationTaskStatusFailed:
		status, phase, blocker = agentsdk.ConversationGoalStatusBlocked, "failed", task.ErrorCode
		if conversationTaskBudgetExhausted(task.ErrorCode) {
			status, phase = agentsdk.ConversationGoalStatusBudgetExhausted, "budget_exhausted"
		}
	}
	task.GoalProgress.Revision = max(1, task.GoalProgress.Revision+1)
	task.GoalProgress.Status, task.GoalProgress.Phase, task.GoalProgress.Blocker = status, phase, blocker
	task.GoalProgress.UpdatedAt = now
	if status == agentsdk.ConversationGoalStatusCompleted {
		task.GoalProgress.CompletedItems = append([]string(nil), task.Brief.CompletionConditions...)
		task.GoalProgress.RemainingItems = []string{}
	} else if task.Status == agentsdk.ConversationTaskStatusAwaitingReview && task.Completion != nil {
		task.GoalProgress.CompletedItems, task.GoalProgress.RemainingItems = []string{}, []string{}
		for _, check := range task.Completion.Verification.Checks {
			if check.Verdict == "met" && check.Method != "recipient" && check.Method != "pending" {
				task.GoalProgress.CompletedItems = append(task.GoalProgress.CompletedItems, check.Requirement)
			} else {
				task.GoalProgress.RemainingItems = append(task.GoalProgress.RemainingItems, check.Requirement)
			}
		}
	} else if len(task.GoalProgress.RemainingItems) == 0 {
		task.GoalProgress.RemainingItems = append([]string(nil), task.Brief.CompletionConditions...)
	}
}

func conversationTaskReceipt(task agentsdk.ConversationTask) agentsdk.ConversationTaskReceipt {
	allowed := make([]string, 0, len(task.ToolScope))
	for _, tool := range task.ToolScope {
		allowed = append(allowed, tool.Key)
	}
	return agentsdk.ConversationTaskReceipt{
		ID: task.ID, Status: task.Status, AllowedTools: allowed, Budget: task.Budget,
		SourceConversationID: task.SourceConversationID, SourceRunID: task.SourceRunID, CreatedAt: task.CreatedAt,
	}
}

func (s *ConversationStore) ApplyConversationTaskTool(ctx context.Context, in agentsdk.ConversationToolRequest, prepared agentsdk.ConversationTask) (agentsdk.ConversationToolResult, error) {
	definition := agentsdk.BackgroundTaskConversationTool()
	result, err := s.applyLocalTool(ctx, in, []agentsdk.ConversationToolDefinition{definition}, func(tx *sql.Tx, claim agentpersistence.ConversationClaim, call agentpersistence.ConversationToolExecution) (agentsdk.ConversationToolResult, error) {
		var start agentsdk.ConversationTaskStart
		if call.Call.Name != definition.Key {
			return agentsdk.ConversationToolResult{}, conversationError("bad_request", "task_start_invalid")
		}
		if err := unmarshalDurableJSON([]byte(call.Call.Arguments), &start); err != nil {
			return agentsdk.ConversationToolResult{}, errors.Join(conversationError("bad_request", "task_start_invalid"), fmt.Errorf("decode Conversation Task start arguments: %w", err))
		}
		expectedBrief := agentsdk.DefaultConversationTaskBrief(start.Goal)
		if start.Brief != nil {
			expectedBrief = canonicalConversationTaskBrief(*start.Brief)
		}
		if prepared.Brief == nil {
			prepared.Brief = &expectedBrief
		}
		if prepared.AgreementRevision == 0 {
			prepared.AgreementRevision = 1
		}
		if prepared.CompletionMode == "" {
			prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeLegacyResponse
			if start.Brief != nil {
				prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeAssessed
			}
		}
		if prepared.Agent == nil {
			prepared.Agent = claim.Run.Agent
		} else {
			equal, compareErr := conversationValuesEqual(prepared.Agent, claim.Run.Agent)
			if compareErr != nil {
				return agentsdk.ConversationToolResult{}, fmt.Errorf("compare Conversation Task Agent: %w", compareErr)
			}
			if !equal {
				return agentsdk.ConversationToolResult{}, conversationError("conflict", "tool_input_conflict")
			}
		}
		briefEqual, compareErr := conversationValuesEqual(*prepared.Brief, expectedBrief)
		if compareErr != nil {
			return agentsdk.ConversationToolResult{}, fmt.Errorf("compare Conversation Task brief: %w", compareErr)
		}
		if prepared.ID != "" || prepared.Status != "" || prepared.ExecutionRunID != "" || prepared.FollowUp != nil || prepared.SourceConversationID != in.ConversationID || prepared.SourceRunID != in.RunID || prepared.Goal != start.Goal || prepared.Input != start.Input || prepared.Budget != start.Budget || !briefEqual || prepared.AgreementRevision != 1 || len(prepared.ToolScope) != len(start.AllowedTools) || !validStoredConversationTaskContent(prepared) {
			return agentsdk.ConversationToolResult{}, conversationError("conflict", "tool_input_conflict")
		}
		seen := map[string]bool{}
		for index, tool := range prepared.ToolScope {
			if tool.Key != start.AllowedTools[index] || tool.Key == definition.Key || seen[tool.Key] || tool.Version == "" || tool.ActionKey == "" || tool.DefinitionHash == "" {
				return agentsdk.ConversationToolResult{}, conversationError("conflict", "tool_input_conflict")
			}
			seen[tool.Key] = true
		}
		countQuery, countArgs, countErr := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
			Projections(query.Project(query.CountAll())).
			Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", conversationOwner(claim.Authority)), query.Equal("source_run_id", claim.Run.ID))).
			Build()
		if countErr != nil {
			return agentsdk.ConversationToolResult{}, countErr
		}
		children := 0
		if err := tx.QueryRowContext(ctx, countQuery, countArgs...).Scan(&children); err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		if children >= agentsdk.ConversationTaskMaxChildrenPerRun {
			return agentsdk.ConversationToolResult{}, conversationError("conflict", "task_child_limit")
		}
		if err := s.checkConversationQueueCapacity(ctx, tx, claim.Authority); err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		prepared.ID = "task_" + conversationStringHash(call.IdempotencyKey)[:32]
		prepared.Status = agentsdk.ConversationTaskStatusQueued
		prepared.CreatedAt, prepared.UpdatedAt = now, now
		prepared.GoalProgress = agentsdk.ConversationGoalProgress{Revision: 1, Status: agentsdk.ConversationGoalStatusActive, Phase: "queued", CompletedItems: []string{}, RemainingItems: append([]string(nil), prepared.Brief.CompletionConditions...), UpdatedAt: now}
		requestHash, hashErr := conversationValueHash([]any{call.Definition, call.Call})
		if hashErr != nil {
			return agentsdk.ConversationToolResult{}, fmt.Errorf("hash Conversation Task Tool request: %w", hashErr)
		}
		columns, values := conversationTaskInsertProjection(claim.Authority, prepared, requestHash)
		q, args, buildErr := query.NewInsertBuilder(s.store.Renderer(), conversationTaskTable).Columns(columns...).Values(values...).Build()
		if err := conversationExec(ctx, tx, q, args, buildErr); err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		content, err := conversationAPIJSON(map[string]any{"task": conversationTaskReceipt(prepared)})
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return agentsdk.ConversationToolResult{
			Completion: "accepted", Status: "completed", ResourceID: prepared.ID,
			Content: content,
		}, nil
	})
	return result, err
}

func (s *ConversationStore) AcceptScheduledConversationTask(ctx context.Context, in agentsdk.ScheduledConversationTaskRequest, prepared agentsdk.ConversationTask) (agentsdk.ScheduledConversationTaskReceipt, error) {
	var out agentsdk.ScheduledConversationTaskReceipt
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(in.Authority); err != nil {
			return err
		}
		expectedBrief := agentsdk.DefaultConversationTaskBrief(in.Input.Goal)
		if in.Input.Brief != nil {
			expectedBrief = canonicalConversationTaskBrief(*in.Input.Brief)
		}
		if prepared.Brief == nil {
			prepared.Brief = &expectedBrief
		}
		if prepared.AgreementRevision == 0 {
			prepared.AgreementRevision = 1
		}
		if prepared.CompletionMode == "" {
			prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeLegacyResponse
			if in.Input.Brief != nil {
				prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeAssessed
			}
		}
		briefEqual, compareErr := conversationValuesEqual(*prepared.Brief, expectedBrief)
		if compareErr != nil {
			return fmt.Errorf("compare scheduled Conversation Task brief: %w", compareErr)
		}
		if prepared.ID != "" || prepared.Status != "" || prepared.ExecutionRunID != "" || len(prepared.InputContent) != 0 || prepared.SourceConversationID != in.ConversationID || prepared.SourceRunID != in.SourceRunID ||
			prepared.Goal != in.Input.Goal || prepared.Input != in.Input.Input || prepared.Budget != in.Input.Budget || !briefEqual || prepared.AgreementRevision != 1 || !equalConversationFollowUpScope(prepared.FollowUp, in.Input.FollowUp) || !equalConversationTaskTools(prepared, in.Input.AllowedTools) {
			return conversationError("conflict", "scheduled_task_input_conflict")
		}
		conversation, err := s.get(ctx, tx, in.ConversationID, in.Authority)
		if err != nil {
			return err
		}
		if in.SourceRunID != "" {
			if _, err := s.runRow(ctx, tx, conversation.ID, in.SourceRunID, in.Authority); err != nil {
				return err
			}
		}
		requestHash, err := conversationValueHash(in)
		if err != nil {
			return fmt.Errorf("hash scheduled Conversation Task request: %w", err)
		}
		prepared.ID = "task_" + conversationStringsHash(conversationOwner(in.Authority), in.IdempotencyKey)[:32]
		prepared.Status = agentsdk.ConversationTaskStatusQueued
		readExisting := func() (conversationTaskRow, error) {
			statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(in.Authority), prepared.ID)).Build()
			if buildErr != nil {
				return conversationTaskRow{}, buildErr
			}
			return scanConversationTask(tx.QueryRowContext(ctx, statement, args...))
		}
		if existing, existingErr := readExisting(); existingErr == nil {
			if existing.requestHash != requestHash || conversationOwner(existing.authority) != conversationOwner(in.Authority) || existing.schedule == nil || existing.schedule.PlanID != in.PlanID || existing.schedule.SchedulerRunID != in.SchedulerRunID || !existing.schedule.ScheduledFor.Equal(in.ScheduledFor) {
				return conversationError("conflict", "scheduled_task_idempotency_conflict")
			}
			out.Task, out.Replay = existing.task, true
			return nil
		} else {
			var coded *agentsdk.Error
			if !errors.As(existingErr, &coded) || coded.Code != "agent.conversation.task_not_found" {
				return existingErr
			}
		}
		if err := s.checkConversationQueueCapacity(ctx, tx, in.Authority); err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		prepared.CreatedAt, prepared.UpdatedAt = now, now
		prepared.GoalProgress = agentsdk.ConversationGoalProgress{Revision: 1, Status: agentsdk.ConversationGoalStatusActive, Phase: "queued", CompletedItems: []string{}, RemainingItems: append([]string(nil), prepared.Brief.CompletionConditions...), UpdatedAt: now}
		columns, values := conversationTaskInsertProjection(in.Authority, prepared, requestHash)
		columns = append(columns, "scheduled_plan_id", "scheduler_run_id", "scheduled_for")
		values = append(values, in.PlanID, in.SchedulerRunID, in.ScheduledFor.UnixMilli())
		statement, args, buildErr := query.NewInsertBuilder(s.store.Renderer(), conversationTaskTable).Columns(columns...).Values(values...).OnConflictDoNothing("record_kind", "owner_key", "task_id").Build()
		if buildErr != nil {
			return buildErr
		}
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 1 {
			out.Task = prepared
			return nil
		}
		if inserted != 0 {
			return conversationError("conflict", "scheduled_task_idempotency_conflict")
		}
		existing, err := readExisting()
		if err != nil {
			return err
		}
		if existing.requestHash != requestHash || conversationOwner(existing.authority) != conversationOwner(in.Authority) || existing.schedule == nil || existing.schedule.PlanID != in.PlanID || existing.schedule.SchedulerRunID != in.SchedulerRunID || !existing.schedule.ScheduledFor.Equal(in.ScheduledFor) {
			return conversationError("conflict", "scheduled_task_idempotency_conflict")
		}
		out.Task, out.Replay = existing.task, true
		return nil
	})
	return out, err
}

func (s *ConversationStore) AcceptBusinessEventConversationTask(ctx context.Context, in agentsdk.BusinessEventConversationTaskRequest, prepared agentsdk.ConversationTask) (agentsdk.BusinessEventConversationTaskReceipt, error) {
	var out agentsdk.BusinessEventConversationTaskReceipt
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(in.Authority); err != nil {
			return err
		}
		expectedBrief := agentsdk.DefaultConversationTaskBrief(in.Input.Goal)
		if in.Input.Brief != nil {
			expectedBrief = canonicalConversationTaskBrief(*in.Input.Brief)
		}
		if prepared.Brief == nil {
			prepared.Brief = &expectedBrief
		}
		if prepared.AgreementRevision == 0 {
			prepared.AgreementRevision = 1
		}
		if prepared.CompletionMode == "" {
			prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeLegacyResponse
			if in.Input.Brief != nil {
				prepared.CompletionMode = agentsdk.ConversationTaskCompletionModeAssessed
			}
		}
		expectedEvent := agentsdk.ConversationTaskBusinessEvent{
			Source: in.Source, Rule: in.Rule, Execution: agentsdk.ConversationBusinessEventExecutionIdentity{TenantID: in.Authority.TenantID, UserID: in.Authority.UserID, RoleKey: in.Authority.RoleKey}, IdempotencyKey: in.IdempotencyKey, Mode: in.Mode,
			TargetAgentID: in.AgentID, RelatedTaskID: in.RelatedTaskID,
		}
		briefEqual, compareErr := conversationValuesEqual(*prepared.Brief, expectedBrief)
		if compareErr != nil {
			return fmt.Errorf("compare Business Event Conversation Task brief: %w", compareErr)
		}
		eventEqual := false
		if prepared.BusinessEvent != nil {
			eventEqual, compareErr = conversationValuesEqual(*prepared.BusinessEvent, expectedEvent)
			if compareErr != nil {
				return fmt.Errorf("compare Business Event Conversation Task identity: %w", compareErr)
			}
		}
		if prepared.ID != "" || prepared.Status != "" || prepared.ExecutionRunID != "" || len(prepared.InputContent) != 0 || prepared.SourceConversationID != in.ConversationID || prepared.SourceRunID != "" ||
			prepared.Goal != in.Input.Goal || prepared.Input != in.Input.Input || prepared.Budget != in.Input.Budget || !briefEqual ||
			prepared.AgreementRevision != 1 || prepared.FollowUp != nil || prepared.BusinessEvent == nil || !eventEqual ||
			prepared.Agent == nil || prepared.Agent.ID != in.AgentID || !equalConversationTaskTools(prepared, in.Input.AllowedTools) {
			return conversationError("conflict", "business_event_task_input_conflict")
		}
		conversation, err := s.get(ctx, tx, in.ConversationID, in.Authority)
		if err != nil {
			return err
		}
		if conversation.AgentID != in.AgentID {
			return conversationError("conflict", "business_event_agent_mismatch")
		}
		if in.Mode == "wake" {
			statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(in.Authority), in.RelatedTaskID)).Build()
			if buildErr != nil {
				return buildErr
			}
			related, readErr := scanConversationTask(tx.QueryRowContext(ctx, statement, args...))
			if readErr != nil {
				return readErr
			}
			if related.task.SourceConversationID != in.ConversationID || related.task.Agent == nil || related.task.Agent.ID != in.AgentID {
				return conversationError("conflict", "business_event_related_task_mismatch")
			}
			if !related.task.Terminal() {
				return conversationError("conflict", "business_event_related_task_active")
			}
		}
		requestHash, err := conversationValueHash(in)
		if err != nil {
			return fmt.Errorf("hash Business Event Conversation Task request: %w", err)
		}
		prepared.ID = "task_" + conversationStringsHash("business_event", conversationOwner(in.Authority), in.IdempotencyKey)[:32]
		prepared.Status = agentsdk.ConversationTaskStatusQueued
		readExisting := func() (conversationTaskRow, error) {
			statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(in.Authority), prepared.ID)).Build()
			if buildErr != nil {
				return conversationTaskRow{}, buildErr
			}
			return scanConversationTask(tx.QueryRowContext(ctx, statement, args...))
		}
		if existing, existingErr := readExisting(); existingErr == nil {
			existingEventEqual := false
			if existing.task.BusinessEvent != nil {
				existingEventEqual, err = conversationValuesEqual(*existing.task.BusinessEvent, expectedEvent)
				if err != nil {
					return fmt.Errorf("compare replayed Business Event Conversation Task identity: %w", err)
				}
			}
			if existing.requestHash != requestHash || conversationOwner(existing.authority) != conversationOwner(in.Authority) || existing.schedule != nil || !existingEventEqual {
				return conversationError("conflict", "business_event_task_idempotency_conflict")
			}
			out.Task, out.Replay = existing.task, true
			return nil
		} else {
			var coded *agentsdk.Error
			if !errors.As(existingErr, &coded) || coded.Code != "agent.conversation.task_not_found" {
				return existingErr
			}
		}
		if err := s.checkConversationQueueCapacity(ctx, tx, in.Authority); err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		prepared.CreatedAt, prepared.UpdatedAt = now, now
		prepared.GoalProgress = agentsdk.ConversationGoalProgress{Revision: 1, Status: agentsdk.ConversationGoalStatusActive, Phase: "queued", CompletedItems: []string{}, RemainingItems: append([]string(nil), prepared.Brief.CompletionConditions...), UpdatedAt: now}
		columns, values := conversationTaskInsertProjection(in.Authority, prepared, requestHash)
		statement, args, buildErr := query.NewInsertBuilder(s.store.Renderer(), conversationTaskTable).Columns(columns...).Values(values...).OnConflictDoNothing("record_kind", "owner_key", "task_id").Build()
		if buildErr != nil {
			return buildErr
		}
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 1 {
			out.Task = prepared
			return nil
		}
		if inserted != 0 {
			return conversationError("conflict", "business_event_task_idempotency_conflict")
		}
		existing, err := readExisting()
		if err != nil {
			return err
		}
		existingEventEqual := false
		if existing.task.BusinessEvent != nil {
			existingEventEqual, err = conversationValuesEqual(*existing.task.BusinessEvent, expectedEvent)
			if err != nil {
				return fmt.Errorf("compare raced Business Event Conversation Task identity: %w", err)
			}
		}
		if existing.requestHash != requestHash || existing.schedule != nil || !existingEventEqual {
			return conversationError("conflict", "business_event_task_idempotency_conflict")
		}
		out.Task, out.Replay = existing.task, true
		return nil
	})
	return out, err
}

func equalConversationTaskTools(task agentsdk.ConversationTask, tools []string) bool {
	if len(task.ToolScope) != len(tools) {
		return false
	}
	for index, tool := range task.ToolScope {
		if tool.Key != tools[index] {
			return false
		}
	}
	return true
}

func equalConversationFollowUpScope(left, right *agentsdk.ConversationFollowUpScope) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.CompletionCondition == right.CompletionCondition
}

func (s *ConversationStore) ConversationTask(ctx context.Context, taskID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationTask, error) {
	if err := conversationAuthority(a); err != nil {
		return agentsdk.ConversationTask{}, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(a), taskID)).Build()
	if err != nil {
		return agentsdk.ConversationTask{}, err
	}
	row, err := scanConversationTask(s.store.Database().QueryRowContext(ctx, q, args...))
	return row.task, err
}

func conversationTaskStatus(status string) bool {
	switch status {
	case "", agentsdk.ConversationTaskStatusQueued, agentsdk.ConversationTaskStatusRunning, agentsdk.ConversationTaskStatusAwaitingReview, agentsdk.ConversationTaskStatusCompleted, agentsdk.ConversationTaskStatusFailed, agentsdk.ConversationTaskStatusCancelled:
		return true
	default:
		return false
	}
}

func conversationTaskPersistedStatus(status string) bool {
	return status != "" && conversationTaskStatus(status)
}

func (s *ConversationStore) ConversationTasks(ctx context.Context, in agentsdk.ConversationTaskQuery, a agentsdk.ConversationAuthority) (agentpersistence.ConversationTaskRecordPage, error) {
	out := agentpersistence.ConversationTaskRecordPage{Items: []agentsdk.ConversationTask{}, Complete: true}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if !executionText(in.Query, 256, false) || !conversationTaskStatus(in.Status) || len(in.Cursor) > 2048 || in.Limit < 1 || in.Limit > 20 || in.SourceConversationID != "" && !personalMemoryKey(in.SourceConversationID) {
		return out, conversationError("bad_request", "task_query_invalid")
	}
	key := in
	key.Cursor = ""
	hash, err := conversationValueHash(key)
	if err != nil {
		return out, fmt.Errorf("hash Conversation Task query: %w", err)
	}
	owner := conversationOwner(a)
	cursor := conversationTaskCursor{Owner: owner, Query: hash, Cutoff: time.Now().UnixMilli()}
	filters := []query.Predicate{conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", owner), query.LessThanOrEqual("created_at", cursor.Cutoff)}
	if in.Cursor != "" {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(in.Cursor)
		if decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "task_cursor_invalid"), fmt.Errorf("decode Conversation Task cursor base64: %w", decodeErr))
		}
		if decodeErr = unmarshalDurableJSON(raw, &cursor); decodeErr != nil {
			return out, errors.Join(conversationError("bad_request", "task_cursor_invalid"), fmt.Errorf("decode Conversation Task cursor: %w", decodeErr))
		}
		if cursor.Owner != owner || cursor.Query != hash || cursor.ID < 1 || cursor.Created < 1 || cursor.Cutoff < cursor.Created {
			return out, conversationError("bad_request", "task_cursor_invalid")
		}
		filters = append(filters, query.Or(query.LessThan("created_at", cursor.Created), query.And(query.Equal("created_at", cursor.Created), query.LessThan("id", cursor.ID))))
	}
	if in.Status != "" {
		filters = append(filters, query.Equal("status", in.Status))
	}
	if in.SourceConversationID != "" {
		filters = append(filters, query.Equal("source_conversation_id", in.SourceConversationID))
	}
	if in.Query != "" {
		term := strings.NewReplacer("~", "~~", "%", "~%", "_", "~_").Replace(strings.ToLower(strings.Join(strings.Fields(in.Query), " ")))
		filters = append(filters, query.LikeEscaped("search_goal", "%"+term+"%"))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(query.And(filters...)).OrderBy(query.Descending("created_at"), query.Descending("id")).Limit(in.Limit + 1).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if len(out.Items) >= in.Limit {
			out.Complete = false
			break
		}
		row, scanErr := scanConversationTask(rows)
		if scanErr != nil {
			return out, errorsJoinClose(scanErr, rows)
		}
		cursor.ID, cursor.Created = row.id, row.createdAt
		out.Items = append(out.Items, row.task)
	}
	if err = rows.Err(); err != nil {
		return out, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return out, err
	}
	if !out.Complete {
		raw, encodeErr := marshalDurableJSON(cursor)
		if encodeErr != nil {
			return out, encodeErr
		}
		out.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, nil
}

func (s *ConversationStore) transitionQueuedConversationTask(ctx context.Context, taskID string, a agentsdk.ConversationAuthority, resume bool) (agentsdk.ConversationTask, error) {
	var out agentsdk.ConversationTask
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(a), taskID)).Build()
		if err != nil {
			return err
		}
		row, err := scanConversationTask(tx.QueryRowContext(ctx, q, args...))
		if err != nil {
			return err
		}
		out = row.task
		from := out.Status
		if resume {
			if from == agentsdk.ConversationTaskStatusQueued {
				return nil
			}
			if from == agentsdk.ConversationTaskStatusAwaitingReview && out.ExecutionRunID != "" {
				appendConversationTaskPreviousRun(&out)
				out.ExecutionRunID = ""
			} else if from != agentsdk.ConversationTaskStatusCancelled || out.ExecutionRunID != "" {
				return conversationError("conflict", "task_resume_invalid")
			}
			if err = s.checkConversationQueueCapacity(ctx, tx, a); err != nil {
				return err
			}
			out.Status, out.ErrorCode, out.CompletedAt = agentsdk.ConversationTaskStatusQueued, "", nil
			out.CompletionEventID, out.CompletionEventSeq = "", 0
		} else {
			if out.Terminal() {
				return nil
			}
			if from != agentsdk.ConversationTaskStatusQueued || out.ExecutionRunID != "" {
				return conversationError("conflict", "task_cancel_invalid")
			}
			now := time.Now().UTC().Truncate(time.Millisecond)
			out.Status, out.CompletedAt = agentsdk.ConversationTaskStatusCancelled, &now
		}
		out.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		setConversationTaskGoalPhase(&out, out.UpdatedAt)
		q, args, err = setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), out).Set("updated_at", out.UpdatedAt.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(out)).Where(query.And(conversationTaskPredicate(conversationOwner(a), taskID), query.Equal("status", from))).Build()
		return conversationCAS(ctx, tx, q, args, err)
	})
	return out, err
}

func (s *ConversationStore) CancelQueuedConversationTask(ctx context.Context, taskID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationTask, error) {
	return s.transitionQueuedConversationTask(ctx, taskID, a, false)
}

func (s *ConversationStore) ResumeQueuedConversationTask(ctx context.Context, taskID string, a agentsdk.ConversationAuthority) (agentsdk.ConversationTask, error) {
	return s.transitionQueuedConversationTask(ctx, taskID, a, true)
}

func (s *ConversationStore) LaunchConversationTask(ctx context.Context, runtimeID string) (agentpersistence.ConversationTaskLaunch, bool, error) {
	return agentpersistence.ConversationTaskLaunch{}, false, conversationError("unavailable", "background_harness_admission_required")
}

func (s *ConversationStore) LaunchConversationTaskWithHarness(ctx context.Context, runtimeID string, decider enterpriseconversation.BackgroundRunAdmissionDecider) (agentpersistence.ConversationTaskLaunch, bool, error) {
	if decider == nil {
		return agentpersistence.ConversationTaskLaunch{}, false, conversationError("bad_request", "background_run_compiler_required")
	}
	return s.launchConversationTask(ctx, runtimeID, decider)
}

func (s *ConversationStore) launchConversationTask(ctx context.Context, runtimeID string, decider enterpriseconversation.BackgroundRunAdmissionDecider) (agentpersistence.ConversationTaskLaunch, bool, error) {
	var launch agentpersistence.ConversationTaskLaunch
	if decider == nil {
		return launch, false, conversationError("bad_request", "background_run_compiler_required")
	}
	// The worker spends almost all of its life with an empty queue. Avoid
	// opening a serializable transaction for that case: SQLite can otherwise
	// make the read transaction contend with large event writes from an
	// unrelated foreground run. The transaction below repeats the predicate,
	// so this hint does not participate in correctness or claiming.
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns("task_id").Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("runtime_id", runtimeID), query.Equal("status", agentsdk.ConversationTaskStatusQueued))).Limit(1).Build()
	if err != nil {
		return launch, false, err
	}
	var queuedTaskID string
	if err = s.store.Database().QueryRowContext(ctx, q, args...).Scan(&queuedTaskID); errors.Is(err, sql.ErrNoRows) {
		return launch, false, nil
	} else if err != nil {
		return launch, false, err
	}
	reader := newBackgroundLaunchBatchReader(s)
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		var cursor backgroundLaunchCursor
		for {
			batch, next, exhausted, readErr := reader.Read(ctx, tx, runtimeID, cursor)
			if readErr != nil {
				return readErr
			}
			for _, candidate := range batch.candidates {
				resolved, eligible, resolveErr := batch.Resolve(candidate)
				if resolveErr != nil {
					return resolveErr
				}
				if !eligible {
					continue
				}
				task, authority, conversation := resolved.task, resolved.authority, resolved.conversation
				now := time.Now().UTC().Truncate(time.Millisecond)
				plan, planErr := decider.DecideBackgroundRunAdmission(ctx, enterpriseconversation.BackgroundRunAdmissionRequest{
					Task: task, Conversation: conversation, Authority: authority, Delegation: resolved.delegation, ObservedAt: now,
				})
				if planErr != nil {
					return planErr
				}
				if plan.Task.ID != task.ID || plan.Task.Status != agentsdk.ConversationTaskStatusRunning || plan.Task.ExecutionRunID != plan.Run.ID ||
					plan.Conversation.ID != conversation.ID || plan.Conversation.Revision != conversation.Revision || plan.Message.RunID != plan.Run.ID || plan.Message.ConversationID != plan.Run.ConversationID ||
					plan.Run.BackgroundTask == nil || plan.Run.BackgroundTask.TaskID != task.ID || plan.Envelope.Validate() != nil || plan.Envelope.ID() != harness.RunID(plan.Run.ID) || plan.Envelope.Input().Contract() != "enterprise.conversation.run-input" {
					return conversationError("conflict", "background_run_plan_invalid")
				}
				expectedMode := harness.RunModeBackground
				if task.DelegationID != "" {
					expectedMode = harness.RunModeDelegated
					if resolved.delegation == nil || plan.Delegation == nil || plan.Delegation.ID != resolved.delegation.ID || plan.PreviousDelegationRevision != resolved.delegation.Revision || plan.Delegation.Revision != resolved.delegation.Revision+1 || plan.Delegation.Status != "running" {
						return conversationError("conflict", "background_delegation_plan_invalid")
					}
				} else if plan.Delegation != nil {
					return conversationError("conflict", "background_delegation_plan_invalid")
				}
				if plan.Envelope.Mode() != expectedMode {
					return conversationError("conflict", "background_harness_envelope_invalid")
				}
				run := conversationRunRow{Authority: authority, Run: plan.Run, HarnessEnvelope: cloneHarnessRunEnvelope(&plan.Envelope), Owner: enterpriseconversation.RunLeaseOwner(plan.Run.ID), Fence: 1}
				if err = captureConversationRunTrace(ctx, &run, now); err != nil {
					return err
				}
				if plan.Delegation != nil {
					if err = s.saveConversationDelegation(ctx, tx, *plan.Delegation, plan.PreviousDelegationRevision, authority); err != nil {
						return err
					}
				}
				// A background run joins the source history but never occupies the
				// foreground activity slot. New user messages can proceed while the
				// existing worker executes this independently.
				if err = s.save(ctx, tx, plan.Conversation, conversation.Revision, authority); err != nil {
					return err
				}
				if err = s.insertMessage(ctx, tx, plan.Message, authority); err != nil {
					return err
				}
				if err = s.event(ctx, tx, &run, "run.queued", map[string]any{"message_id": plan.Message.ID, "message_seq": plan.Message.Seq, "background_task_id": task.ID}); err != nil {
					return err
				}
				payload, payloadErr := conversationRunPayload(run)
				if payloadErr != nil {
					return payloadErr
				}
				harnessAdmission, admissionErr := newHarnessAdmissionRecord(harness.RunID(plan.Run.ID), &plan.Envelope)
				if admissionErr != nil {
					return admissionErr
				}
				if admissionErr = s.store.prepareHarnessChildAdmission(ctx, tx, agentRunKindConversation, conversationRunScopeKey(authority, conversation.ID), conversationRunTenantKey(authority), plan.Run.ID, &harnessAdmission); admissionErr != nil {
					return fmt.Errorf("admit Background child Run: %w", admissionErr)
				}
				baseColumns := appendConversationRunExecutionProjectionColumns([]string{"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq"})
				baseValues := appendConversationRunExecutionProjectionValues([]any{agentRunKindConversation, conversationRunScopeKey(authority, conversation.ID), conversationRunTenantKey(authority), run.Run.ID, run.Run.ClientMessageID, conversationOwner(authority), conversation.ID, authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, conversationRunAgentID(run.Run), run.Run.RequestHash, run.Run.Status, run.Owner, run.Fence, 0, run.EventSeq}, run.Run)
				columns := appendHarnessAdmissionColumns(baseColumns, "kernel_lease_owner", "kernel_fencing_token", "created_at", "updated_at", "payload_json")
				values := appendHarnessAdmissionValues(baseValues, harnessAdmission, run.Owner, run.Fence, run.Run.CreatedAt.UnixMilli(), run.Run.UpdatedAt.UnixMilli(), payload)
				q, args, err = query.NewInsertBuilder(s.store.Renderer(), agentRunTable).Columns(columns...).Values(values...).Build()
				if err = conversationExec(ctx, tx, q, args, err); err != nil {
					return err
				}
				if err = s.persistConversationReadyQueue(ctx, tx, conversationReadyCandidateFromRow(run), 0, run.Run.CreatedAt.UnixMilli(), run.Run.UpdatedAt.UnixMilli()); err != nil {
					return err
				}
				q, args, err = setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), plan.Task).Set("updated_at", now.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(plan.Task)).Where(query.And(conversationTaskPredicate(conversationOwner(authority), task.ID), query.Equal("status", agentsdk.ConversationTaskStatusQueued))).Build()
				if err = conversationCAS(ctx, tx, q, args, err); err != nil {
					return err
				}
				launch = agentpersistence.ConversationTaskLaunch{Task: plan.Task, Run: run.Run, Authority: authority}
				return nil
			}
			if exhausted {
				return nil
			}
			cursor = next
		}
	})
	return launch, launch.Task.ID != "", err
}

func scheduledConversationStoreKey(value string) bool {
	if value == "" || len(value) > 191 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character == 0x7f {
			return false
		}
	}
	return true
}

func (s *ConversationStore) finishConversationTask(ctx context.Context, tx *sql.Tx, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority, resultContent string) error {
	if run.BackgroundTask == nil || run.BackgroundTask.TaskID == "" {
		return nil
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(authority), run.BackgroundTask.TaskID)).Build()
	if err != nil {
		return err
	}
	row, err := scanConversationTask(tx.QueryRowContext(ctx, q, args...))
	if err != nil {
		return err
	}
	task := row.task
	executionConversationID := task.SourceConversationID
	if task.ExecutionConversationID != "" {
		executionConversationID = task.ExecutionConversationID
	}
	if executionConversationID != run.ConversationID {
		return conversationError("conflict", "task_run_changed")
	}
	if conversationOwner(row.authority) != conversationOwner(authority) || task.Status != agentsdk.ConversationTaskStatusRunning || task.ExecutionRunID != run.ID {
		return conversationError("conflict", "task_run_changed")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	task.Status, task.ResultMessageID, task.ErrorCode, task.UpdatedAt, task.CompletedAt = agentsdk.ConversationTaskStatusFailed, run.AssistantMessageID, run.ErrorCode, now, &now
	if run.Status == "completed" {
		task.Status = agentsdk.ConversationTaskStatusCompleted
		if task.DelegationID == "" && task.FollowUp == nil {
			task.Status = agentsdk.ConversationTaskStatusAwaitingReview
			task.CompletedAt = nil
			if err = s.finishConversationTaskCompletion(ctx, tx, row.authority, &task, run, resultContent); err != nil {
				return err
			}
			if task.Completion != nil && task.Completion.Verification.Ready && task.Completion.Submission.AgreementRevision == max(1, task.AgreementRevision) {
				task.Status = agentsdk.ConversationTaskStatusCompleted
				task.CompletedAt = &now
			}
		}
	} else if run.Status == "cancelled" {
		task.Status = agentsdk.ConversationTaskStatusCancelled
	}
	if err = s.closeConversationTaskPlan(ctx, tx, conversationOwner(row.authority), &task, run); err != nil {
		return err
	}
	setConversationTaskGoalPhase(&task, now)
	// Finish has already inserted run.<terminal> in this transaction. Keep its
	// stable owner-scoped event reference on the task in the same CAS write;
	// retrying Finish cannot create a second event or overwrite this receipt.
	if task.Status == agentsdk.ConversationTaskStatusAwaitingReview {
		task.CompletionEventID, task.CompletionEventSeq = "", 0
	} else {
		task.CompletionEventSeq = run.LastEventSeq
		task.CompletionEventID = "task_event_" + conversationStringsHash(task.ID, run.ID, strconv.FormatInt(run.LastEventSeq, 10), run.Status)[:32]
	}
	row.task = task
	if task, err = s.recordConversationFollowUpTerminal(ctx, tx, row, run, resultContent, now); err != nil {
		return err
	}
	if err = s.finishConversationDelegation(ctx, tx, task, run, authority); err != nil {
		return err
	}
	q, args, err = setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), task).Set("updated_at", now.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(task)).Where(query.And(conversationTaskPredicate(conversationOwner(row.authority), task.ID), query.Equal("status", agentsdk.ConversationTaskStatusRunning))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *ConversationStore) resumeConversationTask(ctx context.Context, tx *sql.Tx, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority) error {
	if run.BackgroundTask == nil || run.BackgroundTask.TaskID == "" || run.Status != "queued" {
		return nil
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(authority), run.BackgroundTask.TaskID)).Build()
	if err != nil {
		return err
	}
	row, err := scanConversationTask(tx.QueryRowContext(ctx, q, args...))
	if err != nil {
		return err
	}
	task := row.task
	if task.Status == agentsdk.ConversationTaskStatusRunning {
		return nil
	}
	if task.ExecutionRunID != run.ID || task.Status != agentsdk.ConversationTaskStatusFailed && task.Status != agentsdk.ConversationTaskStatusCancelled {
		return conversationError("conflict", "task_resume_invalid")
	}
	from := task.Status
	task.Status, task.ErrorCode, task.CompletedAt, task.ResultMessageID = agentsdk.ConversationTaskStatusRunning, "", nil, ""
	task.CompletionEventID, task.CompletionEventSeq, task.UpdatedAt = "", 0, time.Now().UTC().Truncate(time.Millisecond)
	setConversationTaskGoalPhase(&task, task.UpdatedAt)
	q, args, err = setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), task).Set("updated_at", task.UpdatedAt.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(task)).Where(query.And(conversationTaskPredicate(conversationOwner(authority), task.ID), query.Equal("status", from))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

var _ agentpersistence.ConversationTaskMutationRepository = (*ConversationStore)(nil)
var _ agentpersistence.ConversationTaskWorkerRepository = (*ConversationStore)(nil)
var _ agentpersistence.ConversationTaskReadRepository = (*ConversationStore)(nil)
var _ agentpersistence.ConversationTaskControlRepository = (*ConversationStore)(nil)
