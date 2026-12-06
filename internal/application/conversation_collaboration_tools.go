package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type collaborationToolHost struct {
	agentsdk.ConversationToolHost
	service *ConversationService
}

func conversationCollaborationToolsForOptions(options ConversationOptions) ([]agentsdk.ConversationToolDefinition, error) {
	return agentsdk.ConversationCollaborationToolsForTaskBudget(agentsdk.ConversationTaskBudget{
		MaxSteps:       min(32, options.MaxSteps),
		MaxToolCalls:   min(32, options.MaxToolCalls),
		MaxOutputBytes: min(65536, options.MaxOutputBytes),
		TimeoutSeconds: min(1800, int(options.RunTimeout/time.Second)),
	})
}

// collaborationTool is the stable SDK protocol identity used by source and
// delivery auditing. Model execution uses collaborationToolHost.collaborationTool
// below so its frozen definition also carries the deployment's real limits.
func collaborationTool(key string) (agentsdk.ConversationToolDefinition, bool) {
	for _, definition := range agentsdk.ConversationCollaborationTools() {
		if definition.Key == key {
			return definition, true
		}
	}
	return agentsdk.ConversationToolDefinition{}, false
}

func (h *collaborationToolHost) collaborationTools() []agentsdk.ConversationToolDefinition {
	definitions := agentsdk.ConversationCollaborationTools()
	if h.service != nil && len(h.service.collaborationTools) > 0 {
		definitions = h.service.collaborationTools
	}
	out := make([]agentsdk.ConversationToolDefinition, len(definitions))
	for i, definition := range definitions {
		out[i] = definition
		out[i].InputSchema = append(json.RawMessage(nil), definition.InputSchema...)
		out[i].OutputSchema = append(json.RawMessage(nil), definition.OutputSchema...)
	}
	return out
}

func (s *conversationCollaborationUseCases) trustedCollaborationTool(key string) (agentsdk.ConversationToolDefinition, bool) {
	definitions := agentsdk.ConversationCollaborationTools()
	if s != nil && len(s.collaborationTools) > 0 {
		definitions = s.collaborationTools
	}
	for _, definition := range definitions {
		if definition.Key == key {
			return definition, true
		}
	}
	return agentsdk.ConversationToolDefinition{}, false
}

func (h *collaborationToolHost) collaborationTool(key string) (agentsdk.ConversationToolDefinition, bool) {
	if h.service == nil {
		return collaborationTool(key)
	}
	return h.service.trustedCollaborationTool(key)
}

func (h *collaborationToolHost) ConversationTools(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	out, err := h.ConversationToolHost.ConversationTools(ctx, a)
	if err != nil {
		return nil, err
	}
	definitions := h.collaborationTools()
	permissions := make([]agentsdk.ConversationToolDefinition, len(definitions))
	for index, definition := range definitions {
		permission, found := collaborationTool(definition.Key)
		if !found {
			return nil, fmt.Errorf("resolve collaboration Tool permission %q: %w", definition.Key, conversationFailure("unavailable", "tool_registration_invalid"))
		}
		permissions[index] = permission
	}
	authorizations, err := newConversationToolAuthorizationCollection(h.service.options.PersonalAuthorizer).Authorize(ctx, a, permissions)
	if err != nil {
		return nil, err
	}
	for index, authorization := range authorizations {
		if authorization.Granted {
			out = append(out, definitions[index])
		}
	}
	return out, nil
}

func (h *collaborationToolHost) AuthorizeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	definition, peer := h.collaborationTool(in.Definition.Key)
	if !peer {
		return h.ConversationToolHost.AuthorizeConversationTool(ctx, in)
	}
	if !sameConversationToolDefinition(definition, in.Definition) || h.service.options.PersonalAuthorizer == nil {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	// Identity policy grants the stable SDK action. Runtime budget
	// specialization changes the executable argument contract, not the user's
	// permission to use that action. The specialized definition was matched
	// above and remains frozen for confirmation, execution and auditing.
	permissionRequest := in
	permissionRequest.Definition, _ = collaborationTool(in.Definition.Key)
	auth, err := h.service.options.PersonalAuthorizer.AuthorizeConversationTool(ctx, permissionRequest)
	if err != nil || !auth.Granted || in.Definition.Effect != "write" || auth.ConfirmationRequired {
		return auth, err
	}
	if agentsdk.ConversationPeerCommunication(in.Call) {
		return auth, nil
	}
	auth.ConfirmationRequired = true
	if in.ConversationID == "" || in.RunID == "" || in.Confirmation == nil {
		return auth, nil
	}
	repo := h.service.repositoryCapabilities().execution.interactions
	if repo == nil {
		return auth, nil
	}
	record, found, err := repo.ExecutionInteraction(ctx, personalToolClaim(in), in.Step, in.Call.ID, "confirmation")
	if err != nil {
		return auth, err
	}
	i := record.Interaction
	receipt := confirmationReceipt(i, in.Authority)
	argumentsHash, hashErr := conversationJSONStringDigest(in.Call.Arguments)
	if hashErr != nil {
		return auth, fmt.Errorf("hash collaboration Tool confirmation arguments: %w", hashErr)
	}
	if found && receipt != nil && mustConversationDigest(receipt) == mustConversationDigest(in.Confirmation) && receipt.ID == in.ConfirmationID && i.DefinitionHash == conversationToolDefinitionDigest(in.Definition) && i.ArgumentsHash == argumentsHash {
		auth.ConfirmationRequired = false
	}
	return auth, nil
}

func (h *collaborationToolHost) InvokeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if _, peer := h.collaborationTool(in.Definition.Key); !peer {
		return h.ConversationToolHost.InvokeConversationTool(ctx, in)
	}
	ctx = context.WithValue(ctx, conversationPeerRequestKey{}, conversationPeerRequest{ConversationID: in.ConversationID, RunID: in.RunID, ToolRequest: &in})
	clientID := "peer_" + mustConversationDigest(in.IdempotencyKey)[:32]
	var result any
	var err error
	resourceID := ""
	switch in.Definition.Key {
	case "agent_list":
		var args agentsdk.ConversationAgentMatchRequest
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			args.ConversationID = in.ConversationID
			var directory agentsdk.ConversationAgentPage
			directory, err = h.service.conversationAgentDirectory(ctx, in.Authority)
			if err == nil {
				var match agentsdk.ConversationAgentMatchPage
				if err = validateAgentRequirements(args.Requirements); err == nil {
					match, err = h.service.matchConversationAgentDirectory(ctx, directory, args, in.Authority)
				}
				if len(match.Items) > 16 {
					match.Items = match.Items[:16]
					directory.Complete = false
				}
				if err == nil {
					directory.Items, err = rankConversationAgentDirectory(directory.Items, match.Items)
				}
				if err == nil {
					for index := range directory.Items {
						directory.Items[index].Instructions = ""
						directory.Items[index].Description = truncateConversationText(directory.Items[index].Description, 512)
						if len(directory.Items[index].Tools) > 32 {
							directory.Items[index].Tools = directory.Items[index].Tools[:32]
							directory.Complete = false
						}
					}
					directory.Tools = nil
					directory.Definitions = nil
					directory.Availability = match.Items
					result = struct {
						agentsdk.ConversationAgentPage
						RecommendedAgentID string `json:"recommended_agent_id,omitempty"`
						Basis              string `json:"basis"`
						HistoryComplete    bool   `json:"history_complete"`
					}{directory, match.RecommendedAgentID, match.Basis, match.HistoryComplete}
				}
			}
		}

	case "agent_delegate":
		var args agentsdk.ConversationDelegationCreate
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			args.ClientID, args.ConversationID = clientID, in.ConversationID
			var d agentsdk.ConversationDelegationDetail
			d, err = h.service.CreateConversationDelegation(ctx, args, in.Authority)
			result, resourceID = d, d.ID
		}
	case "delegation_disagreement":
		var args agentsdk.ConversationDisagreementRead
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			result, err = h.service.ConversationDisagreementHistory(ctx, args.ID, args.DisagreementID, args.BeforeRevision, in.Authority)
			resourceID = args.ID
		}
	case "delegation_get":
		var args struct {
			ID string `json:"id"`
		}
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			result, err = h.service.ConversationDelegation(ctx, args.ID, in.Authority)
			resourceID = args.ID
		}
	case "delegation_source_read":
		var args agentsdk.ConversationDelegationSourceRead
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			result, err = h.service.readDelegationSource(ctx, in, args)
			resourceID = args.ID
		}
	case "delegation_execution_publish", "delegation_executions", "delegation_execution_read", "delegation_execution_result_read":
		result, resourceID, err = h.service.invokeDelegationExecutionTool(ctx, in, clientID)
	case "agent_message":
		var args agentsdk.ConversationAgentToolMessage
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			args.Message.ClientID = clientID
			result, err = h.service.SendConversationAgentMessage(ctx, args.ID, args.Message, in.Authority)
			resourceID = args.ID
		}
	case "delegation_update":
		var args agentsdk.ConversationDelegationToolUpdate
		err = json.Unmarshal([]byte(in.Call.Arguments), &args)
		if err == nil {
			args.Update.ClientID = clientID
			result, err = h.service.UpdateConversationDelegation(ctx, args.ID, args.Update, in.Authority)
			resourceID = args.ID
		}
	}
	if err != nil {
		var coded *agentsdk.Error
		if errors.As(err, &coded) && (coded.Class == "bad_request" || coded.Class == "forbidden" || coded.Class == "not_found" || coded.Class == "conflict" || coded.Class == "rate_limited") {
			code := strings.TrimPrefix(coded.Code, "agent.conversation.")
			raw := []byte(`{"error":` + strconv.Quote(code) + `}`)
			return agentsdk.ConversationToolResult{Status: "failed", ErrorCode: code, Content: raw}, nil
		}
		return agentsdk.ConversationToolResult{}, err
	}
	if d, ok := result.(agentsdk.ConversationDelegationDetail); ok {
		if len(d.Messages) > 8 {
			d.Messages = d.Messages[len(d.Messages)-8:]
			d.MessagesComplete = false
		}
		for i := range d.Messages {
			if len(d.Messages[i].Content) > 1024 {
				d.Messages[i].Content = truncateConversationText(d.Messages[i].Content, 1024) + " [message excerpt]"
				d.MessagesComplete = false
			}
		}
		// Delegation snapshots are already large and often contain plans,
		// reviews and messages. Keep a compact next-action signal here; the
		// complete diagnostic basis and work ledger are available through
		// task_get when the caller explicitly needs them.
		raw, marshalErr := json.Marshal(d)
		if marshalErr != nil {
			return agentsdk.ConversationToolResult{}, marshalErr
		}
		var compact map[string]any
		if unmarshalErr := json.Unmarshal(raw, &compact); unmarshalErr != nil {
			return agentsdk.ConversationToolResult{}, unmarshalErr
		}
		if d.Task != nil {
			compact["task"] = struct {
				ID                    string                              `json:"id"`
				Status                string                              `json:"status"`
				GoalProgress          agentsdk.ConversationGoalProgress   `json:"goal_progress"`
				Plan                  *agentsdk.ConversationPlan          `json:"plan,omitempty"`
				ExecutionRunID        string                              `json:"execution_run_id,omitempty"`
				PreviousExecutionRuns []agentsdk.ConversationRunReference `json:"previous_execution_runs,omitempty"`
				Progress              agentsdk.ConversationTaskProgress   `json:"progress"`
				Waiting               *agentsdk.ConversationTaskWaiting   `json:"waiting,omitempty"`
				Result                *agentsdk.ConversationTaskResult    `json:"result,omitempty"`
				CompletionEventID     string                              `json:"completion_event_id,omitempty"`
				ErrorCode             string                              `json:"error_code,omitempty"`
				DiagnosticState       string                              `json:"diagnostic_state"`
				DiagnosticAction      string                              `json:"diagnostic_action"`
				DiagnosticReasons     []string                            `json:"diagnostic_reasons,omitempty"`
			}{
				ID: d.Task.ID, Status: d.Task.Status, GoalProgress: d.Task.GoalProgress, Plan: d.Task.Plan,
				ExecutionRunID: d.Task.ExecutionRunID, PreviousExecutionRuns: d.Task.PreviousExecutionRuns,
				Progress: d.Task.Progress, Waiting: d.Task.Waiting, Result: d.Task.Result,
				CompletionEventID: d.Task.CompletionEventID, ErrorCode: d.Task.ErrorCode,
				DiagnosticState: d.Task.Diagnostic.State, DiagnosticAction: d.Task.Diagnostic.Action,
				DiagnosticReasons: d.Task.Diagnostic.Reasons,
			}
		}
		result = compact
	}
	raw, err := json.Marshal(result)
	completion := ""
	if in.Definition.Key == "agent_delegate" {
		completion = "accepted"
	}
	return agentsdk.ConversationToolResult{Status: "completed", Completion: completion, ResourceID: resourceID, Content: raw}, err
}

func (h *collaborationToolHost) ReconcileConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if _, peer := h.collaborationTool(in.Definition.Key); !peer {
		return h.ConversationToolHost.ReconcileConversationTool(ctx, in)
	}
	return h.InvokeConversationTool(ctx, in)
}

func (h *collaborationToolHost) AuthorizeConversationToolResult(ctx context.Context, in agentsdk.ConversationToolRequest, result agentsdk.ConversationToolResult) error {
	if _, peer := h.collaborationTool(in.Definition.Key); peer {
		// A model consumer cannot use this route to turn a private source into
		// shared context. Public user reads retain their separate owner checks.
		record := persistence.ConversationToolExecution{Step: in.Step, Call: in.Call, Definition: in.Definition, Result: &result}
		_, sourceErr := h.service.sourceAudit(in.Authority, in.ConversationID).record(ctx, agentsdk.ConversationRunReference{ConversationID: in.ConversationID, RunID: in.RunID}, record)
		if sourceErr != nil {
			return sourceErr
		}
		if result.ResourceID != "" {
			_, err := h.service.repo.Get(ctx, in.ConversationID, in.Authority)
			if err != nil {
				return err
			}
			repo, err := h.service.collaborationRepository()
			if err != nil {
				return err
			}
			_, err = repo.ConversationDelegation(ctx, result.ResourceID, in.Authority)
			return err
		}
		return nil
	}
	if checker, ok := h.ConversationToolHost.(agentsdk.ConversationToolResultAuthorizer); ok {
		return checker.AuthorizeConversationToolResult(ctx, in, result)
	}
	return nil
}

func (h *collaborationToolHost) AuthorizeConversationInteraction(ctx context.Context, a agentsdk.ConversationAuthority, in agentsdk.ConversationInteraction) (agentsdk.ConversationToolAuthorization, error) {
	if checker, ok := h.ConversationToolHost.(agentsdk.ConversationInteractionAuthorizer); ok {
		return checker.AuthorizeConversationInteraction(ctx, a, in)
	}
	return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "interaction_unavailable")
}

func truncateConversationText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && (value[limit]&0xc0) == 0x80 {
		limit--
	}
	return value[:limit]
}
