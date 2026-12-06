package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrBackgroundRunAdmissionInvalid = errors.New("background Conversation Run admission invalid")

type BackgroundRunAdmissionRequest struct {
	Task                 agentsdk.ConversationTask
	Conversation         agentsdk.Conversation
	Authority            agentsdk.ConversationAuthority
	Delegation           *agentsdk.ConversationDelegation
	CompletionDataSchema json.RawMessage
	ObservedAt           time.Time
}

type BackgroundRunAdmissionDecision struct {
	Task                       agentsdk.ConversationTask
	Conversation               agentsdk.Conversation
	Delegation                 *agentsdk.ConversationDelegation
	PreviousDelegationRevision int64
	Run                        agentsdk.ConversationRun
	Message                    agentsdk.ConversationMessage
	Envelope                   harness.RunEnvelope
}

type BackgroundRunAdmissionDecider interface {
	DecideBackgroundRunAdmission(context.Context, BackgroundRunAdmissionRequest) (BackgroundRunAdmissionDecision, error)
}

type BackgroundRunAdmissionPolicy struct{}

func NewBackgroundRunAdmissionPolicy() *BackgroundRunAdmissionPolicy {
	return &BackgroundRunAdmissionPolicy{}
}

func (policy *BackgroundRunAdmissionPolicy) Decide(request BackgroundRunAdmissionRequest) (BackgroundRunAdmissionDecision, error) {
	if policy == nil {
		return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
	}
	task, conversation, authority := request.Task, request.Conversation, request.Authority
	now := request.ObservedAt.UTC().Truncate(time.Millisecond)
	if !authority.Known || strings.TrimSpace(authority.RuntimeID) == "" || strings.TrimSpace(authority.TenantID) == "" || strings.TrimSpace(authority.UserID) == "" ||
		strings.TrimSpace(task.ID) == "" || task.Status != agentsdk.ConversationTaskStatusQueued || strings.TrimSpace(task.SourceConversationID) == "" || task.Brief == nil || task.Brief.Version < 1 ||
		strings.TrimSpace(conversation.ID) == "" || conversation.Archived || conversation.ActiveRunID != "" || now.IsZero() {
		return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
	}
	executionConversationID := task.SourceConversationID
	if task.ExecutionConversationID != "" {
		executionConversationID = task.ExecutionConversationID
	}
	if conversation.ID != executionConversationID || conversation.RuntimeID != "" && conversation.RuntimeID != authority.RuntimeID || conversation.TenantID != "" && conversation.TenantID != authority.TenantID || conversation.UserID != "" && conversation.UserID != authority.UserID {
		return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
	}
	if task.CompletionMode == agentsdk.ConversationTaskCompletionModeAssessed && task.DelegationID == "" && task.FollowUp == nil && len(request.CompletionDataSchema) > 0 && !json.Valid(request.CompletionDataSchema) {
		return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
	}

	planVersion := int64(0)
	if task.Plan != nil {
		planVersion = task.Plan.Version
	}
	generation, err := stableBackgroundDigest(struct {
		AgreementRevision int64 `json:"agreement_revision"`
		BriefVersion      int64 `json:"brief_version"`
		PreviousRuns      int   `json:"previous_runs"`
	}{max(1, task.AgreementRevision), task.Brief.Version, len(task.PreviousExecutionRuns)})
	if err != nil {
		return BackgroundRunAdmissionDecision{}, fmt.Errorf("%w: generation: %w", ErrBackgroundRunAdmissionInvalid, err)
	}
	runIdentity, err := stableBackgroundDigest(struct {
		RuntimeID      string `json:"runtime_id"`
		TenantID       string `json:"tenant_id"`
		UserID         string `json:"user_id"`
		RoleKey        string `json:"role_key"`
		TaskID         string `json:"task_id"`
		Generation     string `json:"generation"`
		ConversationID string `json:"conversation_id"`
	}{authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, task.ID, generation, conversation.ID})
	if err != nil {
		return BackgroundRunAdmissionDecision{}, fmt.Errorf("%w: Run identity: %w", ErrBackgroundRunAdmissionInvalid, err)
	}
	requestHash, err := stableBackgroundDigest(struct {
		TaskID            string                               `json:"task_id"`
		Goal              string                               `json:"goal"`
		Input             string                               `json:"input"`
		InputContent      []agentsdk.ConversationContentBlock  `json:"input_content,omitempty"`
		Brief             *agentsdk.ConversationTaskBrief      `json:"brief"`
		AgreementRevision int64                                `json:"agreement_revision"`
		Plan              *agentsdk.ConversationPlan           `json:"plan,omitempty"`
		ToolScope         []agentsdk.ConversationTaskToolScope `json:"tool_scope"`
		Budget            agentsdk.ConversationTaskBudget      `json:"budget"`
		Model             *agentsdk.ConversationModelSelection `json:"model,omitempty"`
		FollowUp          *agentsdk.ConversationFollowUpScope  `json:"follow_up,omitempty"`
	}{task.ID, task.Goal, task.Input, task.InputContent, task.Brief, task.AgreementRevision, task.Plan, task.ToolScope, task.Budget, task.Model, task.FollowUp})
	if err != nil {
		return BackgroundRunAdmissionDecision{}, fmt.Errorf("%w: request identity: %w", ErrBackgroundRunAdmissionInvalid, err)
	}
	runID := "crun_" + runIdentity[:32]
	clientMessageID := "background_" + task.ID + "_" + generation[:12]
	messageIdentity, err := stableBackgroundDigest(struct {
		RunID string `json:"run_id"`
		Kind  string `json:"kind"`
	}{runID, "background-input"})
	if err != nil {
		return BackgroundRunAdmissionDecision{}, fmt.Errorf("%w: Message identity: %w", ErrBackgroundRunAdmissionInvalid, err)
	}
	messageText := agentsdk.ConversationTaskPrompt(task)
	contentBlocks := []agentsdk.ConversationContentBlock(nil)
	if len(task.InputContent) > 0 {
		contentBlocks = make([]agentsdk.ConversationContentBlock, 0, len(task.InputContent)+1)
		contentBlocks = append(contentBlocks, agentsdk.ConversationContentBlock{Type: "text", Text: messageText})
		contentBlocks = append(contentBlocks, task.InputContent...)
	}
	run := agentsdk.ConversationRun{
		Agent: task.Agent, Lifecycle: task.Lifecycle, ID: runID, ConversationID: conversation.ID, ClientMessageID: clientMessageID,
		RequestHash: requestHash, Status: "queued", UserSeq: conversation.LastSeq + 1,
		WriteScope: &agentsdk.ConversationWriteScope{BackgroundTasks: true},
		BackgroundTask: &agentsdk.ConversationTaskExecution{
			TaskID: task.ID, Model: task.Model, BriefVersion: task.Brief.Version, AgreementRevision: max(1, task.AgreementRevision), Lifecycle: task.Lifecycle,
			CompletionDataSchema: append(json.RawMessage(nil), request.CompletionDataSchema...), PlanVersion: planVersion, CompletionMode: task.CompletionMode,
			ToolScope: append([]agentsdk.ConversationTaskToolScope(nil), task.ToolScope...), Budget: task.Budget, FollowUp: task.FollowUp,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	message := agentsdk.ConversationMessage{
		ID: "msg_" + messageIdentity[:32], ConversationID: conversation.ID, RunID: run.ID, Seq: run.UserSeq, Role: "user", Content: messageText,
		ContentBlocks: contentBlocks, BackgroundTaskID: task.ID, CreatedAt: now,
	}

	var delegation *agentsdk.ConversationDelegation
	previousDelegationRevision := int64(0)
	if task.DelegationID != "" {
		if request.Delegation == nil || request.Delegation.ID != task.DelegationID || request.Delegation.Status != "accepted" || request.Delegation.TaskID != task.ID ||
			task.Agent == nil || task.Agent.ID != request.Delegation.ToAgentID || task.Brief.Version != request.Delegation.Brief.Version || task.ExecutionConversationID != request.Delegation.ConversationID {
			return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
		}
		value := *request.Delegation
		previousDelegationRevision = value.Revision
		value.Status, value.Revision, value.UpdatedAt = "running", value.Revision+1, now
		delegation = &value
		run.BackgroundTask.Handoff = task.Handoff
		run.BackgroundTask.InputSource = task.InputSource
		run.BackgroundTask.Requirements = task.Requirements
		run.BackgroundTask.Dependencies = append([]agentsdk.ConversationTaskDependency(nil), task.Dependencies...)
		run.BackgroundTask.DelegationID = task.DelegationID
	} else if request.Delegation != nil {
		return BackgroundRunAdmissionDecision{}, ErrBackgroundRunAdmissionInvalid
	}

	conversation.LastSeq = message.Seq
	task.Status, task.ExecutionRunID, task.UpdatedAt = agentsdk.ConversationTaskStatusRunning, run.ID, now
	setBackgroundGoalExecuting(&task, now)
	return BackgroundRunAdmissionDecision{
		Task: task, Conversation: conversation, Delegation: delegation, PreviousDelegationRevision: previousDelegationRevision,
		Run: run, Message: message,
	}, nil
}

func stableBackgroundDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(harness.NewDigest(raw)), nil
}

func setBackgroundGoalExecuting(task *agentsdk.ConversationTask, now time.Time) {
	task.GoalProgress.Revision = max(1, task.GoalProgress.Revision+1)
	task.GoalProgress.Status = agentsdk.ConversationGoalStatusActive
	task.GoalProgress.Phase = "executing"
	task.GoalProgress.Blocker = ""
	task.GoalProgress.UpdatedAt = now
	if task.GoalProgress.CompletedItems == nil {
		task.GoalProgress.CompletedItems = []string{}
	}
	if len(task.GoalProgress.RemainingItems) == 0 && task.Brief != nil {
		task.GoalProgress.RemainingItems = append([]string(nil), task.Brief.CompletionConditions...)
	}
}
