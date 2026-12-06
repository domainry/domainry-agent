package application

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/capability"
	"github.com/domainry/domainry-tools-sdk/timeutil"
)

type PersonalConversationHost struct {
	artifacts             *ConversationService
	tasks                 *ConversationService
	repo                  persistence.ConversationRepository
	repositoryPorts       *conversationRepositoryPorts
	repositoryPortsFrozen bool
	history               persistence.ConversationHistoryRepository
	authorizer            agentsdk.ConversationToolAuthorizer
	timezone              *time.Location
	now                   func() time.Time
}

func NewPersonalConversationHost(repo persistence.ConversationRepository, authorizer agentsdk.ConversationToolAuthorizer, timezone string) (*PersonalConversationHost, error) {
	ports, err := compileConversationRepositoryPorts(repo, false)
	if err != nil {
		return nil, fmt.Errorf("compile Personal Conversation repository capabilities: %w", err)
	}
	history := ports.core.history
	if history == nil || authorizer == nil {
		return nil, fmt.Errorf("personal tools require history persistence and a host authorizer")
	}
	if timezone == "" {
		timezone = "UTC"
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid personal tool timezone")
	}
	return &PersonalConversationHost{repo: repo, repositoryPorts: ports, repositoryPortsFrozen: true, history: history, authorizer: authorizer, timezone: location, now: time.Now}, nil
}

func (h *PersonalConversationHost) repositoryCapabilities() *conversationRepositoryPorts {
	if h == nil {
		return &conversationRepositoryPorts{}
	}
	if h.repositoryPortsFrozen && h.repositoryPorts != nil {
		return h.repositoryPorts
	}
	if h.repo == nil {
		return &conversationRepositoryPorts{}
	}
	ports, err := compileConversationRepositoryPorts(h.repo, false)
	if err != nil {
		return &conversationRepositoryPorts{}
	}
	return ports
}

func (h *PersonalConversationHost) ConversationTools(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	definitions := []agentsdk.ConversationToolDefinition{}
	for _, definition := range append(agentPersonalConversationTools(), agentsdk.ArtifactConversationTools()...) {
		if h.supportsPersonalTool(definition) {
			definitions = append(definitions, definition)
		}
	}
	authorizations, err := newConversationToolAuthorizationCollection(h.authorizer).Authorize(ctx, a, definitions)
	if err != nil {
		return nil, err
	}
	granted := make(map[string]bool, len(definitions))
	for index, definition := range definitions {
		granted[definition.Key] = authorizations[index].Granted
	}
	out := make([]agentsdk.ConversationToolDefinition, 0, len(definitions))
	for _, definition := range definitions {
		if !granted[definition.Key] {
			continue
		}
		if (definition.Key == "artifact_edit" || definition.Key == "artifact_export") && !granted["artifact_read"] {
			continue
		}
		out = append(out, definition)
	}
	return out, nil
}

func (h *PersonalConversationHost) AuthorizeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if !h.supportsPersonalTool(in.Definition) {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	// The supplied definition is trusted only after matching source registration.
	known := false
	var run agentsdk.ConversationRun
	runLoaded := false
	if in.Definition.Key != "completion_submit" {
		for _, definition := range append(agentPersonalConversationTools(), agentsdk.ArtifactConversationTools()...) {
			if sameConversationToolDefinition(in.Definition, definition) {
				known = true
				break
			}
		}
	}
	if !in.Authority.Known {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	if in.ConversationID != "" {
		if _, err := h.repo.Get(ctx, in.ConversationID, in.Authority); err != nil {
			return agentsdk.ConversationToolAuthorization{}, err
		}
	}
	if in.Definition.Key == "completion_submit" && in.ConversationID != "" && in.RunID != "" {
		var runErr error
		run, runErr = h.repo.Run(ctx, in.ConversationID, in.RunID, in.Authority)
		if runErr != nil {
			return agentsdk.ConversationToolAuthorization{}, runErr
		}
		runLoaded = true
		if run.BackgroundTask != nil {
			contract, definitionErr := conversationTaskCompletionSubmitContract(run)
			if definitionErr != nil {
				return agentsdk.ConversationToolAuthorization{}, fmt.Errorf("compile run-bound completion_submit authorization: %w", definitionErr)
			}
			known = sameConversationToolDefinition(in.Definition, contract.Definition())
		}
	}
	if !known {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	auth, err := h.authorizer.AuthorizeConversationTool(ctx, in)
	if err == nil && auth.Granted && (in.Definition.Key == "artifact_edit" || in.Definition.Key == "artifact_export") {
		request, requestErr := artifactReadAuthorizationRequest(in)
		if requestErr != nil {
			return agentsdk.ConversationToolAuthorization{}, requestErr
		}
		readAuth, readErr := h.authorizer.AuthorizeConversationTool(ctx, request)
		if readErr != nil || !readAuth.Granted || readAuth.ConfirmationRequired {
			return agentsdk.ConversationToolAuthorization{}, readErr
		}
	}
	if err != nil || !auth.Granted || in.Definition.Effect != "write" || auth.ConfirmationRequired {
		return auth, err
	}
	// Identity permission permits access to this action. The separate, frozen
	// user scope or persisted confirmation permits this particular execution.
	auth.ConfirmationRequired = true
	if in.RunID == "" || in.ConversationID == "" {
		return auth, nil
	}
	if !runLoaded {
		run, err = h.repo.Run(ctx, in.ConversationID, in.RunID, in.Authority)
		if err != nil {
			return auth, err
		}
	}
	if run.WriteScope.Allows(in.Definition.Key) {
		auth.ConfirmationRequired = false
		return auth, nil
	}
	if in.Confirmation == nil {
		return auth, nil
	}
	claim := personalToolClaim(in)
	interactions := h.repositoryCapabilities().execution.interactions
	if interactions == nil {
		return auth, conversationFailure("unavailable", "interaction_unavailable")
	}
	record, found, err := interactions.ExecutionInteraction(ctx, claim, in.Step, in.Call.ID, "confirmation")
	if err != nil {
		return auth, err
	}
	i := record.Interaction
	receipt := confirmationReceipt(i, in.Authority)
	argumentsHash, hashErr := conversationJSONStringDigest(in.Call.Arguments)
	if hashErr != nil {
		return auth, fmt.Errorf("hash Personal Tool confirmation arguments: %w", hashErr)
	}
	if found && receipt != nil && mustConversationDigest(receipt) == mustConversationDigest(in.Confirmation) && receipt.ID == in.ConfirmationID && i.DefinitionHash == conversationToolDefinitionDigest(in.Definition) && i.ArgumentsHash == argumentsHash {
		auth.ConfirmationRequired = false
	}
	return auth, nil
}

func personalToolClaim(in agentsdk.ConversationToolRequest) persistence.ConversationClaim {
	return persistence.ConversationClaim{Authority: in.Authority, Run: agentsdk.ConversationRun{ID: in.RunID, ConversationID: in.ConversationID}, Owner: in.LeaseOwner, Fence: in.Fence}
}

func (h *PersonalConversationHost) supportsPersonalTool(definition agentsdk.ConversationToolDefinition) bool {
	ports := h.repositoryCapabilities()
	if definition.Key == agentsdk.ConversationCodeToolKey || agentsdk.IsConversationCodingTool(definition.Key) {
		return false
	}
	if _, peer := collaborationTool(definition.Key); peer {
		return false
	}
	if definition.Key == "task_start" {
		if h.tasks == nil || !h.supportsConversationInteractions() {
			return false
		}
		return ports.tasks.mutations != nil && ports.tasks.workers != nil
	}
	if definition.Key == "task_get" || definition.Key == "task_list" {
		return h.tasks != nil && ports.tasks.reads != nil
	}
	if definition.Key == "task_cancel" || definition.Key == "task_resume" || definition.Key == "task_update" || definition.Key == "task_review" {
		if definition.Key == "task_review" {
			return h.tasks != nil && ports.tasks.reads != nil && ports.tasks.controls != nil && ports.tasks.completions != nil && h.supportsConversationInteractions()
		}
		if definition.Key == "task_update" {
			return h.tasks != nil && ports.tasks.reads != nil && ports.tasks.agreements != nil && h.supportsConversationInteractions()
		}
		return h.tasks != nil && ports.tasks.reads != nil && ports.tasks.controls != nil && h.supportsConversationInteractions()
	}
	if definition.Key == "plan_update" {
		return h.tasks != nil && ports.tasks.plans != nil && ports.tasks.reads != nil
	}
	if definition.Key == "completion_submit" {
		return h.tasks != nil && ports.tasks.completions != nil && ports.tasks.reads != nil
	}
	if strings.HasPrefix(definition.Key, "artifact_") {
		if h.artifacts == nil || h.artifacts.options.ArtifactStorage == nil {
			return false
		}
		if ports.sources.sources == nil {
			return false
		}
		if definition.Effect == "write" {
			return ports.content.artifactMutations != nil && h.supportsConversationInteractions()
		}
		return true
	}
	if definition.Key == "execution_read" {
		return ports.execution.read != nil
	}
	if definition.Key == "tool_result_read" {
		return ports.sources.results != nil
	}
	if definition.Key == "ask_user" || definition.Effect == "write" {
		if !h.supportsConversationInteractions() {
			return false
		}
	}
	if definition.Effect == "write" {
		return ports.content.personalMutations != nil
	}
	return true
}

func personalToolResult(value any) (agentsdk.ConversationToolResult, error) {
	raw, err := json.Marshal(value)
	return agentsdk.ConversationToolResult{Status: "completed", Content: raw}, err
}
func personalToolFailure(code string) agentsdk.ConversationToolResult {
	return agentsdk.ConversationToolResult{Status: "failed", ErrorCode: code, Content: json.RawMessage(`{"error":` + strconv.Quote(code) + `}`)}
}

// conversationTaskToolView keeps the current agreement and business progress
// ahead of optional detail so a bounded model context still sees the task's
// outcome and current contract. HTTP task detail retains the complete steps.
type conversationTaskToolView struct {
	ID                    string                                     `json:"id"`
	Status                string                                     `json:"status"`
	Result                *agentsdk.ConversationTaskResult           `json:"result,omitempty"`
	CompletionEventID     string                                     `json:"completion_event_id,omitempty"`
	Brief                 *agentsdk.ConversationTaskBrief            `json:"brief,omitempty"`
	AgreementRevision     int64                                      `json:"agreement_revision"`
	GoalProgress          agentsdk.ConversationGoalProgress          `json:"goal_progress"`
	Plan                  *agentsdk.ConversationPlan                 `json:"plan,omitempty"`
	CompletionMode        string                                     `json:"completion_mode"`
	Completion            *agentsdk.ConversationTaskCompletionRecord `json:"completion,omitempty"`
	Waiting               *agentsdk.ConversationTaskWaiting          `json:"waiting,omitempty"`
	ExecutionRunID        string                                     `json:"execution_run_id,omitempty"`
	PreviousExecutionRuns []agentsdk.ConversationRunReference        `json:"previous_execution_runs,omitempty"`
	Progress              agentsdk.ConversationTaskProgress          `json:"progress"`
	Work                  *agentsdk.ConversationTaskWorkSummary      `json:"work,omitempty"`
	Diagnostic            agentsdk.ConversationProgressDiagnostic    `json:"diagnostic"`
	Artifacts             []agentsdk.ConversationArtifact            `json:"artifacts,omitempty"`
	ErrorCode             string                                     `json:"error_code,omitempty"`
}

type conversationTaskAgreementToolInput struct {
	ID               string                         `json:"id"`
	ClientID         string                         `json:"client_id"`
	ExpectedRevision int64                          `json:"expected_revision"`
	Reason           string                         `json:"reason"`
	Brief            agentsdk.ConversationTaskBrief `json:"brief"`
}

func compactConversationTask(task agentsdk.ConversationTaskDetail) conversationTaskToolView {
	return conversationTaskToolView{
		ID: task.ID, Status: task.Status, Result: task.Result, CompletionEventID: task.CompletionEventID,
		Brief: task.Brief, AgreementRevision: task.AgreementRevision, GoalProgress: task.GoalProgress, Plan: task.Plan, CompletionMode: task.CompletionMode, Completion: task.Completion,
		Waiting: task.Waiting, ExecutionRunID: task.ExecutionRunID, PreviousExecutionRuns: task.PreviousExecutionRuns,
		Progress: task.Progress, Work: task.Work, Diagnostic: task.Diagnostic, Artifacts: task.Artifacts, ErrorCode: task.ErrorCode,
	}
}

func (h *PersonalConversationHost) InvokeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	// Host calls remain safe when invoked directly through the SDK: no caller
	// can bypass policy or argument validation by skipping the model engine.
	auth, err := h.AuthorizeConversationTool(ctx, in)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	if !auth.Granted || auth.ConfirmationRequired {
		return personalToolFailure("tool_access_denied"), nil
	}
	schema, err := compileConversationSchema(in.Definition.InputSchema)
	if err != nil || validateToolJSON(schema, []byte(in.Call.Arguments)) != nil {
		return personalToolFailure("arguments_invalid"), nil
	}
	if in.Call.Name != in.Definition.Key {
		return personalToolFailure("tool_access_denied"), nil
	}
	if strings.HasPrefix(in.Call.Name, "artifact_") {
		return h.invokeArtifactTool(ctx, in)
	}
	switch in.Call.Name {
	case "plan_update":
		plan, err := h.tasks.prepareConversationTaskPlan(ctx, in)
		if err != nil {
			return personalToolFailure(conversationTaskFailureCode(err)), nil
		}
		return h.repositoryCapabilities().tasks.plans.ApplyConversationTaskPlanTool(ctx, in, plan)
	case "completion_submit":
		completion, err := h.tasks.prepareConversationTaskCompletion(ctx, in)
		if err != nil {
			return personalToolFailure(conversationTaskFailureCode(err)), nil
		}
		return h.repositoryCapabilities().tasks.completions.ApplyConversationTaskCompletionTool(ctx, in, completion)
	case "task_start":
		prepared, err := h.tasks.prepareConversationTask(ctx, in)
		if err != nil {
			return personalToolFailure(conversationTaskFailureCode(err)), nil
		}
		result, err := h.repositoryCapabilities().tasks.mutations.ApplyConversationTaskTool(ctx, in, prepared)
		if err == nil && result.Status == "completed" && result.Completion == "accepted" {
			h.tasks.signalConversationTasks()
		}
		return result, err
	case "task_get":
		var args struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		task, err := h.tasks.ConversationTask(ctx, args.ID, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return personalToolResult(map[string]any{"task": compactConversationTask(task)})
	case "task_list":
		var args struct {
			Query  string `json:"query"`
			Status string `json:"status"`
			Scope  string `json:"scope"`
			Cursor string `json:"cursor"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		query := agentsdk.ConversationTaskQuery{Query: args.Query, Status: args.Status, Cursor: args.Cursor, Limit: args.Limit}
		if args.Scope == "current_conversation" {
			if in.ConversationID == "" {
				return personalToolFailure("task_conversation_required"), nil
			}
			query.SourceConversationID = in.ConversationID
		}
		page, err := h.tasks.ConversationTasks(ctx, query, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return personalToolResult(page)
	case "task_cancel", "task_resume":
		var args struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		var task agentsdk.ConversationTaskDetail
		var err error
		if in.Call.Name == "task_cancel" {
			task, err = h.tasks.cancelConversationTask(ctx, args.ID, in.Authority, false)
		} else {
			task, err = h.tasks.resumeConversationTask(ctx, args.ID, in.Authority, false)
		}
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return personalToolResult(map[string]any{"task": compactConversationTask(task)})
	case "task_update":
		var args conversationTaskAgreementToolInput
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		task, err := h.tasks.updateConversationTaskAgreement(ctx, args.ID, agentsdk.ConversationTaskAgreementUpdate{ClientID: args.ClientID, ExpectedRevision: args.ExpectedRevision, Reason: args.Reason, Brief: args.Brief}, in.Authority, false)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return personalToolResult(map[string]any{"task": compactConversationTask(task)})
	case "task_review":
		var args struct {
			ID string `json:"id"`
			agentsdk.ConversationTaskCompletionReviewRequest
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		request := args.ConversationTaskCompletionReviewRequest
		request.ToolRequest = &in
		task, err := h.tasks.reviewConversationTaskCompletion(ctx, args.ID, request, in.Authority, false)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		return personalToolResult(map[string]any{"task": compactConversationTask(task)})
	case "memory_save", "memory_forget":
		return h.repositoryCapabilities().content.personalMutations.ApplyPersonalTool(ctx, in)
	case "time_now":
		var args timeutil.Input
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		out, err := timeutil.Resolve(args, h.now(), h.timezone, auth.UserTimezone)
		if err != nil {
			return personalToolFailure("timezone_invalid"), nil
		}
		return personalToolResult(out)
	case "calculate":
		var args calculationInput
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		value, err := calculateConversation(args)
		if err != nil {
			return personalToolFailure("calculation_invalid"), nil
		}
		return personalToolResult(value)
	case "history_search":
		var args agentsdk.ConversationHistorySearch
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		value, err := h.history.SearchHistory(ctx, args, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		if h.repositoryCapabilities().sources.sources != nil {
			service := h.sourceService()
			items := make([]agentsdk.ConversationHistoryHit, 0, len(value.Items))
			for _, hit := range value.Items {
				if hit.ConversationID != in.ConversationID {
					if err := service.authorizeCollaborationConversation(ctx, hit.ConversationID, "execution_read", in.Authority); err != nil {
						if collaborationDenied(err) {
							value.Omitted = true
							continue
						}
						return agentsdk.ConversationToolResult{}, err
					}
				}
				items = append(items, hit)
			}
			value.Items = items
		}
		return personalToolResult(value)
	case "history_read":
		var args struct {
			ConversationID string `json:"conversation_id"`
			MessageID      string `json:"message_id"`
			Offset         int    `json:"offset"`
			MaxBytes       int    `json:"max_bytes"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		if args.ConversationID != in.ConversationID {
			if err := h.sourceService().authorizeCollaborationConversation(ctx, args.ConversationID, "execution_read", in.Authority); err != nil {
				return personalToolFailure(sourceAccessCode(err)), nil
			}
		}
		message, err := h.history.HistoryMessage(ctx, args.ConversationID, args.MessageID, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		if args.MaxBytes == 0 {
			args.MaxBytes = 4096
		}
		if args.Offset > len(message.Content) || args.Offset < len(message.Content) && !utf8.RuneStart(message.Content[args.Offset]) {
			return personalToolFailure("history_offset_invalid"), nil
		}
		end := args.Offset + args.MaxBytes
		if end > len(message.Content) {
			end = len(message.Content)
		}
		for end < len(message.Content) && !utf8.RuneStart(message.Content[end]) {
			end--
		}
		return personalToolResult(map[string]any{"conversation_id": message.ConversationID, "message_id": message.ID, "run_id": message.RunID, "seq": message.Seq, "role": message.Role, "content": message.Content[args.Offset:end], "offset": args.Offset, "next_offset": end, "complete": end == len(message.Content), "created_at": message.CreatedAt})
	case "memory_search":
		var args struct {
			Query           string `json:"query"`
			Kind            string `json:"kind"`
			IncludeDisabled bool   `json:"include_disabled"`
			Cursor          string `json:"cursor"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		items, err := h.repo.Memories(ctx, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		conversationID, projectID, taskID, projectOnly := in.ConversationID, "", "", false
		if conversationID != "" {
			conversation, conversationErr := h.repo.Get(ctx, conversationID, in.Authority)
			if conversationErr != nil {
				return agentsdk.ConversationToolResult{}, conversationErr
			}
			projectID, projectOnly = conversation.MemoryPreference.ProjectID, conversation.MemoryPreference.ProjectOnly
		}
		if in.RunID != "" {
			run, runErr := h.repo.Run(ctx, in.ConversationID, in.RunID, in.Authority)
			if runErr != nil {
				return agentsdk.ConversationToolResult{}, runErr
			}
			if run.BackgroundTask != nil {
				taskID = run.BackgroundTask.TaskID
			}
		}
		for index := range items {
			items[index] = normalizeConversationMemory(items[index])
		}
		type memoryCursor struct {
			Scope, Snapshot, Query string
			Offset                 int
		}
		cursor := memoryCursor{Scope: mustConversationDigest([]any{in.Authority.RuntimeID, in.Authority.TenantID, in.Authority.UserID, projectID, conversationID, taskID, projectOnly}), Snapshot: mustConversationDigest(items), Query: mustConversationDigest([]any{args.Query, args.Kind, args.IncludeDisabled})}
		if args.Cursor != "" {
			raw, decodeErr := base64.RawURLEncoding.DecodeString(args.Cursor)
			var previous memoryCursor
			if decodeErr != nil || json.Unmarshal(raw, &previous) != nil || previous.Scope != cursor.Scope || previous.Snapshot != cursor.Snapshot || previous.Query != cursor.Query || previous.Offset < 0 || previous.Offset > len(items) {
				return personalToolFailure("memory_cursor_invalid"), nil
			}
			cursor.Offset = previous.Offset
		}
		found := []agentsdk.ConversationMemory{}
		complete := true
		for index := cursor.Offset; index < len(items); index++ {
			item := items[index]
			if !memoryApplicable(item, projectID, conversationID, taskID) || projectOnly && item.Scope.Kind != agentsdk.ConversationMemoryScopeProject || (!item.Enabled || item.Status != agentsdk.AgentMemoryStatusActive) && !args.IncludeDisabled || args.Kind != "" && item.Kind != args.Kind || !memoryLiteralMatch(item, args.Query) {
				continue
			}
			candidate := append(append([]agentsdk.ConversationMemory(nil), found...), item)
			encoded, marshalErr := json.Marshal(candidate)
			if marshalErr != nil {
				return agentsdk.ConversationToolResult{}, fmt.Errorf("encode Memory search page: %w", marshalErr)
			}
			if len(encoded) > in.Definition.MaxOutputBytes-1024 {
				complete = false
				cursor.Offset = index
				break
			}
			found = append(found, item)
		}
		next := ""
		if !complete {
			raw, marshalErr := json.Marshal(cursor)
			if marshalErr != nil {
				return agentsdk.ConversationToolResult{}, fmt.Errorf("encode Memory cursor: %w", marshalErr)
			}
			next = base64.RawURLEncoding.EncodeToString(raw)
		}
		return personalToolResult(map[string]any{"items": found, "complete": complete, "next_cursor": next})
	case "memory_summary":
		var args struct {
			IncludePending    bool `json:"include_pending"`
			IncludeSuppressed bool `json:"include_suppressed"`
		}
		if err := json.Unmarshal([]byte(in.Call.Arguments), &args); err != nil {
			return personalToolFailure("arguments_invalid"), nil
		}
		memories, err := h.repo.Memories(ctx, in.Authority)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		projectID, taskID, projectOnly := "", "", false
		if in.ConversationID != "" {
			conversation, conversationErr := h.repo.Get(ctx, in.ConversationID, in.Authority)
			if conversationErr != nil {
				return agentsdk.ConversationToolResult{}, conversationErr
			}
			projectID, projectOnly = conversation.MemoryPreference.ProjectID, conversation.MemoryPreference.ProjectOnly
		}
		if in.RunID != "" {
			run, runErr := h.repo.Run(ctx, in.ConversationID, in.RunID, in.Authority)
			if runErr != nil {
				return agentsdk.ConversationToolResult{}, runErr
			}
			if run.BackgroundTask != nil {
				taskID = run.BackgroundTask.TaskID
			}
		}
		summary := buildAgentMemorySummary(memories, projectID, in.ConversationID, taskID, projectOnly, args.IncludePending, args.IncludeSuppressed, h.now())
		return personalToolResult(map[string]any{"summary": summary})
	}
	return personalToolFailure("tool_unavailable"), nil
}

func agentPersonalConversationTools() []agentsdk.ConversationToolDefinition {
	return capability.ConversationTools()
}

func (h *PersonalConversationHost) ReconcileConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return h.InvokeConversationTool(ctx, in)
}

func (h *PersonalConversationHost) AuthorizeConversationInteraction(ctx context.Context, a agentsdk.ConversationAuthority, interaction agentsdk.ConversationInteraction) (agentsdk.ConversationToolAuthorization, error) {
	if _, err := h.repo.Get(ctx, interaction.ConversationID, a); err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	if policy, ok := h.authorizer.(agentsdk.ConversationInteractionAuthorizer); ok {
		return policy.AuthorizeConversationInteraction(ctx, a, interaction)
	}
	return agentsdk.ConversationToolAuthorization{}, nil
}

func (h *PersonalConversationHost) supportsConversationInteractions() bool {
	_, policyReady := h.authorizer.(agentsdk.ConversationInteractionAuthorizer)
	return h.repositoryCapabilities().execution.interactions != nil && policyReady
}
