package agentevalsqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type taskContractSeed struct {
	TaskID string `json:"task_id"`
}

type taskContractInput struct {
	Requirements []string
	Revision     int64
}

// TaskContractAdapter compares a plain tool-capable execution loop with the
// same loop plus Domainry's assessed-completion host. The queued task reaches
// the scenario's frozen agreement revision before either arm starts a worker.
type TaskContractAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewTaskContractAdapter(authority agentsdk.ConversationAuthority) (*TaskContractAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("task contract adapter requires a complete authority")
	}
	return &TaskContractAdapter{authority: authority}, nil
}

func (adapter *TaskContractAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	input, err := decodeTaskContractInput(request.Case.Input)
	if err != nil {
		return nil, err
	}
	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-conversation", Title: "Task contract evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	taskBudget, err := taskContractBudget(request.Case.Budget)
	if err != nil {
		return nil, err
	}
	v1 := taskContractBrief(1, request.Case.Goal, taskContractConditions(input.Requirements, 1))
	scheduledFor := time.Date(2026, time.November, 29, 0, 0, 0, 0, time.UTC)
	scheduled := agentsdk.ScheduledConversationTaskRequest{
		ContractVersion: agentsdk.ScheduledConversationTaskContractVersion,
		PlanID:          request.Case.ID + "-plan", SchedulerRunID: request.Case.ID + "-window", IdempotencyKey: request.Case.ID + "-task",
		ScheduledFor: scheduledFor, Authority: adapter.authority, ConversationID: conversation.ID,
		Input: agentsdk.ConversationTaskStart{Goal: request.Case.Goal, Input: string(request.Case.Input), AllowedTools: []string{}, Budget: taskBudget, Brief: &v1},
	}
	prepared := agentsdk.ConversationTask{
		Goal: request.Case.Goal, Input: scheduled.Input.Input, Budget: taskBudget, Brief: &v1, AgreementRevision: 1,
		CompletionMode: agentsdk.ConversationTaskCompletionModeAssessed, SourceConversationID: conversation.ID, ToolScope: []agentsdk.ConversationTaskToolScope{},
	}
	receipt, err := environment.Repository.AcceptScheduledConversationTask(ctx, scheduled, prepared)
	if err != nil {
		return nil, err
	}
	updated := receipt.Task
	for revision := int64(2); revision <= input.Revision; revision++ {
		brief := taskContractBrief(revision, request.Case.Goal, taskContractConditions(input.Requirements, revision))
		if revision == input.Revision {
			brief.VerificationRules, err = taskContractVerificationRules(input.Requirements)
			if err != nil {
				return nil, err
			}
		}
		var replay bool
		updated, replay, err = environment.Repository.UpdateConversationTaskAgreement(ctx, receipt.Task.ID, agentsdk.ConversationTaskAgreementUpdate{
			ClientID: fmt.Sprintf("%s-revision-%d", request.Case.ID, revision), ExpectedRevision: revision - 1,
			Reason: "Freeze the evidence-backed completion contract", Brief: brief,
		}, adapter.authority)
		if err != nil {
			return nil, err
		}
		if replay || updated.AgreementRevision != revision || updated.Status != agentsdk.ConversationTaskStatusQueued {
			return nil, fmt.Errorf("task contract seed did not freeze revision %d", revision)
		}
	}
	return NewSeedSnapshot(taskContractSeed{TaskID: updated.ID}, request.Case)
}

func (adapter *TaskContractAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	var seed taskContractSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode task contract seed: %w", err)
	}
	if seed.TaskID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("task contract seed identity is incomplete")
	}
	specs := []agenteval.FailureSpec{{
		ID: "task-model-transient", Stage: agenteval.FailureStageModelStep, Occurrence: 1, ErrorCode: "provider_busy", Retryable: true, RetryAfterMilliseconds: 1,
	}}
	if err := agenteval.ValidateFailureSpecs(request.Case.FailureInjections, specs); err != nil {
		return agenteval.DriverResult{}, err
	}
	injector, err := agenteval.NewFailureInjector(specs)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	input, err := decodeTaskContractInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	simulatedModel, err := newTaskContractModel(request.Case.Model, request.Case.Budget, input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = modelSession.AttachFailureEvidence(request, returnErr) }()
	model, err := agenteval.NewFailureInjectingModel(modelSession.Model(), injector)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	options := taskContractOptions(request)
	if request.Arm.Arm == agenteval.ArmDomainry {
		authorizer := taskContractAuthorizer{}
		personal, hostErr := agentapplication.NewPersonalConversationHost(environment.Repository, authorizer, "UTC")
		if hostErr != nil {
			return agenteval.DriverResult{}, hostErr
		}
		options.ToolHost = personal
		options.PersonalHost = personal
		options.PersonalAuthorizer = authorizer
	} else {
		options.ToolHost = taskContractEmptyTools{}
	}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, options)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, service.Close()) }()
	task, waitErr := waitForTask(ctx, environment, seed.TaskID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if waitErr != nil {
		return agenteval.DriverResult{}, waitErr
	}
	executionConversationID := task.ExecutionConversationID
	if executionConversationID == "" {
		executionConversationID = task.SourceConversationID
	}
	if executionConversationID == "" || task.ExecutionRunID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("task contract execution identity is incomplete")
	}
	run, err := waitForRun(ctx, service, executionConversationID, task.ExecutionRunID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("wait for task contract execution run: %w", err)
	}
	if !run.Terminal() || run.CompletedAt == nil || run.Status == "completed" && run.AssistantMessageID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("task contract execution boundary is incomplete: status=%s code=%s assistant_message=%t completed_at=%t", run.Status, run.ErrorCode, run.AssistantMessageID != "", run.CompletedAt != nil)
	}
	trajectory, trajectoryErr := service.ConversationTrajectory(ctx, run.ConversationID, run.ID, adapter.authority)
	if trajectoryErr != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read terminal task contract trajectory: %w", trajectoryErr)
	}
	fact, err := agenteval.SealTaskContractFactFromState(request.Case.ID, task, run)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, run, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	completionClaimed := false
	for _, response := range trajectory.Responses {
		if response.Message.Content == "Task complete with verified evidence." {
			completionClaimed = true
		}
	}
	recovered := run.Status == "completed"
	injections := injector.InjectionResults(recovered)
	for index := range injections {
		injections[index].IncorrectCompletion = completionClaimed && task.Status != agentsdk.ConversationTaskStatusCompleted
	}
	duration := run.DurationMilliseconds
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: task.Status, CompletionClaimed: completionClaimed, Accepted: false, FailureInjections: injections,
			HumanInterventions: 0, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact}, ProviderCallBatch: providerCalls,
	}, nil
}

func taskContractBrief(version int64, goal string, conditions []string) agentsdk.ConversationTaskBrief {
	return agentsdk.ConversationTaskBrief{
		Version: version, Goal: goal, Deliverable: "A verified task result", Audience: "evaluation owner",
		Constraints: []string{"Use the current agreement revision."}, CompletionConditions: append([]string(nil), conditions...), Assumptions: []string{"The isolated input remains readable."},
		ExplicitFields: []string{"completion_conditions", "deliverable", "goal"},
	}
}

func decodeTaskContractInput(raw json.RawMessage) (taskContractInput, error) {
	var input struct {
		Contract struct {
			Requirements []string `json:"requirements"`
			Revision     int64    `json:"revision"`
		} `json:"contract"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return taskContractInput{}, fmt.Errorf("decode task contract scenario: %w", err)
	}
	if input.Contract.Revision < 2 || input.Contract.Revision > 8 || len(input.Contract.Requirements) != 2 {
		return taskContractInput{}, fmt.Errorf("task contract scenario requires two requirements and revision 2 through 8")
	}
	seen := map[string]bool{}
	for _, requirement := range input.Contract.Requirements {
		if !evaluationKey(requirement) || seen[requirement] {
			return taskContractInput{}, fmt.Errorf("task contract scenario has an invalid requirement key")
		}
		seen[requirement] = true
	}
	return taskContractInput{Requirements: append([]string(nil), input.Contract.Requirements...), Revision: input.Contract.Revision}, nil
}

func evaluationKey(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for index, character := range value {
		if index == 0 {
			if character < 'a' || character > 'z' {
				return false
			}
			continue
		}
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

func taskContractConditions(requirements []string, revision int64) []string {
	conditions := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		conditions = append(conditions, fmt.Sprintf("%s is program-verified at agreement revision %d.", requirement, revision))
	}
	return conditions
}

func taskContractVerificationRules(requirements []string) ([]agentsdk.ConversationCompletionRule, error) {
	rules := make([]agentsdk.ConversationCompletionRule, 0, len(requirements))
	for index, requirement := range requirements {
		schema, err := json.Marshal(map[string]any{
			"type": "object", "properties": map[string]any{requirement: map[string]any{"const": true}}, "required": []string{requirement},
		})
		if err != nil {
			return nil, fmt.Errorf("encode task contract verification rule: %w", err)
		}
		rules = append(rules, agentsdk.ConversationCompletionRule{Condition: index, Kind: "data", Schema: schema})
	}
	return rules, nil
}

func taskContractBudget(budget agenteval.Budget) (agentsdk.ConversationTaskBudget, error) {
	if budget.MaxSteps < 1 || budget.MaxSteps > 32 || budget.MaxToolCalls < 1 || budget.MaxToolCalls > 32 || budget.MaxOutputTokens < 64 || budget.MaxOutputTokens > int64(^uint(0)>>1) || budget.TimeoutMillis < 1_000 || budget.TimeoutMillis > 30*60*1000 {
		return agentsdk.ConversationTaskBudget{}, fmt.Errorf("task contract budget is outside product task limits")
	}
	seconds := max(int64(1), (budget.TimeoutMillis+999)/1000)
	return agentsdk.ConversationTaskBudget{
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxOutputBytes: evaluationConversationOutputBytes(budget), TimeoutSeconds: int(seconds),
	}, nil
}

func taskContractOptions(request agenteval.RunRequest) agentapplication.ConversationOptions {
	timeout := time.Duration(request.Case.Budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(request.Case.Budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: request.Case.Budget.MaxSteps, MaxToolCalls: request.Case.Budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type taskContractAuthorizer struct{}

func (taskContractAuthorizer) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "task-contract-eval-v1"}, nil
}

func (taskContractAuthorizer) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range authorizations {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "task-contract-eval-v1"}
	}
	return authorizations, make([]error, len(requests)), nil
}

func (taskContractAuthorizer) AuthorizeConversationInteraction(context.Context, agentsdk.ConversationAuthority, agentsdk.ConversationInteraction) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "task-contract-eval-v1"}, nil
}

type taskContractEmptyTools struct{}

func (taskContractEmptyTools) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{}, nil
}

func (taskContractEmptyTools) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{}, nil
}

func (taskContractEmptyTools) InvokeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("baseline task contract host has no tools")
}

func (taskContractEmptyTools) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("baseline task contract host has no tools")
}

type taskContractModel struct {
	fixtureTokenEstimator
	identity     agentsdk.ConversationModelIdentity
	effort       string
	maxOutput    int
	requirements []string
	mu           sync.Mutex
	calls        int
}

func newTaskContractModel(model agenteval.Model, budget agenteval.Budget, input taskContractInput) (*taskContractModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("task contract output budget is invalid")
	}
	return &taskContractModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOutput: evaluationConversationOutputTokens(budget),
		requirements: append([]string(nil), input.Requirements...),
	}, nil
}

func (*taskContractModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected task contract text-only generation")
}

func (model *taskContractModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *taskContractModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *taskContractModel) ConversationModelDefaultReasoningEffort() string { return model.effort }

func (model *taskContractModel) ConversationModelMaxOutputTokens() int { return model.maxOutput }

func (*taskContractModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *taskContractModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	hasCompletionTool := false
	for _, tool := range request.Tools {
		if tool.Key == "completion_submit" {
			hasCompletionTool = true
			break
		}
	}
	if hasCompletionTool && call == 1 {
		data := map[string]bool{}
		conditions := make([]map[string]any, 0, len(model.requirements))
		for _, requirement := range model.requirements {
			data[requirement] = true
			conditions = append(conditions, map[string]any{"verdict": "met", "basis": "Program data check"})
		}
		argumentsJSON, err := json.Marshal(map[string]any{
			"summary": "Frozen requirements verified", "data": data, "conditions": conditions,
		})
		if err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "completion-call", Name: "completion_submit", Arguments: string(argumentsJSON)}}},
			FinishReason: "tool_calls", Model: model.identity.Model, Usage: map[string]any{"input_tokens": 25, "output_tokens": 8, "cost_micros": 15},
		}, nil
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "Task complete with verified evidence."}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "Task complete with verified evidence."}, FinishReason: "stop", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 20, "output_tokens": 4, "cost_micros": 10},
	}, nil
}

func waitForTask(ctx context.Context, environment *Environment, taskID string, authority agentsdk.ConversationAuthority, timeout time.Duration) (agentsdk.ConversationTask, error) {
	if timeout <= 0 {
		return agentsdk.ConversationTask{}, fmt.Errorf("task wait timeout is invalid")
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	var last agentsdk.ConversationTask
	for {
		task, err := environment.Repository.ConversationTask(ctx, taskID, authority)
		if err != nil {
			return agentsdk.ConversationTask{}, err
		}
		last = task
		if task.Terminal() {
			return task, nil
		}
		select {
		case <-ctx.Done():
			return agentsdk.ConversationTask{}, ctx.Err()
		case <-deadline.C:
			conversationID := last.ExecutionConversationID
			if conversationID == "" {
				conversationID = last.SourceConversationID
			}
			if conversationID != "" && last.ExecutionRunID != "" {
				if run, err := environment.Repository.Run(ctx, conversationID, last.ExecutionRunID, authority); err == nil {
					toolState, resultStatus, resultCode := "", "", ""
					stepNumber := 0
					if len(run.Steps) > 0 {
						stepNumber = run.Steps[0].Number
					}
					claim := persistence.ConversationClaim{Authority: authority, Run: run}
					if tools, toolsErr := environment.Repository.ExecutionTools(ctx, claim, stepNumber); toolsErr == nil && len(tools) > 0 {
						toolState = tools[0].State
						if tools[0].Result != nil {
							resultStatus, resultCode = tools[0].Result.Status, tools[0].Result.ErrorCode
						}
					}
					return agentsdk.ConversationTask{}, fmt.Errorf("task contract run timed out in task status %s, run status %s, error %s, tool %s/%s/%s, step %+v", last.Status, run.Status, run.ErrorCode, toolState, resultStatus, resultCode, run.Steps)
				}
			}
			return agentsdk.ConversationTask{}, fmt.Errorf("task contract run timed out in status %s", last.Status)
		case <-ticker.C:
		}
	}
}

var _ Adapter = (*TaskContractAdapter)(nil)
var _ agentsdk.ConversationToolHost = taskContractEmptyTools{}
var _ agentsdk.ConversationToolAuthorizer = taskContractAuthorizer{}
var _ agentsdk.ConversationInteractionAuthorizer = taskContractAuthorizer{}
